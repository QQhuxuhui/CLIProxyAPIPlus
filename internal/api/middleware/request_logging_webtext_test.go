package middleware

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

const webTextBodyMarker = "WEBTEXT-SECRET-MARKER-7f3a"

func publishWebTextAliases(t *testing.T, names ...string) {
	t.Helper()
	coreauth.SetCodexWebTextModels(names)
	t.Cleanup(func() { coreauth.SetCodexWebTextModels(nil) })
}

// largeWebTextPayload builds a JSON body above the in-memory capture threshold so the
// disabled logger would normally spool it to a temp file.
func largeWebTextPayload(model string) []byte {
	payload := []byte(`{"model":"` + model + `","input":"` + webTextBodyMarker)
	payload = append(payload, bytes.Repeat([]byte("x"), int(maxErrorOnlyCapturedRequestBodyBytes)+1024)...)
	return append(payload, []byte(`"}`)...)
}

func countTempParts(t *testing.T, dir string) int {
	t.Helper()
	entries, errRead := os.ReadDir(dir)
	if errRead != nil {
		t.Fatalf("read logs dir: %v", errRead)
	}
	count := 0
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "request-log-parts-") {
			count++
		}
	}
	return count
}

func readErrorLogs(t *testing.T, dir string) [][]byte {
	t.Helper()
	entries, errRead := os.ReadDir(dir)
	if errRead != nil {
		t.Fatalf("read logs dir: %v", errRead)
	}
	var logs [][]byte
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "error-") && strings.HasSuffix(entry.Name(), ".log") {
			content, errFile := os.ReadFile(filepath.Join(dir, entry.Name()))
			if errFile != nil {
				t.Fatalf("read error log: %v", errFile)
			}
			logs = append(logs, content)
		}
	}
	return logs
}

type webTextCase struct {
	path     string
	payload  []byte
	status   int
	chunked  bool
	encoding string
}

func runWebTextRequest(t *testing.T, tc webTextCase) (logsDir string, tempPartsDuring int) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	logsDir = t.TempDir()
	logger := logging.NewFileRequestLogger(false, logsDir, "", 10)

	tempPartsDuring = -1
	router := gin.New()
	router.Use(RequestLoggingMiddleware(logger))
	router.POST("/*path", func(c *gin.Context) {
		body, errRead := io.ReadAll(c.Request.Body)
		if errRead != nil || !bytes.Equal(body, tc.payload) {
			t.Errorf("handler did not receive the complete body (err=%v, len=%d want %d)", errRead, len(body), len(tc.payload))
		}
		tempPartsDuring = countTempParts(t, logsDir)
		if tc.status >= http.StatusBadRequest {
			_ = c.Error(errors.New("upstream said " + webTextBodyMarker))
			c.Set("API_RESPONSE_ERROR", []*interfaces.ErrorMessage{{StatusCode: tc.status, Error: errors.New("upstream body " + webTextBodyMarker)}})
		}
		c.Data(tc.status, "application/json", []byte(`{"echo":"`+webTextBodyMarker+`"}`))
	})

	request := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(tc.payload))
	request.Header.Set("Content-Type", "application/json")
	if tc.encoding != "" {
		request.Header.Set("Content-Encoding", tc.encoding)
	}
	if tc.chunked {
		request.ContentLength = -1
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != tc.status {
		t.Fatalf("response status = %d, want %d", response.Code, tc.status)
	}
	return logsDir, tempPartsDuring
}

func TestRequestLoggingWebTextLargeErrorLogsMetadataOnly(t *testing.T) {
	publishWebTextAliases(t, "web-a")
	for _, chunked := range []bool{false, true} {
		payload := largeWebTextPayload("web-a")
		logsDir, during := runWebTextRequest(t, webTextCase{path: "/v1/responses", payload: payload, status: 529, chunked: chunked})
		if during != 0 {
			t.Fatalf("chunked=%v: %d temp part dirs during processing, want 0", chunked, during)
		}
		logs := readErrorLogs(t, logsDir)
		if len(logs) != 1 {
			t.Fatalf("chunked=%v: error logs = %d, want 1", chunked, len(logs))
		}
		if bytes.Contains(logs[0], []byte(webTextBodyMarker)) {
			t.Fatalf("chunked=%v: error log contains body marker:\n%s", chunked, logs[0])
		}
		if !bytes.Contains(logs[0], []byte("/v1/responses")) || !bytes.Contains(logs[0], []byte("529")) {
			t.Fatalf("chunked=%v: error log is missing metadata:\n%s", chunked, logs[0])
		}
	}
}

func TestRequestLoggingWebTextSmallErrorLogsMetadataOnly(t *testing.T) {
	publishWebTextAliases(t, "web-a")
	payload := []byte(`{"input":"` + webTextBodyMarker + `","model":"WEB-A(high)"}`)
	logsDir, during := runWebTextRequest(t, webTextCase{path: "/v1/chat/completions", payload: payload, status: 529})
	if during != 0 {
		t.Fatalf("%d temp part dirs during processing, want 0", during)
	}
	logs := readErrorLogs(t, logsDir)
	if len(logs) != 1 || bytes.Contains(logs[0], []byte(webTextBodyMarker)) {
		t.Fatalf("want one error log without body marker, got %d logs", len(logs))
	}
}

func TestRequestLoggingWebTextSuccessCreatesNoTempFile(t *testing.T) {
	publishWebTextAliases(t, "web-a")
	logsDir, during := runWebTextRequest(t, webTextCase{path: "/v1/responses", payload: largeWebTextPayload("web-a"), status: http.StatusOK})
	if during != 0 {
		t.Fatalf("%d temp part dirs during processing, want 0", during)
	}
	if logs := readErrorLogs(t, logsDir); len(logs) != 0 {
		t.Fatalf("error logs = %d, want 0", len(logs))
	}
}

func TestRequestLoggingWebTextGeminiPathModel(t *testing.T) {
	publishWebTextAliases(t, "web-a")
	payload := append([]byte(`{"contents":"`+webTextBodyMarker), bytes.Repeat([]byte("y"), int(maxErrorOnlyCapturedRequestBodyBytes)+10)...)
	payload = append(payload, []byte(`"}`)...)
	logsDir, during := runWebTextRequest(t, webTextCase{path: "/v1beta/models/web-a:streamGenerateContent", payload: payload, status: 529})
	if during != 0 {
		t.Fatalf("%d temp part dirs during processing, want 0", during)
	}
	logs := readErrorLogs(t, logsDir)
	if len(logs) != 1 || bytes.Contains(logs[0], []byte(webTextBodyMarker)) {
		t.Fatalf("want one error log without body marker, got %d logs", len(logs))
	}
}

func TestRequestLoggingNonWebTextModelKeepsBodyOnError(t *testing.T) {
	publishWebTextAliases(t, "web-a")
	payload := largeWebTextPayload("gpt-5")
	logsDir, during := runWebTextRequest(t, webTextCase{path: "/v1/responses", payload: payload, status: 529})
	if during == 0 {
		t.Fatal("non web-text large body was not spooled")
	}
	logs := readErrorLogs(t, logsDir)
	if len(logs) != 1 || !bytes.Contains(logs[0], payload) {
		t.Fatal("error log does not contain the non web-text request body")
	}
	if !bytes.Contains(logs[0], []byte(`{"echo":"`+webTextBodyMarker+`"}`)) {
		t.Fatal("error log does not contain the non web-text response body")
	}
}

type countingReadCloser struct {
	reader io.Reader
	reads  int
}

func (r *countingReadCloser) Read(p []byte) (int, error) {
	r.reads++
	return r.reader.Read(p)
}

func (r *countingReadCloser) Close() error { return nil }

func TestRequestLoggingNoBodyPeekWithoutWebTextAliases(t *testing.T) {
	gin.SetMode(gin.TestMode)
	coreauth.SetCodexWebTextModels(nil)
	for _, published := range []bool{false, true} {
		if published {
			publishWebTextAliases(t, "web-a")
		}
		logger := logging.NewFileRequestLogger(false, t.TempDir(), "", 10)
		body := &countingReadCloser{reader: strings.NewReader(`{"model":"web-a"}`)}
		readsBeforeHandler := -1
		router := gin.New()
		router.Use(RequestLoggingMiddleware(logger))
		router.POST("/v1/responses", func(c *gin.Context) {
			readsBeforeHandler = body.reads
			c.Status(http.StatusOK)
		})
		request := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		request.Body = body
		request.ContentLength = -1
		request.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(httptest.NewRecorder(), request)
		if !published && readsBeforeHandler != 0 {
			t.Fatalf("body read %d times before handler with no web-text aliases, want 0", readsBeforeHandler)
		}
		if published && readsBeforeHandler == 0 {
			t.Fatal("body was not peeked with web-text aliases published")
		}
	}
}

// largeModelLastPayload puts "model" after a large field, as openai-python does with
// "messages" first, so the model cannot be read within the peek bound.
func largeModelLastPayload(model string) []byte {
	payload := []byte(`{"input":"` + webTextBodyMarker)
	payload = append(payload, bytes.Repeat([]byte("x"), int(maxErrorOnlyCapturedRequestBodyBytes)+1024)...)
	return append(payload, []byte(`","model":"`+model+`"}`)...)
}

func TestRequestLoggingWebTextUndeterminedLargeBodyStaysOffDisk(t *testing.T) {
	publishWebTextAliases(t, "web-a")
	for _, model := range []string{"web-a", "gpt-5"} {
		for _, chunked := range []bool{false, true} {
			payload := largeModelLastPayload(model)
			logsDir, during := runWebTextRequest(t, webTextCase{path: "/v1/chat/completions", payload: payload, status: 529, chunked: chunked})
			if during != 0 {
				t.Fatalf("model=%s chunked=%v: %d temp part dirs during processing, want 0", model, chunked, during)
			}
			logs := readErrorLogs(t, logsDir)
			if len(logs) != 1 {
				t.Fatalf("model=%s chunked=%v: error logs = %d, want 1", model, chunked, len(logs))
			}
			if bytes.Contains(logs[0], []byte(webTextBodyMarker)) {
				t.Fatalf("model=%s chunked=%v: error log contains body marker", model, chunked)
			}
		}
	}
}

func TestPeekRequestBodyModelDetermination(t *testing.T) {
	cases := []struct {
		name           string
		payload        []byte
		wantModel      string
		wantDetermined bool
	}{
		{"small with model", []byte(`{"messages":[],"model":"web-a"}`), "web-a", true},
		{"small without model", []byte(`{"messages":[]}`), "", true},
		{"large model first", largeWebTextPayload("web-a"), "web-a", true},
		{"large model last", largeModelLastPayload("web-a"), "", false},
	}
	for _, tc := range cases {
		request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(tc.payload))
		request.Header.Set("Content-Type", "application/json")
		model, determined := peekRequestBodyModel(request)
		if model != tc.wantModel || determined != tc.wantDetermined {
			t.Fatalf("%s: got (%q, %v), want (%q, %v)", tc.name, model, determined, tc.wantModel, tc.wantDetermined)
		}
		body, errRead := io.ReadAll(request.Body)
		if errRead != nil || !bytes.Equal(body, tc.payload) {
			t.Fatalf("%s: body not restored (err=%v)", tc.name, errRead)
		}
	}
}

func zstdCompress(t *testing.T, payload []byte) []byte {
	t.Helper()
	encoder, errEncoder := zstd.NewWriter(nil)
	if errEncoder != nil {
		t.Fatalf("zstd encoder: %v", errEncoder)
	}
	defer func() {
		if errClose := encoder.Close(); errClose != nil {
			t.Errorf("zstd encoder close: %v", errClose)
		}
	}()
	return encoder.EncodeAll(payload, nil)
}

// A zstd body whose compressed size fits the peek bound but whose decompressed size
// does not, with "model" after a long field, cannot be determined from the prefix.
func TestRequestLoggingWebTextChunkedZstdModelLastStaysOffDisk(t *testing.T) {
	publishWebTextAliases(t, "web-a")
	plain := largeModelLastPayload("web-a")
	compressed := zstdCompress(t, plain)
	if int64(len(compressed)) >= maxErrorOnlyCapturedRequestBodyBytes || int64(len(plain)) <= maxErrorOnlyCapturedRequestBodyBytes {
		t.Fatalf("bad fixture: compressed=%d plain=%d", len(compressed), len(plain))
	}

	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(compressed))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Content-Encoding", "zstd")
	request.ContentLength = -1
	if model, determined := peekRequestBodyModel(request); model != "" || determined {
		t.Fatalf("peek = (%q, %v), want (\"\", false)", model, determined)
	}

	logsDir, during := runWebTextRequest(t, webTextCase{path: "/v1/chat/completions", payload: compressed, status: 529, chunked: true, encoding: "zstd"})
	if during != 0 {
		t.Fatalf("%d temp part dirs during processing, want 0", during)
	}
	logs := readErrorLogs(t, logsDir)
	if len(logs) != 1 {
		t.Fatalf("error logs = %d, want 1", len(logs))
	}
	if bytes.Contains(logs[0], []byte(webTextBodyMarker)) || bytes.Contains(logs[0], compressed[:64]) {
		t.Fatal("error log contains the request body")
	}

	// A small complete zstd body without a model is still determined.
	small := zstdCompress(t, []byte(`{"messages":[]}`))
	request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(small))
	request.Header.Set("Content-Encoding", "zstd")
	request.ContentLength = -1
	if model, determined := peekRequestBodyModel(request); model != "" || !determined {
		t.Fatalf("small zstd peek = (%q, %v), want (\"\", true)", model, determined)
	}
}

// The Claude models catalog lists non-Claude aliases under an encoded ID
// ("claude-fable-5-dd-" + reversed alias) that the Claude handlers decode before
// execution, so the middleware must decode it the same way.
func TestRequestLoggingWebTextClaudeCatalogIDSmallErrorLogsMetadataOnly(t *testing.T) {
	publishWebTextAliases(t, "web-a")
	for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
		for _, model := range []string{"claude-fable-5-dd-a-bew", "claude-fable-5-dd-a-bew(high)"} {
			payload := []byte(`{"messages":"` + webTextBodyMarker + `","model":"` + model + `"}`)
			logsDir, during := runWebTextRequest(t, webTextCase{path: path, payload: payload, status: 529})
			if during != 0 {
				t.Fatalf("%s %s: %d temp part dirs during processing, want 0", path, model, during)
			}
			logs := readErrorLogs(t, logsDir)
			if len(logs) != 1 || bytes.Contains(logs[0], []byte(webTextBodyMarker)) {
				t.Fatalf("%s %s: want one error log without body marker, got %d logs", path, model, len(logs))
			}
		}
	}
}

func TestRequestLoggingWebTextClaudeCatalogIDLargeStaysOffDisk(t *testing.T) {
	publishWebTextAliases(t, "web-a")
	for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
		for _, chunked := range []bool{false, true} {
			payload := largeWebTextPayload("claude-fable-5-dd-a-bew")
			logsDir, during := runWebTextRequest(t, webTextCase{path: path, payload: payload, status: 529, chunked: chunked})
			if during != 0 {
				t.Fatalf("%s chunked=%v: %d temp part dirs during processing, want 0", path, chunked, during)
			}
			logs := readErrorLogs(t, logsDir)
			if len(logs) != 1 || bytes.Contains(logs[0], []byte(webTextBodyMarker)) {
				t.Fatalf("%s chunked=%v: want one error log without body marker, got %d logs", path, chunked, len(logs))
			}
		}
	}
}

// An encoded catalog ID that decodes to a non web-text model keeps the normal behavior.
func TestRequestLoggingClaudeCatalogIDNonWebTextKeepsBody(t *testing.T) {
	publishWebTextAliases(t, "web-a")
	payload := largeWebTextPayload("claude-fable-5-dd-5-tpg")
	logsDir, during := runWebTextRequest(t, webTextCase{path: "/v1/messages", payload: payload, status: 529})
	if during == 0 {
		t.Fatal("non web-text large body was not spooled")
	}
	logs := readErrorLogs(t, logsDir)
	if len(logs) != 1 || !bytes.Contains(logs[0], payload) {
		t.Fatal("error log does not contain the non web-text request body")
	}
}

// The Gemini Interactions handler strips a "models/" resource-name prefix from the
// body model before execution, so the middleware must recognize "models/web-a".
func TestRequestLoggingWebTextInteractionsResourceNameSmallErrorLogsMetadataOnly(t *testing.T) {
	publishWebTextAliases(t, "web-a")
	for _, model := range []string{"models/web-a", "models/WEB-A(high)"} {
		payload := []byte(`{"input":"` + webTextBodyMarker + `","model":"` + model + `"}`)
		logsDir, during := runWebTextRequest(t, webTextCase{path: "/v1beta/interactions", payload: payload, status: 529})
		if during != 0 {
			t.Fatalf("%s: %d temp part dirs during processing, want 0", model, during)
		}
		logs := readErrorLogs(t, logsDir)
		if len(logs) != 1 || bytes.Contains(logs[0], []byte(webTextBodyMarker)) {
			t.Fatalf("%s: want one error log without body marker, got %d logs", model, len(logs))
		}
		if !bytes.Contains(logs[0], []byte("/v1beta/interactions")) || !bytes.Contains(logs[0], []byte("529")) {
			t.Fatalf("%s: error log is missing metadata:\n%s", model, logs[0])
		}
	}
}

func TestRequestLoggingWebTextInteractionsResourceNameLargeStaysOffDisk(t *testing.T) {
	publishWebTextAliases(t, "web-a")
	for _, chunked := range []bool{false, true} {
		payload := largeWebTextPayload("models/web-a")
		logsDir, during := runWebTextRequest(t, webTextCase{path: "/v1beta/interactions", payload: payload, status: 529, chunked: chunked})
		if during != 0 {
			t.Fatalf("chunked=%v: %d temp part dirs during processing, want 0", chunked, during)
		}
		logs := readErrorLogs(t, logsDir)
		if len(logs) != 1 || bytes.Contains(logs[0], []byte(webTextBodyMarker)) {
			t.Fatalf("chunked=%v: want one error log without body marker, got %d logs", chunked, len(logs))
		}
	}
}

// A resource name of a non web-text model on the Interactions route keeps the body.
func TestRequestLoggingInteractionsResourceNameNonWebTextKeepsBody(t *testing.T) {
	publishWebTextAliases(t, "web-a")
	payload := largeWebTextPayload("models/gemini-2.5-pro")
	logsDir, during := runWebTextRequest(t, webTextCase{path: "/v1beta/interactions", payload: payload, status: 529})
	if during == 0 {
		t.Fatal("non web-text large body was not spooled")
	}
	logs := readErrorLogs(t, logsDir)
	if len(logs) != 1 || !bytes.Contains(logs[0], payload) {
		t.Fatal("error log does not contain the non web-text request body")
	}
}

// TestRequestLoggingMetadataOnlySwitchMidBody switches the log to metadata only
// while the handler is still reading a chunked body: the spooled part is
// deleted at once, no further bytes are written, and the error log holds no body.
func TestRequestLoggingMetadataOnlySwitchMidBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logsDir := t.TempDir()
	logger := logging.NewFileRequestLogger(false, logsDir, "", 10)
	payload := largeWebTextPayload("web-a")
	partsAfterSwitch, partsAtEnd := -1, -1
	router := gin.New()
	router.Use(RequestLoggingMiddleware(logger))
	router.POST("/v1/responses", func(c *gin.Context) {
		head := make([]byte, len(payload)/2)
		if _, errRead := io.ReadFull(c.Request.Body, head); errRead != nil {
			t.Errorf("read head: %v", errRead)
		}
		logging.SwitchRequestLogToMetadataOnly(c)
		logging.SwitchRequestLogToMetadataOnly(c) // idempotent
		partsAfterSwitch = countTempParts(t, logsDir)
		tail, errRead := io.ReadAll(c.Request.Body)
		if errRead != nil || !bytes.Equal(append(head, tail...), payload) {
			t.Errorf("handler did not receive the complete body (err=%v)", errRead)
		}
		partsAtEnd = countTempParts(t, logsDir)
		c.Set("API_RESPONSE_ERROR", []*interfaces.ErrorMessage{{StatusCode: 529, Error: errors.New("upstream body " + webTextBodyMarker)}})
		c.Data(529, "application/json", []byte(`{"echo":"`+webTextBodyMarker+`"}`))
	})
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	request.ContentLength = -1
	router.ServeHTTP(httptest.NewRecorder(), request)

	if partsAfterSwitch != 0 || partsAtEnd != 0 {
		t.Fatalf("temp part dirs after switch = %d, after full read = %d, want 0", partsAfterSwitch, partsAtEnd)
	}
	logs := readErrorLogs(t, logsDir)
	if len(logs) != 1 {
		t.Fatalf("error logs = %d, want 1", len(logs))
	}
	if bytes.Contains(logs[0], []byte(webTextBodyMarker)) {
		t.Fatalf("error log contains a body:\n%.2000s", logs[0])
	}
}

// TestRequestLoggingMetadataOnlySwitchNoopWhenLoggerEnabled keeps full logs.
func TestRequestLoggingMetadataOnlySwitchNoopWhenLoggerEnabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logsDir := t.TempDir()
	logger := logging.NewFileRequestLogger(true, logsDir, "", 10)
	payload := []byte(`{"model":"plain","input":"` + webTextBodyMarker + `"}`)
	router := gin.New()
	router.Use(RequestLoggingMiddleware(logger))
	router.POST("/v1/responses", func(c *gin.Context) {
		_, _ = io.ReadAll(c.Request.Body)
		logging.SwitchRequestLogToMetadataOnly(c)
		c.Data(http.StatusOK, "application/json", []byte(`{}`))
	})
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(httptest.NewRecorder(), request)
	entries, _ := os.ReadDir(logsDir)
	found := false
	for _, entry := range entries {
		content, _ := os.ReadFile(filepath.Join(logsDir, entry.Name()))
		if bytes.Contains(content, []byte(webTextBodyMarker)) {
			found = true
		}
	}
	if !found {
		t.Fatal("enabled request log lost the request body")
	}
}
