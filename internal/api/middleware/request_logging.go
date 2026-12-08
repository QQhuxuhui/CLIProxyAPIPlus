// Package middleware provides HTTP middleware components for the CLI Proxy API server.
// This file contains the request logging middleware that captures comprehensive
// request and response data when enabled through configuration.
package middleware

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/requestmodel"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

const (
	maxErrorOnlyCapturedRequestBodyBytes int64 = 1 << 20  // 1 MiB
	maxDeferredErrorRequestBodyBytes     int64 = 32 << 20 // 32 MiB
)

// RequestLoggingMiddleware creates a Gin middleware that logs HTTP requests and responses.
// It captures detailed information about the request and response, including headers and body,
// and uses the provided RequestLogger to record this data. When full request logging is disabled,
// large and unknown-size bodies are spooled to disk and retained only for error logs.
func RequestLoggingMiddleware(logger logging.RequestLogger) gin.HandlerFunc {
	return func(c *gin.Context) {
		if logger == nil {
			c.Next()
			return
		}

		if shouldSkipMethodForRequestLogging(c.Request) {
			c.Next()
			return
		}

		path := c.Request.URL.Path
		if !shouldLogRequest(path) {
			c.Next()
			return
		}

		loggerEnabled := logger.IsEnabled()
		captureBody := shouldCaptureRequestBody(loggerEnabled, c.Request)

		// With request logging disabled, web-text requests must never have their bodies
		// persisted: they are logged on error with metadata only and never spooled to disk.
		// The check is skipped entirely when no web-text alias is published.
		checkWebText := !loggerEnabled && coreauth.HasCodexWebTextModels()
		metadataOnly := false
		if checkWebText {
			metadataOnly = coreauth.IsCodexWebTextModel(modelFromRequestPath(c.Request))
			if !metadataOnly && !captureBody {
				model, determined := peekRequestBodyModel(c.Request)
				// When the model cannot be determined within the peek bound (for example a
				// large body whose "model" key comes after the messages), stay conservative
				// and keep the body off disk: it may belong to a web-text alias.
				metadataOnly = !determined || isWebTextRequestModel(path, model)
			}
		}

		// Capture request information
		requestInfo, err := captureRequestInfo(c, captureBody)
		if err != nil {
			// Log error but continue processing
			// In a real implementation, you might want to use a proper logger here
			c.Next()
			return
		}
		if checkWebText && !metadataOnly && captureBody {
			metadataOnly = isWebTextRequestModel(path, gjson.GetBytes(requestInfo.Body, "model").String())
		}
		if metadataOnly {
			// The raw bytes stay on the context for handler reuse (memory only).
			requestInfo.Body = nil
		}

		// Create response writer wrapper
		wrapper := NewResponseWriterWrapper(c.Writer, logger, requestInfo)
		if !loggerEnabled {
			wrapper.logOnErrorOnly = true
		}
		wrapper.metadataOnly = metadataOnly
		c.Writer = wrapper
		attachRequestLogSources(c, logger, loggerEnabled)
		deferredCapture := attachDeferredRequestBodyCapture(c.Request, logger, requestInfo, loggerEnabled, captureBody || metadataOnly)
		if !loggerEnabled && !metadataOnly {
			// A config reload may publish a web-text alias after the classification
			// above; the handler then switches the log to metadata only when it routes
			// the request to the web line, and rejects the request when its body was
			// already captured or spooled here.
			logging.SetRequestLogMetadataOnlyHook(c, wrapper.switchToMetadataOnly)
			if captureBody || deferredCapture != nil {
				logging.MarkRequestLogBodyCaptureAtEntry(c)
			}
		}

		// Finalize logging after request processing. It is deferred so a handler panic
		// (recovered by an outer middleware) still releases streaming temp files and goroutines.
		defer func() {
			if errFinalize := wrapper.Finalize(c); errFinalize != nil {
				log.WithError(errFinalize).Debug("request logging: failed to finalize request log")
			}
		}()

		// Process the request
		c.Next()
	}
}

// isWebTextRequestModel reports whether the body model of a request to path is an
// effective web-text alias, after normalizing it exactly as the handler serving path
// does before routing (Claude catalog IDs, Gemini Interactions resource names).
func isWebTextRequestModel(path, model string) bool {
	return coreauth.IsCodexWebTextModel(requestmodel.ForRequestPath(path, model))
}

// modelFromRequestPath returns the model named in a Gemini-style URL path
// (".../models/{model}:{method}"), or "" when the path names none.
func modelFromRequestPath(req *http.Request) string {
	if req == nil || req.URL == nil {
		return ""
	}
	return requestmodel.PathModel(req.URL.Path)
}

// peekedRequestBody replays the peeked prefix before the unread remainder of a body.
type peekedRequestBody struct {
	io.Reader
	io.Closer
}

// peekRequestBodyModel reads at most maxErrorOnlyCapturedRequestBodyBytes of a JSON
// request body to find its top-level "model" field, then restores req.Body so the
// handler still receives the complete body. Nothing is written to disk. determined is
// false when the body may carry a model that could not be read within the bound.
func peekRequestBodyModel(req *http.Request) (model string, determined bool) {
	if req == nil || req.Body == nil || req.Body == http.NoBody || req.ContentLength == 0 {
		return "", true
	}
	contentType := strings.ToLower(strings.TrimSpace(req.Header.Get("Content-Type")))
	if strings.HasPrefix(contentType, "multipart/form-data") {
		return "", true
	}
	original := req.Body
	prefix, errRead := io.ReadAll(io.LimitReader(original, maxErrorOnlyCapturedRequestBodyBytes))
	req.Body = &peekedRequestBody{Reader: io.MultiReader(bytes.NewReader(prefix), original), Closer: original}
	if errRead != nil {
		return "", false
	}
	if len(prefix) == 0 {
		return "", true
	}
	complete := int64(len(prefix)) < maxErrorOnlyCapturedRequestBodyBytes
	payload, decodedComplete := decodePeekedRequestBody(prefix, req.Header.Get("Content-Encoding"))
	if payload == nil {
		return "", false
	}
	model = gjson.GetBytes(payload, "model").String()
	if model != "" {
		return model, true
	}
	// A body whose decoded form was read completely and has no model is not a
	// web-text request; a truncated raw or decoded body stays undetermined.
	return "", complete && decodedComplete
}

// decodePeekedRequestBody decodes a possibly truncated body prefix. complete is false
// when decoding stopped early (decompressed size cap, truncated or invalid stream), in
// which case the bytes decoded so far are returned. Unsupported encodings yield nil.
func decodePeekedRequestBody(prefix []byte, encoding string) (body []byte, complete bool) {
	encoding = strings.TrimSpace(encoding)
	if encoding == "" || strings.EqualFold(encoding, "identity") {
		return prefix, true
	}
	parts := strings.Split(encoding, ",")
	body = prefix
	complete = true
	for i := len(parts) - 1; i >= 0; i-- {
		switch strings.ToLower(strings.TrimSpace(parts[i])) {
		case "", "identity":
			continue
		case "zstd":
			decoder, errNewReader := zstd.NewReader(bytes.NewReader(body))
			if errNewReader != nil {
				return nil, false
			}
			decoded, errDecode := io.ReadAll(io.LimitReader(decoder, maxErrorOnlyCapturedRequestBodyBytes+1))
			decoder.Close()
			if errDecode != nil {
				complete = false
			}
			if int64(len(decoded)) > maxErrorOnlyCapturedRequestBodyBytes {
				decoded = decoded[:maxErrorOnlyCapturedRequestBodyBytes]
				complete = false
			}
			body = decoded
		default:
			return nil, false
		}
	}
	return body, complete
}

type fileBodySourceFactory interface {
	NewFileBodySource(prefix string) (*logging.FileBodySource, error)
}

type deferredRequestBodyCapture struct {
	// mu guards file, source, dropped and the capture counters against a
	// concurrent Drop.
	mu            sync.Mutex
	dropped       bool
	body          io.ReadCloser
	file          *os.File
	source        *logging.FileBodySource
	contentLength int64
	bytesRead     int64
	bytesCaptured int64
	captureErr    error
	finished      bool
	sawEOF        bool
	truncated     bool
}

func attachDeferredRequestBodyCapture(req *http.Request, logger logging.RequestLogger, requestInfo *RequestInfo, loggerEnabled, bodyCaptured bool) *deferredRequestBodyCapture {
	if loggerEnabled || bodyCaptured || req == nil || req.Body == nil || req.Body == http.NoBody || req.ContentLength == 0 || requestInfo == nil {
		return nil
	}
	contentType := strings.ToLower(strings.TrimSpace(req.Header.Get("Content-Type")))
	if strings.HasPrefix(contentType, "multipart/form-data") {
		return nil
	}
	factory, ok := logger.(fileBodySourceFactory)
	if !ok || factory == nil {
		return nil
	}
	source, errSource := factory.NewFileBodySource("request-body")
	if errSource != nil {
		return nil
	}
	file, errPart := source.CreatePart("body")
	if errPart != nil {
		_ = source.Cleanup()
		return nil
	}
	capture := &deferredRequestBodyCapture{
		body:          req.Body,
		file:          file,
		source:        source,
		contentLength: req.ContentLength,
	}
	req.Body = capture
	requestInfo.deferredBodyCapture = capture
	return capture
}

func (c *deferredRequestBodyCapture) Read(payload []byte) (int, error) {
	if c == nil || c.body == nil {
		return 0, io.EOF
	}
	n, errRead := c.body.Read(payload)
	c.mu.Lock()
	defer c.mu.Unlock()
	if errRead == io.EOF {
		c.sawEOF = true
	}
	if n == 0 {
		return n, errRead
	}
	c.bytesRead += int64(n)
	if c.dropped || c.file == nil || c.captureErr != nil {
		return n, errRead
	}

	remaining := maxDeferredErrorRequestBodyBytes - c.bytesCaptured
	if remaining <= 0 {
		c.truncated = true
		return n, errRead
	}
	writeLength := int64(n)
	if writeLength > remaining {
		writeLength = remaining
		c.truncated = true
	}
	written, errWrite := c.file.Write(payload[:int(writeLength)])
	c.bytesCaptured += int64(written)
	if errWrite != nil {
		c.captureErr = errWrite
	} else if int64(written) != writeLength {
		c.captureErr = io.ErrShortWrite
	}
	if c.captureErr != nil {
		if errClose := c.file.Close(); errClose != nil {
			c.captureErr = fmt.Errorf("%v; close capture file: %w", c.captureErr, errClose)
		}
		c.file = nil
	}
	return n, errRead
}

func (c *deferredRequestBodyCapture) Close() error {
	if c == nil {
		return nil
	}
	_ = c.Finish()
	if c.body == nil {
		return nil
	}
	return c.body.Close()
}

func (c *deferredRequestBodyCapture) Finish() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.finished {
		return c.captureErr
	}
	c.finished = true
	if c.file != nil {
		if errClose := c.file.Close(); errClose != nil && c.captureErr == nil {
			c.captureErr = errClose
		}
		c.file = nil
	}
	return c.captureErr
}

func (c *deferredRequestBodyCapture) Bytes() ([]byte, string, error) {
	if c == nil {
		return nil, "", nil
	}
	if errFinish := c.Finish(); errFinish != nil {
		return nil, "", errFinish
	}
	c.mu.Lock()
	source := c.source
	c.mu.Unlock()
	if source == nil {
		return nil, "", nil
	}
	body, errBytes := source.Bytes()
	if errBytes != nil {
		return nil, "", errBytes
	}
	return body, c.statusMarker(), nil
}

func (c *deferredRequestBodyCapture) statusMarker() string {
	if c == nil {
		return ""
	}
	var markers []string
	if c.truncated {
		markers = append(markers, fmt.Sprintf("[REQUEST BODY TRUNCATED: captured first %d bytes]", c.bytesCaptured))
	}
	complete := c.sawEOF || (c.contentLength >= 0 && c.bytesRead >= c.contentLength)
	if !complete {
		if c.contentLength >= 0 {
			markers = append(markers, fmt.Sprintf("[REQUEST BODY CAPTURE INCOMPLETE: consumed %d of %d bytes]", c.bytesRead, c.contentLength))
		} else {
			markers = append(markers, fmt.Sprintf("[REQUEST BODY CAPTURE INCOMPLETE: consumed %d bytes from an unknown-length body]", c.bytesRead))
		}
	}
	return strings.Join(markers, "\n")
}

func (c *deferredRequestBodyCapture) Cleanup() {
	if c == nil {
		return
	}
	if errFinish := c.Finish(); errFinish != nil {
		log.WithError(errFinish).Warn("failed to finish deferred request body capture")
	}
	c.mu.Lock()
	source := c.source
	c.source = nil
	c.mu.Unlock()
	if source == nil {
		return
	}
	if errCleanup := source.Cleanup(); errCleanup != nil {
		log.WithError(errCleanup).Warn("failed to clean up deferred request body capture")
	}
}

// Drop stops capturing and deletes the spooled body immediately. Later reads
// still pass the body through but write nothing to disk.
func (c *deferredRequestBodyCapture) Drop() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.dropped = true
	file, source := c.file, c.source
	c.file, c.source = nil, nil
	c.mu.Unlock()
	if file != nil {
		if errClose := file.Close(); errClose != nil {
			log.WithError(errClose).Debug("failed to close dropped request body capture")
		}
	}
	if source != nil {
		if errCleanup := source.Cleanup(); errCleanup != nil {
			log.WithError(errCleanup).Warn("failed to clean up dropped request body capture")
		}
	}
}

func attachRequestLogSources(c *gin.Context, logger logging.RequestLogger, loggerEnabled bool) {
	if c == nil || !loggerEnabled {
		return
	}
	factory, ok := logger.(fileBodySourceFactory)
	if !ok || factory == nil {
		return
	}
	if source, errSource := factory.NewFileBodySource("api-request"); errSource == nil {
		c.Set(logging.APIRequestSourceContextKey, source)
	}
	if source, errSource := factory.NewFileBodySource("api-response"); errSource == nil {
		c.Set(logging.APIResponseSourceContextKey, source)
	}
	if !isResponsesWebsocketUpgrade(c.Request) {
		return
	}
	if source, errSource := factory.NewFileBodySource("websocket-timeline"); errSource == nil {
		c.Set(logging.WebsocketTimelineSourceContextKey, source)
	}
	if source, errSource := factory.NewFileBodySource("api-websocket-timeline"); errSource == nil {
		c.Set(logging.APIWebsocketTimelineSourceContextKey, source)
	}
}

func shouldSkipMethodForRequestLogging(req *http.Request) bool {
	if req == nil {
		return true
	}
	if req.Method != http.MethodGet {
		return false
	}
	return !isResponsesWebsocketUpgrade(req)
}

func isResponsesWebsocketUpgrade(req *http.Request) bool {
	if req == nil || req.URL == nil {
		return false
	}
	if req.URL.Path != "/v1/responses" && req.URL.Path != "/backend-api/codex/responses" {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(req.Header.Get("Upgrade")), "websocket")
}

func shouldCaptureRequestBody(loggerEnabled bool, req *http.Request) bool {
	if loggerEnabled {
		return true
	}
	if req == nil || req.Body == nil {
		return false
	}
	contentType := strings.ToLower(strings.TrimSpace(req.Header.Get("Content-Type")))
	if strings.HasPrefix(contentType, "multipart/form-data") {
		return false
	}
	if req.ContentLength <= 0 {
		return false
	}
	return req.ContentLength <= maxErrorOnlyCapturedRequestBodyBytes
}

// captureRequestInfo extracts relevant information from the incoming HTTP request.
// It captures the URL, method, headers, and body. The request body is read and then
// restored so that it can be processed by subsequent handlers.
func captureRequestInfo(c *gin.Context, captureBody bool) (*RequestInfo, error) {
	// Capture URL with sensitive query parameters masked
	maskedQuery := util.MaskSensitiveQuery(c.Request.URL.RawQuery)
	url := c.Request.URL.Path
	if maskedQuery != "" {
		url += "?" + maskedQuery
	}

	// Capture method
	method := c.Request.Method

	// Capture headers
	var headers map[string][]string
	if c.Request.Header != nil {
		headers = c.Request.Header.Clone()
	} else {
		headers = make(map[string][]string)
	}

	// Capture request body
	var body []byte
	if captureBody && c.Request.Body != nil {
		// Read the body
		bodyBytes, err := io.ReadAll(c.Request.Body)
		if err != nil {
			return nil, err
		}

		// Restore the body for the actual request processing.
		c.Request.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))
		// Stash the raw bytes so handlers can reuse them instead of reading the body again.
		c.Set(logging.CapturedRequestBodyContextKey, bodyBytes)
		body = decodeCapturedRequestBodyForLog(bodyBytes, c.Request.Header.Get("Content-Encoding"))
	}

	return &RequestInfo{
		URL:       url,
		Method:    method,
		Headers:   headers,
		Body:      body,
		RequestID: logging.GetGinRequestID(c),
		Timestamp: time.Now(),
	}, nil
}

func decodeCapturedRequestBodyForLog(raw []byte, encoding string) []byte {
	if len(raw) == 0 {
		return raw
	}

	decoded, errDecode := decodeCapturedRequestBody(raw, encoding)
	if errDecode != nil {
		return raw
	}
	return decoded
}

func decodeCapturedRequestBodyForLogWithLimit(raw []byte, encoding string, limit int64) []byte {
	if len(raw) == 0 || limit <= 0 {
		return raw
	}
	encoding = strings.TrimSpace(encoding)
	if encoding == "" || strings.EqualFold(encoding, "identity") {
		return raw
	}

	parts := strings.Split(encoding, ",")
	body := raw
	for i := len(parts) - 1; i >= 0; i-- {
		enc := strings.ToLower(strings.TrimSpace(parts[i]))
		switch enc {
		case "", "identity":
			continue
		case "zstd":
			decoded, truncated, errDecode := decodeCapturedZstdRequestBodyWithLimit(body, limit)
			if errDecode != nil {
				return raw
			}
			body = decoded
			if truncated {
				if len(body) > 0 && !bytes.HasSuffix(body, []byte("\n")) {
					body = append(body, '\n')
				}
				return append(body, "[DECOMPRESSED REQUEST BODY TRUNCATED]"...)
			}
		default:
			return raw
		}
	}
	return body
}

func decodeCapturedRequestBody(raw []byte, encoding string) ([]byte, error) {
	encoding = strings.TrimSpace(encoding)
	if encoding == "" || strings.EqualFold(encoding, "identity") {
		return raw, nil
	}

	parts := strings.Split(encoding, ",")
	body := raw
	for i := len(parts) - 1; i >= 0; i-- {
		enc := strings.ToLower(strings.TrimSpace(parts[i]))
		switch enc {
		case "", "identity":
			continue
		case "zstd":
			decoded, errDecode := decodeCapturedZstdRequestBody(body)
			if errDecode != nil {
				return nil, errDecode
			}
			body = decoded
		default:
			return nil, fmt.Errorf("unsupported request content encoding: %s", enc)
		}
	}
	return body, nil
}

func decodeCapturedZstdRequestBody(raw []byte) ([]byte, error) {
	decoder, errNewReader := zstd.NewReader(bytes.NewReader(raw))
	if errNewReader != nil {
		return nil, fmt.Errorf("failed to create zstd request decoder: %w", errNewReader)
	}
	defer decoder.Close()

	decoded, errRead := io.ReadAll(decoder)
	if errRead != nil {
		return nil, fmt.Errorf("failed to decode zstd request body: %w", errRead)
	}
	return decoded, nil
}

func decodeCapturedZstdRequestBodyWithLimit(raw []byte, limit int64) ([]byte, bool, error) {
	decoder, errNewReader := zstd.NewReader(bytes.NewReader(raw))
	if errNewReader != nil {
		return nil, false, fmt.Errorf("failed to create zstd request decoder: %w", errNewReader)
	}
	defer decoder.Close()

	decoded, errRead := io.ReadAll(io.LimitReader(decoder, limit+1))
	if errRead != nil {
		return nil, false, fmt.Errorf("failed to decode zstd request body: %w", errRead)
	}
	if int64(len(decoded)) > limit {
		return decoded[:limit], true, nil
	}
	return decoded, false, nil
}

// shouldLogRequest determines whether the request should be logged.
// It skips management endpoints to avoid leaking secrets but allows
// all other routes, including module-provided ones, to honor request-log.
func shouldLogRequest(path string) bool {
	if strings.HasPrefix(path, "/v0/management") || strings.HasPrefix(path, "/management") {
		return false
	}

	return true
}
