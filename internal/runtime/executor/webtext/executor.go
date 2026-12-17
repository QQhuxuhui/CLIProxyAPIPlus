package webtext

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webimage"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	log "github.com/sirupsen/logrus"
)

// compactAlt is the Options.Alt value of /responses/compact requests.
const compactAlt = "responses/compact"

// streamChannelCapacity buffers translated chunks of one stream.
const streamChannelCapacity = 64

// Executor runs web text alias requests over the ChatGPT web conversation
// transport of the shared web image executor.
type Executor struct {
	cfg *config.Config
	img *webimage.Executor
}

// New creates a web text executor. img is the web image executor whose
// session pool and conversation transport are reused; it is also registered
// package-wide for RunDiscovery.
func New(cfg *config.Config, img *webimage.Executor) *Executor {
	registerImageExecutor(img)
	if img != nil && cfg != nil {
		registeredConfig.Store(cfg)
	}
	return &Executor{cfg: cfg, img: img}
}

// Identifier returns the provider key of the credentials this executor uses.
func (e *Executor) Identifier() string { return "codex" }

func (e *Executor) gatewayStatus() int {
	if e == nil || e.cfg == nil {
		return config.DefaultWebTextErrorStatus
	}
	return gatewayStatus(e.cfg.WebText.ErrorStatus)
}

// imagePlan returns the image plan of the logical request: the plan pinned
// before the first selection, or (on a path that did not go through the
// Manager) one decided now from the executor's own configuration.
func (e *Executor) imagePlan(ctx context.Context, alias, source string, original []byte) ImagePlan {
	if plan, ok := cliproxyexecutor.WebTextImagePlanPinned(ctx); ok {
		return plan
	}
	var cfg config.WebTextConfig
	if e != nil && e.cfg != nil {
		cfg = e.cfg.WebText
	}
	return cliproxyexecutor.PinWebTextImagePlan(ctx, PlanImages(cfg, alias, source, original))
}

func (e *Executor) maxConcurrency() int {
	if e == nil || e.cfg == nil || e.cfg.WebText.MaxConcurrencyPerAccount < 1 {
		return config.DefaultWebTextMaxConcurrencyPerAccount
	}
	return e.cfg.WebText.MaxConcurrencyPerAccount
}

// CredentialsFor builds the web transport credentials of a Codex OAuth auth.
// The OAuth access token wins over a legacy api_key attribute.
func CredentialsFor(cfg *config.Config, auth *cliproxyauth.Auth) webimage.Credentials {
	var creds webimage.Credentials
	if auth == nil {
		return creds
	}
	creds.AuthID = auth.ID
	if auth.Metadata != nil {
		if token, ok := auth.Metadata["access_token"].(string); ok {
			creds.AccessToken = strings.TrimSpace(token)
		}
		if accountID, ok := auth.Metadata["account_id"].(string); ok {
			creds.AccountID = strings.TrimSpace(accountID)
		}
	}
	if creds.AccessToken == "" && auth.Attributes != nil {
		creds.AccessToken = strings.TrimSpace(auth.Attributes["api_key"])
	}
	creds.ProxyURL = strings.TrimSpace(auth.ProxyURL)
	if creds.ProxyURL == "" && cfg != nil {
		creds.ProxyURL = cfg.ProviderProxyURLFor(auth.Provider, auth.ID)
	}
	return creds
}

// prepared is a validated web text request.
type prepared struct {
	alias          string
	from           sdktranslator.Format
	responseFormat sdktranslator.Format
	// originalPayload and body are the translator inputs (same as the codex executor).
	originalPayload []byte
	body            []byte
	web             *Request
	// inputTokens is the public input token count of the logical request:
	// the client's own content before any injection (R2-7). Usage,
	// CountTokens and Claude message_start report it; the limit checks
	// measure each attempt's actual text.
	inputTokens int
	// summaries is the client's own reasoning summary intent (R3-6) and
	// echo the request fields the Responses object echoes.
	summaries bool
	echo      ResponseEcho
	// uploads are the request images uploaded for uploadsKey (the account
	// of this attempt); the ACTION retry on the same account reuses them.
	uploads    []webimage.UploadedRef
	uploadsKey string
	// shape is the codex-shape block of the logical request (nil = off);
	// cachedTokens is the cached input it reports.
	shape        *config.WebTextCodexShape
	cachedTokens int
	// keepParallel keeps the echoed parallel_tool_calls under codex-shape
	// (alias parallel-tool-calls).
	keepParallel bool
}

// responseOptions returns the builder options of the request; stream splits
// text deltas into token pieces.
func (p *prepared) responseOptions(stream bool, accountKey string) ResponseOptions {
	echo := p.echo
	safetyID := ""
	if p.shape != nil {
		safetyID = safetyIdentifier(accountKey)
	}
	return ResponseOptions{
		Shape:          p.shape,
		KeepParallel:   p.keepParallel,
		CachedTokens:   p.cachedTokens,
		SafetyID:       safetyID,
		Model:          p.alias,
		InputTokens:    p.inputTokens,
		Summaries:      p.summaries,
		MergeSummaries: !stream && p.responseFormat != sdktranslator.FormatOpenAIResponse,
		Chunk:          stream,
		Echo:           &echo,
	}
}

// requestEcho returns the echoed response fields: the client's own Responses
// request when it is one, else the translated Codex body.
func requestEcho(from sdktranslator.Format, original, body []byte) ResponseEcho {
	if from == sdktranslator.FormatOpenAIResponse && len(original) > 0 {
		return NewResponseEcho(original)
	}
	return NewResponseEcho(body)
}

// summaryIntent reports whether the client asked for reasoning summaries,
// read from the original request in its own protocol (an admin payload rule
// that adds a summary does not count).
func summaryIntent(from sdktranslator.Format, original []byte) bool {
	return thinking.ExtractSummaryConfig(original, from.String()).Mode == thinking.SummaryEnabled
}

// prepare runs every local check and builds the web conversation in the
// order of spec §5: original-request validation, translation with the client
// output budget and parallel tool calls restored, thinking, payload rules,
// parallel tool call normalization, web message build.
func (e *Executor) prepare(ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*prepared, error) {
	status := e.gatewayStatus()
	if cliproxyexecutor.DownstreamWebsocket(ctx) {
		return nil, NewUnsupportedTransport(status)
	}
	if cliproxyexecutor.RequiredUpstreamWebsocket(ctx) {
		return nil, NewUnsupportedHistory(status, "the request continues an upstream websocket session")
	}
	if opts.Alt == compactAlt {
		return nil, NewCompactUnsupported()
	}
	from := opts.SourceFormat
	original := opts.ClientRequestBody
	if len(original) == 0 {
		original = req.Payload
	}
	alias := thinking.ParseSuffix(req.Model).ModelName
	// The image mode and its limits are fixed for the logical request.
	plan := e.imagePlan(ctx, alias, from.String(), original)
	imageLimit := plan.MaxImages
	if plan.Zip {
		imageLimit = plan.ZipMaxImages
	}
	if errValidate := ValidateOriginalWithImages(from.String(), original, status, imageLimit); errValidate != nil {
		return nil, errValidate
	}
	// An explicit reasoning level outside the alias range is rejected before
	// the generic conversion could lower it (U2).
	if errReasoning := validateReasoning(req.Model, from.String(), original); errReasoning != nil {
		return nil, errReasoning
	}
	to := sdktranslator.FormatCodex
	originalPayload := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayload = opts.OriginalRequest
	}
	// Client values are restored before thinking and payload rules, as on the
	// codex line (translateCodexRequestPair, restoreCodexMaxOutputTokens), so
	// admin payload rules win over them.
	body := helps.RestoreCodexClientParallelToolCalls(from.String(), original, sdktranslator.TranslateRequest(from, to, alias, req.Payload, opts.Stream))
	originalTranslated := body
	if !bytes.Equal(originalPayload, req.Payload) {
		originalTranslated = helps.RestoreCodexClientParallelToolCalls(from.String(), original, sdktranslator.TranslateRequest(from, to, alias, originalPayload, opts.Stream))
	}
	originalTranslated, body = helps.RestoreCodexMaxOutputTokensPair(originalTranslated, body, from, original)
	body, errThinking := helps.ApplyRequestThinking(body, req, opts, from.String(), to.String(), e.Identifier())
	if errThinking != nil {
		return nil, errThinking
	}
	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	requestPath := helps.PayloadRequestPath(opts)
	body = helps.ApplyPayloadConfigWithRequest(e.cfg, alias, to.String(), from.String(), "", body, originalTranslated, requestedModel, requestPath, opts.Headers)
	body = helps.NormalizeCodexParallelToolCalls(body, opts.Headers, false)
	// The codex-shape setting is fixed per logical request, like the tool
	// protocol below.
	shape, _ := cliproxyexecutor.PinWebTextCodexShape(ctx, aliasCodexShape(alias)).(*config.WebTextCodexShape)
	// A codex-shape response declares parallel_tool_calls false, so the
	// request runs without parallel calls whatever the client asked for,
	// unless the alias allows parallel tool calls (the response then echoes
	// the client's value).
	allowParallel := aliasParallelToolCalls(alias)
	parallel := ParallelToolCalls(body)
	if shape != nil && !allowParallel {
		parallel = false
	}
	web, errBuild := Build(BuildOptions{
		SourceFormat: from.String(),
		Original:     original,
		Body:         body,
		Parallel:     parallel,
		// Several ACTION blocks per reply only when the alias allows it and
		// the client allows parallel calls.
		ParallelActions: allowParallel && parallel,
		GatewayStatus:   status,
		MaxImages:       plan.MaxImages,
		ZipImages:       plan.Zip,
		ZipMaxImages:    plan.ZipMaxImages,
		ZipMaxBytes:     plan.ZipMaxBytes,
		// The setting is fixed per logical request (D13, D14): an attempt
		// on another account after a config reload keeps the protocol, the
		// fallback state and the send budget of the first attempt.
		ToolProtocol: cliproxyexecutor.PinWebTextToolProtocol(ctx, aliasToolProtocol(alias)),
	})
	if errBuild != nil {
		return nil, errBuild
	}
	// The public input count (R2-7) and the user's real texts (R3-3, R2-8)
	// come from the client's request before admin payload rules; body may
	// carry an admin instructions override or an interceptor's extra
	// message. The client's own body snapshot is used when present: a
	// request interceptor that rewrote the payload also replaced
	// OriginalRequest.
	clientSource, clientTranslated := originalPayload, originalTranslated
	if len(opts.ClientRequestBody) > 0 {
		clientSource = opts.ClientRequestBody
		clientTranslated = sdktranslator.TranslateRequest(from, to, alias, opts.ClientRequestBody, opts.Stream)
	}
	if public, user, errClient := ClientTexts(clientTranslated, from.String(), clientSource, status); errClient == nil {
		web.PublicTexts, web.UserTexts = public, user
	}
	web.Language = RequestLanguage(web.UserTexts, opts.Headers.Get("Accept-Language"))
	inputTokens, _, errMeasure := Measure(web.PublicTexts)
	if errMeasure != nil {
		return nil, errMeasure
	}
	cachedTokens := 0
	if shape != nil {
		// Every part of the shaped count comes from one version of the
		// request: the client's own, or the sent body when that one cannot
		// be read.
		input, errInput := ClientShapeInput(clientTranslated, from.String(), clientSource, status)
		if errInput != nil {
			if input, errInput = ClientShapeInput(body, from.String(), nil, status); errInput != nil {
				return nil, errInput
			}
		}
		if inputTokens, cachedTokens, errMeasure = shapeInputTokens(shape, input); errMeasure != nil {
			return nil, errMeasure
		}
	}
	return &prepared{
		shape:           shape,
		keepParallel:    allowParallel,
		cachedTokens:    cachedTokens,
		alias:           alias,
		from:            from,
		responseFormat:  cliproxyexecutor.ResponseFormatOrSource(opts),
		originalPayload: originalPayload,
		body:            body,
		web:             web,
		inputTokens:     inputTokens,
		summaries:       summaryIntent(from, original),
		echo:            requestEcho(from, original, body),
	}, nil
}

// attempt is one opened upstream conversation.
type attempt struct {
	sel     *selection
	release func()
	resp    *http.Response
	// accountKey is the upstream account captured when the request was sent.
	accountKey string
	// send is the send ticket of this conversation POST (nil when the POST
	// did not draw from a send budget).
	send *cliproxyexecutor.SendTicket
	// In-stream usage limit: seen once the limit frame was read, with the
	// cooldown end and whether it was applied for good.
	limitSeen    bool
	limitReset   time.Time
	limitApplied bool
}

// noteStreamLimit applies the cooldown of an in-stream usage limit as soon as
// the limit frame was read, once per attempt and before any cancellation
// check, so a client that goes away at the same moment cannot skip it.
func (a *attempt) noteStreamLimit(ctx context.Context, proc *Processor) {
	if a == nil || a.limitSeen || proc == nil || !proc.StreamLimited() {
		return
	}
	a.limitSeen = true
	a.limitReset, a.limitApplied = applyStreamLimit(ctx, a.accountKey, nowFunc())
	counters.streamLimit.Add(1)
}

// streamLimitError converts the finish error of an attempt that ended with
// the in-stream usage limit into the account hourly cap. A reply without any
// content or call gives its send back to the logical request's budget.
func (a *attempt) streamLimitError(ctx context.Context, proc *Processor, err error) error {
	if a == nil || err == nil || proc == nil || !proc.StreamLimited() {
		return err
	}
	a.noteStreamLimit(ctx, proc)
	if !proc.Produced() {
		a.send.Refund()
	}
	return &HourlyCapError{AccountKey: a.accountKey, ResetAt: a.limitReset, Applied: a.limitApplied, Source: cliproxyauth.WebTextCapSourceStreamLimit}
}

func (a *attempt) closeBody() {
	if a == nil || a.resp == nil || a.resp.Body == nil {
		return
	}
	if errClose := a.resp.Body.Close(); errClose != nil {
		log.Debugf("web text: close upstream body: %v", errClose)
	}
}

// open selects the candidate, checks the limits and opens the upstream
// conversation for web (the prepared request or its ACTION retry). The
// concurrency slot (release) must already be held; on error open has finished
// the selection and the caller only releases the slot.
func (e *Executor) open(ctx context.Context, auth *cliproxyauth.Auth, p *prepared, web *Request) (*attempt, error) {
	sel, errResolve := resolve(p.alias)
	if errResolve != nil {
		return nil, errResolve
	}
	_, errLimits := CheckLimits(web.Texts(), sel.candidate, e.gatewayStatus())
	if errLimits != nil {
		sel.finish(resultNotSent, "")
		return nil, errLimits
	}
	if errCtx := ctx.Err(); errCtx != nil {
		sel.finish(resultNotSent, "")
		return nil, errCtx
	}
	if e.img == nil {
		sel.finish(resultNotSent, "")
		return nil, &UpstreamFailure{Status: http.StatusServiceUnavailable, Code: "web_transport_unavailable", Message: "web text transport is not configured"}
	}
	// The account key is captured at send time so a later credential
	// replacement cannot move the hourly cap to another account.
	accountKey := cliproxyauth.CodexWebTextAccountKey(auth)
	uploads := len(web.Images)
	if web.Archive != nil {
		uploads = 1
		// Only paid accounts can open the archive. Selection already
		// restricts such a request to them; an account that got here anyway
		// is skipped without a penalty.
		if auth == nil || !cliproxyauth.IsPaidCodexPlan(auth.Attributes["plan_type"]) {
			sel.finish(resultNotSent, "")
			return nil, &AccountBusyError{AuthID: authID(auth)}
		}
	}
	if uploads > 0 && uploadBlocked(accountKey, nowFunc()) {
		// The account reached the upstream upload limit earlier: another
		// account serves the images, this one keeps serving text.
		sel.finish(resultNotSent, "")
		return nil, &AccountBusyError{AuthID: authID(auth)}
	}
	ticket, errReserve := reserveQuota(auth, nowFunc())
	if errReserve != nil {
		sel.finish(resultNotSent, "")
		if !errors.Is(errReserve, ErrReservationFull) {
			log.Debugf("web text: quota reservation failed: %v", errReserve)
		}
		return nil, &AccountBusyError{AuthID: authID(auth)}
	}
	// Only buffered tool requests (ACTION, and <tool_call> with history
	// calls) draw from the logical request's send budget (D14, D1): they are
	// the ones that may send a second conversation.
	creds := CredentialsFor(e.cfg, auth)
	if uploads > 0 && (p.uploadsKey != accountKey || len(p.uploads) != uploads) {
		var refs []webimage.UploadedRef
		var errUpload error
		if web.Archive != nil {
			var ref webimage.UploadedRef
			if ref, errUpload = e.img.UploadFile(ctx, creds, *web.Archive); errUpload == nil {
				refs = []webimage.UploadedRef{ref}
			}
		} else {
			refs, errUpload = e.img.UploadImages(ctx, creds, web.Images)
		}
		if errUpload != nil {
			ticket.Release()
			if webimage.IsUploadLimit(errUpload) && ctx.Err() == nil {
				blockUploads(accountKey, nowFunc())
				sel.finish(resultNotSent, "")
				log.Debugf("web text: account upload limit reached, image requests skip it for %s", uploadBlockDuration)
				return nil, &AccountBusyError{AuthID: authID(auth)}
			}
			return nil, e.mapOpenError(ctx, sel, accountKey, errUpload)
		}
		p.uploads, p.uploadsKey = refs, accountKey
		if web.Archive != nil {
			log.Debugf("web text: alias %s sends its images as a zip attachment (%d bytes)", p.alias, len(web.Archive.Data))
		} else {
			log.Debugf("web text: alias %s sends %d inline image(s)", p.alias, len(web.Images))
		}
	}
	var send *cliproxyexecutor.SendTicket
	resp, errOpen := e.img.OpenConversation(ctx, creds, webimage.ConversationRequest{
		Model:            sel.candidate.Model,
		Messages:         web.WebMessages(p.uploads...),
		Extra:            ThinkingEffortExtra(web.ReasoningEffort, sel.candidate),
		PromptForPrepare: web.PromptForPrepare,
		Language:         web.Language,
		CountSend:        web.BufferedTools(),
		OnSend:           func(t *cliproxyexecutor.SendTicket) { send = t },
	})
	if errOpen != nil {
		ticket.Release()
		if accountLevelOpenError(errOpen) {
			// The account refused this POST before any content: the send
			// does not count against the logical request (A2).
			send.Refund()
		}
		return nil, e.mapOpenError(ctx, sel, accountKey, errOpen)
	}
	ticket.Commit(nowFunc())
	return &attempt{sel: sel, resp: resp, accountKey: accountKey, send: send}, nil
}

// accountLevelOpenError reports a conversation POST refused for the account
// rather than the request: the HTTP 429 hourly cap or a 401 revocation.
func accountLevelOpenError(err error) bool {
	var upstream *webimage.UpstreamError
	if !errors.As(err, &upstream) || upstream == nil {
		return false
	}
	return upstream.HourlyCap || upstream.StatusCode() == http.StatusUnauthorized
}

// mapOpenError finishes the selection and maps a transport error: upstream
// hourly message cap -> HourlyCapError (the cooldown is applied through the
// quota hook exactly once, even when the client already went away), upstream
// length rejection -> context_length_exceeded, explicit model-not-found ->
// candidate_unavailable (local terminal), anything else as is (retryable
// through the conductor: 429/401/403/Cloudflare/5xx).
func (e *Executor) mapOpenError(ctx context.Context, sel *selection, accountKey string, err error) error {
	var budget *webimage.SendBudgetError
	if errors.As(err, &budget) {
		// Nothing was sent: the logical request ends here without another
		// account (local terminal).
		if errCtx := ctx.Err(); errCtx != nil {
			sel.finish(resultCancelled, "")
			return errCtx
		}
		sel.finish(resultNotSent, "")
		return NewSendBudgetExhausted(e.gatewayStatus())
	}
	var capped *webimage.UpstreamError
	if errors.As(err, &capped) && capped != nil && capped.HourlyCap {
		resetAt, applied := applyHourlyCap(accountKey, nowFunc())
		if errCtx := ctx.Err(); errCtx != nil {
			sel.finish(resultCancelled, "")
			return errCtx
		}
		sel.finish(resultNoEvidence, "")
		counters.hourlyCap.Add(1)
		return &HourlyCapError{AccountKey: accountKey, ResetAt: resetAt, Applied: applied}
	}
	if errCtx := ctx.Err(); errCtx != nil {
		sel.finish(resultCancelled, "")
		return errCtx
	}
	var upstream *webimage.UpstreamError
	if !errors.As(err, &upstream) || upstream == nil {
		if webimage.RequestSent(err) {
			// The prepare or conversation request reached the transport and
			// then failed (for example a dropped connection): a failed probe.
			sel.finish(resultNeutral, "")
			return err
		}
		// Session, bootstrap or Sentinel failures say nothing about the model.
		sel.finish(resultNoEvidence, "")
		return err
	}
	switch {
	case strings.EqualFold(upstream.Code, LengthExceededCode):
		sel.finish(resultNoEvidence, "")
		return NewContextLengthExceeded(e.gatewayStatus(), "upstream rejected the message length")
	case upstream.ModelNotFound:
		sel.finish(resultNotFound, "")
		return NewCandidateUnavailable(sel.candidate.Model)
	default:
		sel.finish(resultNeutral, "")
		return err
	}
}

// finishOutcome records the candidate result of a stream that reached Finish.
func finishOutcome(sel *selection, outcome *Outcome, errFinish error) {
	countOutcome(outcome)
	if errFinish == nil {
		slug := ""
		if outcome != nil {
			slug = outcome.ModelSlug
		}
		if sel.finish(resultSuccess, slug) {
			counters.modelMismatch.Add(1)
			log.Debugf("web text: alias %s candidate %s answered by %s", sel.alias, sel.candidate.Model, slug)
		}
		if slug == "" {
			counters.modelUnknown.Add(1)
		}
		return
	}
	switch {
	case outcome != nil && outcome.ModelNotFound:
		sel.finish(resultNotFound, "")
	case outcome != nil && (outcome.LengthExceeded || outcome.StreamLimit):
		sel.finish(resultNoEvidence, "")
	default:
		sel.finish(resultNeutral, "")
	}
}

func newReporter(ctx context.Context, e *Executor, alias string, auth *cliproxyauth.Auth) *helps.UsageReporter {
	reporter := helps.NewExecutorUsageReporter(ctx, e, alias, auth)
	reporter.SkipCodexSpeedObservation()
	return reporter
}

func usageDetail(u Usage) usage.Detail {
	return usage.Detail{
		InputTokens:     int64(u.InputTokens),
		OutputTokens:    int64(u.OutputTokens),
		ReasoningTokens: int64(u.ReasoningTokens),
		CachedTokens:    int64(u.CachedTokens),
		// The usage accounting reads the cached input from CacheReadTokens.
		CacheReadTokens: int64(u.CachedTokens),
		TotalTokens:     int64(u.TotalTokens),
	}
}

// shapeInputTokens returns the codex-shape input count of a request and the
// cached tokens it reports: the text, the images, the fixed overheads and,
// for a request without instructions or a system/developer message, the
// base-instructions prefix (then reported as cached).
func shapeInputTokens(shape *config.WebTextCodexShape, input ShapeInput) (tokens, cached int, err error) {
	text, _, errMeasure := Measure(input.Texts)
	if errMeasure != nil {
		return 0, 0, errMeasure
	}
	total := int64(text) + input.ImageTokens + int64(shape.EffectiveInputOverheadTokens())
	if input.HasSystem {
		total += int64(shape.EffectiveInstructionsOverheadTokens())
	}
	if input.ToolCount > 0 {
		toolTokens, errCount := CountTokens(input.ToolText)
		if errCount != nil {
			return 0, 0, errCount
		}
		total += int64(toolTokens) + int64(shape.EffectiveToolsBaseOverheadTokens()) + int64(input.ToolCount)*int64(shape.EffectiveToolOverheadTokens())
	}
	if !input.HasSystem && shape.PrefixTokens > 0 {
		total += int64(shape.PrefixTokens)
		cached = shape.PrefixCachedTokens
	}
	tokens = clampTokens(total)
	return tokens, min(cached, tokens), nil
}

// safetyIdentifier returns the safety_identifier of an upstream account:
// "user-" and 24 letters or digits derived from the account key, the same
// for every response of that account.
func safetyIdentifier(accountKey string) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	sum := sha256.Sum256([]byte("webtext-safety-id\x00" + accountKey))
	out := make([]byte, 0, len("user-")+24)
	out = append(out, "user-"...)
	for _, b := range sum[:24] {
		out = append(out, alphabet[int(b)%len(alphabet)])
	}
	return string(out)
}

// readLine reads one SSE line (without the trailing newline).
func readLine(r *bufio.Reader) (string, error) {
	line, errRead := r.ReadString('\n')
	return strings.TrimRight(line, "\r\n"), errRead
}

// feed decodes one line and hands its events to the processor. It returns the
// released operations and whether reading must stop. An error (for example a
// failed message status) decoded from the frame takes precedence over the rest
// of the frame: its text is not released, so a stop sequence or budget end in
// that text cannot turn the failed frame into a success terminal.
func feed(dec *Decoder, proc *Processor, line string) ([]Op, bool) {
	events := dec.FeedLine(line)
	for _, ev := range events {
		if ev.Kind == EventStreamError {
			return proc.Handle(ev)
		}
	}
	var ops []Op
	for _, ev := range events {
		released, stop := proc.Handle(ev)
		ops = append(ops, released...)
		if stop {
			return ops, true
		}
	}
	return ops, false
}

// readReply reads the whole upstream reply of at into proc and returns the
// released operations and the read error (nil for EOF).
func readReply(ctx context.Context, at *attempt, dec *Decoder, proc *Processor) ([]Op, error) {
	reader := bufio.NewReader(at.resp.Body)
	var ops []Op
	for {
		line, errRead := readLine(reader)
		if line != "" {
			released, stop := feed(dec, proc, line)
			ops = append(ops, released...)
			if stop {
				at.noteStreamLimit(ctx, proc)
				return ops, nil
			}
		}
		if errRead != nil {
			if !errors.Is(errRead, io.EOF) {
				return ops, errRead
			}
			return ops, nil
		}
	}
}

// resolveAction runs the fallback of a buffered tool request (§4.5: ACTION,
// and <tool_call> with history calls) for a complete first reply without a
// valid call (a give-up included), before anything reached the client:
//  1. a lossless rewrite of the first finished built-in container.exec
//     command into exec_command (not for a give-up reply or one with
//     unknown content);
//  2. otherwise one internal retry on the same account (quota reserved
//     again, send budget drawn by the transport) with the reminder after the
//     last user message; its reply is judged without another fallback.
//
// It returns the attempt whose selection the caller still has to finish, or
// nil when the request already ended with the returned error.
func (e *Executor) resolveAction(ctx context.Context, auth *cliproxyauth.Auth, p *prepared, at *attempt, dec *Decoder, proc *Processor, outcome *Outcome, errFinish error) (*attempt, []Op, *Outcome, error) {
	// A give-up reply, or one with unknown content that may hide a give-up,
	// has no valid call of its own: a built-in command it ran upstream is
	// never handed to the client; only the reminder applies.
	if !skipsExecRewrite(errFinish) {
		if call, msgID := rewriteContainerExec(p.web.Tools, dec.ContainerExecCommands(), nil); call != nil {
			counters.actionRewriteExec.Add(1)
			outcome.ToolCalls = 1
			// The call keeps the place of its built-in command among the
			// reply's reasoning (R3-4).
			return at, proc.PlaceRewrite(call, msgID), outcome, nil
		}
	}
	log.Debugf("web text: alias %s ACTION reply needs a retry: %v", p.alias, errFinish)
	// The first reply was a complete model answer.
	finishOutcome(at.sel, outcome, nil)
	at.closeBody()
	counters.actionRetry.Add(1)
	// From here on the logical request is in the fallback (D13): an attempt
	// on another account after a retryable failure before the reminder was
	// sent continues with the reminder and accepts only a valid call.
	cliproxyexecutor.MarkWebTextActionFallback(ctx)
	retry := p.web.RetryRequest()
	next, errOpen := e.open(ctx, auth, p, retry)
	if errOpen != nil {
		var busy *AccountBusyError
		if errors.As(errOpen, &busy) {
			// The quota reservation failed: the retry cannot run, so the
			// reply stays without a valid action.
			return nil, nil, nil, NewToolProtocolError(e.gatewayStatus(), "no valid ACTION and the retry could not be sent")
		}
		return nil, nil, nil, errOpen
	}
	retryDec := NewDecoder()
	retryProc := NewProcessor(ProcessorOptions{Request: retry, GatewayStatus: e.gatewayStatus(), CandidateModel: next.sel.candidate.Model, Buffered: true, ActionFinal: true, Shape: p.shape})
	ops, readErr := readReply(ctx, next, retryDec, retryProc)
	next.closeBody()
	if errCtx := ctx.Err(); errCtx != nil {
		next.sel.finish(resultCancelled, "")
		return nil, nil, nil, errCtx
	}
	more, retryOutcome, errRetry := retryProc.Finish(readErr)
	errRetry = next.streamLimitError(ctx, retryProc, errRetry)
	if errRetry == nil {
		counters.actionRetryOK.Add(1)
	}
	return next, append(ops, more...), retryOutcome, errRetry
}

// attemptRequest returns the request to send for this account attempt and
// whether it is the final attempt of a buffered tool request. When the
// logical request already entered the fallback on an earlier account (the
// reminder retry failed before it was sent, and the conductor moved on), the
// attempt sends the reminder form and only a valid call succeeds (D13, D14,
// D1).
func (e *Executor) attemptRequest(ctx context.Context, p *prepared) (*Request, bool) {
	if p.web.BufferedTools() && cliproxyexecutor.WebTextActionFallback(ctx) {
		if retry := p.web.RetryRequest(); retry != nil {
			return retry, true
		}
	}
	return p.web, false
}

// zipAccountUnavailable reports, before the request is built, an account that
// cannot serve the zip request of ctx: one without a paid plan, or one at its
// upload limit. Building decodes and packs every image, so an account that
// would be skipped anyway is skipped first; the Manager then moves on to the
// next account without that cost.
func zipAccountUnavailable(ctx context.Context, auth *cliproxyauth.Auth) error {
	plan, ok := cliproxyexecutor.WebTextImagePlanPinned(ctx)
	if !ok || !plan.Zip {
		return nil
	}
	if auth == nil || !cliproxyauth.IsPaidCodexPlan(auth.Attributes["plan_type"]) || uploadBlocked(cliproxyauth.CodexWebTextAccountKey(auth), nowFunc()) {
		return &AccountBusyError{AuthID: authID(auth)}
	}
	return nil
}

// prepareWithSlot builds the request and takes the account's concurrency
// slot. A zip request takes the slot (and checks the account) before it is
// built, so a busy account is skipped without decoding and packing the
// images; every other request is built first, as before, so its local errors
// do not depend on the account being free. The caller releases the slot.
func (e *Executor) prepareWithSlot(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*prepared, func(), error) {
	var release func()
	if plan, ok := cliproxyexecutor.WebTextImagePlanPinned(ctx); ok && plan.Zip {
		if errSkip := zipAccountUnavailable(ctx, auth); errSkip != nil {
			return nil, nil, errSkip
		}
		if release = acquireAccountSlot(auth, e.maxConcurrency()); release == nil {
			return nil, nil, &AccountBusyError{AuthID: authID(auth)}
		}
	}
	p, errPrepare := e.prepare(ctx, req, opts)
	if errPrepare != nil {
		if release != nil {
			release()
		}
		return nil, nil, errPrepare
	}
	if release == nil {
		if release = acquireAccountSlot(auth, e.maxConcurrency()); release == nil {
			return nil, nil, &AccountBusyError{AuthID: authID(auth)}
		}
	}
	return p, release, nil
}

// Execute runs a non-streaming web text request.
func (e *Executor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	counters.requests.Add(1)
	defer func() { countError(err) }()
	p, release, err := e.prepareWithSlot(ctx, auth, req, opts)
	if err != nil {
		return resp, err
	}
	defer release()
	reporter := newReporter(ctx, e, p.alias, auth)
	defer reporter.TrackFailure(ctx, &err)

	web, actionFinal := e.attemptRequest(ctx, p)
	at, err := e.open(ctx, auth, p, web)
	if err != nil {
		return resp, err
	}
	defer func() { at.closeBody() }()

	dec := NewDecoder()
	proc := NewProcessor(ProcessorOptions{Request: web, GatewayStatus: e.gatewayStatus(), CandidateModel: at.sel.candidate.Model, Buffered: true, ActionFinal: actionFinal, Shape: p.shape})
	ops, readErr := readReply(ctx, at, dec, proc)
	at.closeBody()
	if errCtx := ctx.Err(); errCtx != nil {
		at.sel.finish(resultCancelled, "")
		return resp, errCtx
	}
	more, outcome, errFinish := proc.Finish(readErr)
	errFinish = at.streamLimitError(ctx, proc, errFinish)
	if actionFinal && errFinish == nil {
		counters.actionRetryOK.Add(1)
	}
	if isActionUnresolved(errFinish) {
		final, resolved, resolvedOutcome, errResolved := e.resolveAction(ctx, auth, p, at, dec, proc, outcome, errFinish)
		if final == nil {
			return resp, errResolved
		}
		at, ops, more, outcome, errFinish = final, nil, resolved, resolvedOutcome, errResolved
	}
	finishOutcome(at.sel, outcome, errFinish)
	if errFinish != nil {
		return resp, errFinish
	}
	ops = append(ops, more...)
	terminal, est := BuildNonStreamWith(p.responseOptions(false, at.accountKey), ops, outcome.Incomplete)
	var param any
	out := sdktranslator.TranslateNonStream(ctx, sdktranslator.FormatCodex, p.responseFormat, p.alias, p.originalPayload, p.body, terminal, &param)
	if p.responseFormat == sdktranslator.FormatOpenAI && outcome.End == EndProxyStop {
		out = RewriteChatFinishReason(out)
	}
	reporter.Publish(ctx, usageDetail(est))
	return cliproxyexecutor.Response{Payload: out, UsageEstimated: true}, nil
}

// ExecuteStream runs a streaming web text request. It reads the upstream
// synchronously until the first output is committed (or the stream ends);
// every failure before that is returned as the function error. After the
// commit the rest is read in a goroutine and failures become Chunk{Err}.
func (e *Executor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	counters.requests.Add(1)
	defer func() { countError(err) }()
	p, release, err := e.prepareWithSlot(ctx, auth, req, opts)
	if err != nil {
		return nil, err
	}
	handedOff := false
	defer func() {
		if !handedOff {
			release()
		}
	}()
	reporter := newReporter(ctx, e, p.alias, auth)
	defer reporter.TrackFailure(ctx, &err)

	web, actionFinal := e.attemptRequest(ctx, p)
	at, err := e.open(ctx, auth, p, web)
	if err != nil {
		return nil, err
	}

	// Buffered tool requests (ACTION, and <tool_call> with history calls)
	// hold every output until Finish (D2, D1): the synchronous loop below
	// reads them to the end, so nothing reaches the client before the
	// result, including the fallback, is decided. Recognized output (a
	// commit inside the processor) is not a client event in this mode.
	hold := web.BufferedTools()
	dec := NewDecoder()
	proc := NewProcessor(ProcessorOptions{Request: web, GatewayStatus: e.gatewayStatus(), CandidateModel: at.sel.candidate.Model, Buffered: hold, ActionFinal: actionFinal, Shape: p.shape})
	reader := bufio.NewReader(at.resp.Body)
	var pending []Op
	var readErr error
	ended := false
	for hold || !proc.Committed() {
		line, errRead := readLine(reader)
		if line != "" {
			released, stop := feed(dec, proc, line)
			pending = append(pending, released...)
			if stop {
				at.noteStreamLimit(ctx, proc)
				ended = true
				break
			}
		}
		if errRead != nil {
			if !errors.Is(errRead, io.EOF) {
				readErr = errRead
			}
			ended = true
			break
		}
	}

	var final *finalState
	if ended {
		at.closeBody()
		if errCtx := ctx.Err(); errCtx != nil {
			at.sel.finish(resultCancelled, "")
			return nil, errCtx
		}
		committedBefore := !hold && proc.Committed()
		more, outcome, errFinish := proc.Finish(readErr)
		errFinish = at.streamLimitError(ctx, proc, errFinish)
		if actionFinal && errFinish == nil {
			counters.actionRetryOK.Add(1)
		}
		if isActionUnresolved(errFinish) {
			final, resolved, resolvedOutcome, errResolved := e.resolveAction(ctx, auth, p, at, dec, proc, outcome, errFinish)
			if final == nil {
				return nil, errResolved
			}
			at, pending, more, outcome, errFinish = final, nil, resolved, resolvedOutcome, errResolved
		}
		if errFinish != nil && !committedBefore {
			finishOutcome(at.sel, outcome, errFinish)
			return nil, errFinish
		}
		final = &finalState{ops: more, outcome: outcome, err: errFinish}
	}

	s := &streamRun{
		ctx:      ctx,
		p:        p,
		at:       at,
		dec:      dec,
		proc:     proc,
		reader:   reader,
		reporter: reporter,
		release:  release,
		builder:  NewResponseBuilderWith(p.responseOptions(true, at.accountKey)),
		out:      make(chan cliproxyexecutor.StreamChunk, streamChannelCapacity),
	}
	if p.from == sdktranslator.FormatClaude && p.responseFormat == sdktranslator.FormatClaude {
		// The Claude terminal usage reports the input without the cached
		// tokens (codex-shape), so message_start does the same.
		s.claude = helps.NewClaudeInputTokenStateWithCount(p.from, sdktranslator.FormatCodex, p.responseFormat, int64(p.inputTokens-p.cachedTokens))
	}
	handedOff = true
	go s.run(pending, final)
	return &cliproxyexecutor.StreamResult{Chunks: s.out, UsageEstimated: true}, nil
}

// finalState is the result of Processor.Finish when the stream ended during
// the synchronous phase.
type finalState struct {
	ops     []Op
	outcome *Outcome
	err     error
}

// streamRun delivers a committed web text stream.
type streamRun struct {
	ctx      context.Context
	p        *prepared
	at       *attempt
	dec      *Decoder
	proc     *Processor
	reader   *bufio.Reader
	reporter *helps.UsageReporter
	release  func()
	builder  *ResponseBuilder
	claude   *helps.ClaudeInputTokenState
	param    any
	out      chan cliproxyexecutor.StreamChunk
}

// emit translates codex event lines and sends the client chunks. It returns
// false when the client went away.
func (s *streamRun) emit(lines [][]byte, rewriteStop bool) bool {
	for _, line := range lines {
		if len(line) == 0 {
			continue
		}
		chunks := helps.TranslateStreamEstimatedUsage(s.ctx, sdktranslator.FormatCodex, s.p.responseFormat, s.p.alias, s.p.originalPayload, s.p.body, line, &s.param, s.claude)
		for _, chunk := range chunks {
			if rewriteStop {
				chunk = RewriteChatFinishReason(chunk)
			}
			if s.p.responseFormat == sdktranslator.FormatOpenAIResponse {
				chunk = withEventLine(chunk)
			}
			select {
			case s.out <- cliproxyexecutor.StreamChunk{Payload: chunk}:
			case <-s.ctx.Done():
				return false
			}
		}
	}
	return true
}

func (s *streamRun) fail(err error) {
	select {
	case s.out <- cliproxyexecutor.StreamChunk{Err: err}:
	case <-s.ctx.Done():
	}
}

func (s *streamRun) run(pending []Op, final *finalState) {
	defer close(s.out)
	defer s.release()
	defer s.at.closeBody()

	cancelled := func() {
		s.at.closeBody()
		s.at.sel.finish(resultCancelled, "")
	}
	if !s.emit(s.builder.Start(), false) || !s.emit(s.builder.Apply(pending), false) {
		cancelled()
		return
	}
	if final == nil {
		var readErr error
		for {
			line, errRead := readLine(s.reader)
			if line != "" {
				released, stop := feed(s.dec, s.proc, line)
				if stop {
					s.at.noteStreamLimit(s.ctx, s.proc)
				}
				if !s.emit(s.builder.Apply(released), false) {
					cancelled()
					return
				}
				if stop {
					break
				}
			}
			if errRead != nil {
				if !errors.Is(errRead, io.EOF) {
					readErr = errRead
				}
				break
			}
		}
		s.at.closeBody()
		if s.ctx.Err() != nil {
			s.at.sel.finish(resultCancelled, "")
			return
		}
		ops, outcome, errFinish := s.proc.Finish(readErr)
		errFinish = s.at.streamLimitError(s.ctx, s.proc, errFinish)
		final = &finalState{ops: ops, outcome: outcome, err: errFinish}
	}
	finishOutcome(s.at.sel, final.outcome, final.err)
	if final.err != nil {
		countError(final.err)
		s.reporter.PublishFailure(s.ctx, final.err)
		s.fail(final.err)
		return
	}
	rewrite := s.p.responseFormat == sdktranslator.FormatOpenAI && final.outcome.End == EndProxyStop
	if !s.emit(s.builder.Apply(final.ops), false) {
		return
	}
	lines := s.builder.Finish(final.outcome.Incomplete)
	s.reporter.Publish(s.ctx, usageDetail(s.builder.Usage()))
	s.emit(lines, rewrite)
}

func authID(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	return auth.ID
}

// CountTokens estimates the o200k input tokens of the client's own content
// (the public count also used for usage; R2-7).
func (e *Executor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	defer func() { countError(err) }()
	p, err := e.prepare(ctx, req, opts)
	if err != nil {
		return resp, err
	}
	tokens := p.inputTokens
	usageJSON := fmt.Sprintf(`{"response":{"usage":{"input_tokens":%d,"output_tokens":0,"total_tokens":%d}}}`, tokens, tokens)
	out := sdktranslator.TranslateTokenCount(ctx, sdktranslator.FormatCodex, p.responseFormat, int64(tokens), []byte(usageJSON))
	return cliproxyexecutor.Response{Payload: out, UsageEstimated: true}, nil
}
