package management

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/auth/codex"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	siwcBindTTL          = 5 * time.Minute
	siwcExchangeTimeout  = time.Minute
	siwcStatusPageSize   = 100
	siwcStatusMaxPage    = 1000
	siwcCallbackBodySize = 64 << 10
)

type siwcOAuthService interface {
	GenerateSIWCAuthURL(state, nonce, deviceID, redirectURI string, pkce *codex.PKCECodes) (string, error)
	GenerateSIWCReauthURL(clientID, state, nonce, deviceID, redirectURI string, pkce *codex.PKCECodes) (string, error)
	ExchangeSIWCCodeForTokens(ctx context.Context, code, clientID, redirectURI, deviceID string, pkce *codex.PKCECodes) (*codex.CodexSIWCTokenData, error)
}

// siwcSession is one pending binding. Everything a callback must not influence is kept here:
// target, registration, account, PKCE verifier and device.
type siwcSession struct {
	state      string
	targetID   string
	name       string
	epoch      uint64
	accountID  string
	path       string
	source     string
	deviceID   string
	clientID   string
	pkce       *codex.PKCECodes
	service    siwcOAuthService
	expiresAt  time.Time
	exchanging bool
	// replaced is set when the credential file was uploaded again or deleted during the exchange.
	replaced bool
}

var (
	errSIWCPending      = errors.New("a SIWC binding is already pending for this credential")
	errSIWCUnknownState = errors.New("unknown or expired SIWC state")
	errSIWCUsedState    = errors.New("this SIWC state is already being completed")
)

// siwcSessionStore keeps at most one pending binding per credential, in memory only.
type siwcSessionStore struct {
	mu       sync.Mutex
	sessions map[string]*siwcSession
}

// purgeLocked drops expired waiting sessions. An exchanging one is dropped by its own callback.
func (s *siwcSessionStore) purgeLocked(now time.Time) {
	for state, session := range s.sessions {
		if !session.exchanging && !session.expiresAt.After(now) {
			delete(s.sessions, state)
		}
	}
}

func (s *siwcSessionStore) add(session *siwcSession, restart bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeLocked(time.Now())
	for state, existing := range s.sessions {
		if existing.targetID != session.targetID {
			continue
		}
		if existing.exchanging || !restart {
			return errSIWCPending
		}
		delete(s.sessions, state)
	}
	if s.sessions == nil {
		s.sessions = make(map[string]*siwcSession)
	}
	s.sessions[session.state] = session
	return nil
}

func (s *siwcSessionStore) get(state string) (*siwcSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeLocked(time.Now())
	session, ok := s.sessions[state]
	if !ok {
		return nil, errSIWCUnknownState
	}
	if session.exchanging {
		return nil, errSIWCUsedState
	}
	return session, nil
}

// claim consumes a state. The session keeps occupying its credential until finish.
func (s *siwcSessionStore) claim(session *siwcSession) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeLocked(time.Now())
	if s.sessions[session.state] != session {
		return errSIWCUnknownState
	}
	if session.exchanging {
		return errSIWCUsedState
	}
	session.exchanging = true
	return nil
}

func (s *siwcSessionStore) finish(session *siwcSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions[session.state] == session {
		delete(s.sessions, session.state)
	}
}

// dropFile ends the pending binding of a credential file that is about to be deleted or uploaded
// again. One that is exchanging keeps its slot, but its result will be refused.
func (s *siwcSessionStore) dropFile(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	path = cleanAuthFilePath(path)
	for state, session := range s.sessions {
		if cleanAuthFilePath(session.path) != path && cleanAuthFilePath(session.source) != path {
			continue
		}
		if session.exchanging {
			session.replaced = true
			continue
		}
		delete(s.sessions, state)
	}
}

// checkCurrent refuses the result of a binding whose credential file was replaced meanwhile. It runs
// under the file lock: an upload marks the session first and then waits for that lock.
func (s *siwcSessionStore) checkCurrent(session *siwcSession) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if session.replaced {
		return codex.ErrSIWCTarget
	}
	return nil
}

func siwcError(c *gin.Context, status int, code, message string) {
	c.JSON(status, gin.H{"status": "error", "code": code, "error": message})
}

func (h *Handler) findAuthByName(name string) *coreauth.Auth {
	if auth, ok := h.authManager.GetByID(name); ok {
		return auth
	}
	for _, auth := range h.authManager.List() {
		if auth.FileName == name {
			return auth
		}
	}
	return nil
}

func siwcAuthName(auth *coreauth.Auth) string {
	if name := strings.TrimSpace(auth.FileName); name != "" {
		return name
	}
	return auth.ID
}

func (h *Handler) siwcStatusItem(auth *coreauth.Auth, now time.Time) gin.H {
	email, _ := auth.Metadata["email"].(string)
	item := gin.H{
		"name":       siwcAuthName(auth),
		"account_id": codex.CredentialAccountID(auth.Metadata),
		"email":      email,
		"eligible":   h.authManager.CodexSIWCEligible(auth),
		"bound":      coreauth.CodexSIWCBound(auth),
		"use_siwc":   coreauth.IsCodexUseSIWC(auth),
		"status":     coreauth.CodexSIWCStateOf(auth, now),
	}
	if expiry, ok := coreauth.CodexSIWCExpiry(auth); ok {
		item["expires_at"] = expiry.UTC().Format(time.RFC3339)
	}
	return item
}

// GetSIWCStatus reports the SIWC state of one Codex credential (?name=) or a page of all of them
// (?status=&offset=&limit=). It reads memory only and triggers no refresh.
func (h *Handler) GetSIWCStatus(c *gin.Context) {
	if h.authManager == nil {
		siwcError(c, http.StatusServiceUnavailable, "unavailable", "core auth manager unavailable")
		return
	}
	now := time.Now()
	isCodex := func(auth *coreauth.Auth) bool {
		return auth != nil && strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") && auth.AuthKind() == coreauth.AuthKindOAuth
	}
	if name := strings.TrimSpace(c.Query("name")); name != "" {
		auth := h.findAuthByName(name)
		if !isCodex(auth) {
			siwcError(c, http.StatusNotFound, "not_found", "Codex credential not found")
			return
		}
		c.JSON(http.StatusOK, h.siwcStatusItem(auth, now))
		return
	}

	offset, errOffset := siwcQueryInt(c, "offset", 0)
	limit, errLimit := siwcQueryInt(c, "limit", siwcStatusPageSize)
	if errOffset != nil || errLimit != nil || limit == 0 {
		siwcError(c, http.StatusBadRequest, "invalid_request", "offset and limit must be non-negative integers")
		return
	}
	limit = min(limit, siwcStatusMaxPage)
	filter := coreauth.CodexSIWCState(strings.ToLower(strings.TrimSpace(c.Query("status"))))
	counts := map[coreauth.CodexSIWCState]int{
		coreauth.CodexSIWCUnbound: 0, coreauth.CodexSIWCOff: 0, coreauth.CodexSIWCValid: 0,
		coreauth.CodexSIWCRefreshDue: 0, coreauth.CodexSIWCInvalid: 0,
	}
	if _, known := counts[filter]; filter != "" && !known {
		siwcError(c, http.StatusBadRequest, "invalid_request", "unknown status filter")
		return
	}
	matched := make([]*coreauth.Auth, 0)
	for _, auth := range h.authManager.List() {
		if !isCodex(auth) {
			continue
		}
		state := coreauth.CodexSIWCStateOf(auth, now)
		counts[state]++
		if filter == "" || state == filter {
			matched = append(matched, auth)
		}
	}
	sort.Slice(matched, func(i, j int) bool { return siwcAuthName(matched[i]) < siwcAuthName(matched[j]) })
	total := len(matched)
	start := min(offset, total)
	items := make([]gin.H, 0, min(limit, total-start))
	for _, auth := range matched[start:min(start+limit, total)] {
		items = append(items, h.siwcStatusItem(auth, now))
	}
	c.JSON(http.StatusOK, gin.H{"total": total, "counts": counts, "items": items})
}

func siwcQueryInt(c *gin.Context, key string, fallback int) (int, error) {
	raw := strings.TrimSpace(c.Query(key))
	if raw == "" {
		return fallback, nil
	}
	value, errParse := strconv.Atoi(raw)
	if errParse != nil || value < 0 {
		return 0, errors.New("invalid number")
	}
	return value, nil
}

// PostSIWCBind starts a Sign in with ChatGPT binding for one existing Codex credential and
// returns the authorization URL. No listener is started: the final loopback URL of the browser
// is submitted to PostSIWCCallback.
func (h *Handler) PostSIWCBind(c *gin.Context) {
	if h.authManager == nil {
		siwcError(c, http.StatusServiceUnavailable, "unavailable", "core auth manager unavailable")
		return
	}
	var req struct {
		Name    string `json:"name"`
		Restart bool   `json:"restart"`
	}
	if errBind := c.ShouldBindJSON(&req); errBind != nil || strings.TrimSpace(req.Name) == "" {
		siwcError(c, http.StatusBadRequest, "invalid_request", "name is required")
		return
	}
	target := h.findAuthByName(strings.TrimSpace(req.Name))
	if target == nil {
		siwcError(c, http.StatusNotFound, "not_found", "auth file not found")
		return
	}
	path, errPath := h.authManager.CodexSIWCPath(target)
	if errPath != nil {
		siwcError(c, http.StatusBadRequest, "not_eligible", "SIWC binding requires a file-backed Codex OAuth credential with tokens and account_id")
		return
	}
	session, authURL, errSession := h.newSIWCSession(target, path)
	if errSession != nil {
		log.Errorf("start SIWC binding: %v", errSession)
		siwcError(c, http.StatusInternalServerError, "internal_error", "failed to prepare the SIWC authorization")
		return
	}
	if errAdd := h.siwc.add(session, req.Restart); errAdd != nil {
		siwcError(c, http.StatusConflict, "pending", errAdd.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"status": "ok", "name": session.name, "url": authURL, "state": session.state, "expires_in": int(siwcBindTTL.Seconds()),
	})
}

func (h *Handler) newSIWCSession(target *coreauth.Auth, path string) (*siwcSession, string, error) {
	section, _ := target.Metadata[codex.SIWCKey].(map[string]any)
	deviceID, _ := section["device_id"].(string)
	deviceID = strings.ToLower(strings.TrimSpace(deviceID))
	if !codex.IsValidUUID(deviceID) {
		deviceID = uuid.NewString()
	}
	clientID, _ := section["client_id"].(string)
	clientID = strings.TrimSpace(clientID)
	pkce, errPKCE := codex.GeneratePKCECodes()
	state, errState := codex.GenerateRandomBase64URL()
	nonce, errNonce := codex.GenerateRandomBase64URL()
	if errRandom := errors.Join(errPKCE, errState, errNonce); errRandom != nil {
		return nil, "", errRandom
	}
	// The same inputs as for requests, so the binding leaves from the credential's own address.
	proxyURL := h.cfg.ResolveProxyURLFor(target.ProxyURL, "codex", target.ID)
	var service siwcOAuthService
	if h.siwcOAuthFactory != nil {
		service = h.siwcOAuthFactory(proxyURL)
	} else {
		service = codex.NewCodexAuthWithProxyURL(h.cfg, proxyURL)
	}
	var authURL string
	var errURL error
	if clientID != "" {
		authURL, errURL = service.GenerateSIWCReauthURL(clientID, state, nonce, deviceID, codex.SIWCRedirectURI, pkce)
	} else {
		authURL, errURL = service.GenerateSIWCAuthURL(state, nonce, deviceID, codex.SIWCRedirectURI, pkce)
	}
	if errURL != nil {
		return nil, "", errURL
	}
	return &siwcSession{
		state: state, targetID: target.ID, name: siwcAuthName(target), epoch: target.RegistrationEpoch,
		accountID: codex.CredentialAccountID(target.Metadata), path: path, source: authAttribute(target, coreauth.AttributePath), deviceID: deviceID, clientID: clientID,
		pkce: pkce, service: service, expiresAt: time.Now().Add(siwcBindTTL),
	}, authURL, nil
}

type siwcCallback struct {
	RedirectURL string `json:"redirect_url"`
	State       string `json:"state"`
	Code        string `json:"code"`
	ClientID    string `json:"client_id"`
	Error       string `json:"error"`
}

// resolve merges the parameters of redirect_url into the explicit fields. Repeated or conflicting
// values are rejected.
func (cb *siwcCallback) resolve() error {
	fields := map[string]*string{"state": &cb.State, "code": &cb.Code, "client_id": &cb.ClientID, "error": &cb.Error}
	for _, field := range fields {
		*field = strings.TrimSpace(*field)
	}
	raw := strings.TrimSpace(cb.RedirectURL)
	if raw == "" {
		return nil
	}
	parsed, errParse := url.Parse(raw)
	if errParse != nil || parsed.Scheme != "http" || parsed.User != nil || parsed.Fragment != "" ||
		parsed.Host != codex.SIWCCallbackHost+":"+strconv.Itoa(codex.SIWCCallbackPort) || parsed.Path != codex.SIWCCallbackPath {
		return errors.New("redirect_url is not the SIWC callback URL")
	}
	query, errQuery := url.ParseQuery(parsed.RawQuery)
	if errQuery != nil {
		return errors.New("redirect_url has an invalid query")
	}
	for key, field := range fields {
		values := query[key]
		if len(values) == 0 {
			continue
		}
		value := strings.TrimSpace(values[0])
		if len(values) > 1 || (*field != "" && value != "" && *field != value) {
			return errors.New("conflicting callback parameters")
		}
		if *field == "" {
			*field = value
		}
	}
	return nil
}

// PostSIWCCallback completes a binding: it validates the callback, exchanges the code, writes the
// credential file and publishes the result before it answers.
func (h *Handler) PostSIWCCallback(c *gin.Context) {
	if h.authManager == nil {
		siwcError(c, http.StatusServiceUnavailable, "unavailable", "core auth manager unavailable")
		return
	}
	var callback siwcCallback
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, siwcCallbackBodySize)
	if errBind := c.ShouldBindJSON(&callback); errBind != nil {
		siwcError(c, http.StatusBadRequest, "invalid_request", "invalid request body")
		return
	}
	if errResolve := callback.resolve(); errResolve != nil {
		siwcError(c, http.StatusBadRequest, "invalid_request", errResolve.Error())
		return
	}
	session, errSession := h.siwc.get(callback.State)
	if errSession == nil && callback.Error == "" {
		if callback.ClientID == "" {
			callback.ClientID = session.clientID
		}
		if callback.Code == "" || callback.ClientID == "" {
			siwcError(c, http.StatusBadRequest, "invalid_request", "the callback requires code and client_id")
			return
		}
		if session.clientID != "" && callback.ClientID != session.clientID {
			siwcError(c, http.StatusBadRequest, "invalid_request", "client_id does not match the existing registration")
			return
		}
	}
	if errSession == nil {
		errSession = h.siwc.claim(session)
	}
	if errSession != nil {
		if errors.Is(errSession, errSIWCUsedState) {
			siwcError(c, http.StatusConflict, "state_used", errSession.Error())
		} else {
			siwcError(c, http.StatusNotFound, "unknown_state", errSession.Error())
		}
		return
	}
	defer h.siwc.finish(session)
	if callback.Error != "" {
		siwcError(c, http.StatusBadRequest, "authorization_denied", "the SIWC authorization was denied or failed")
		return
	}

	// A client that disconnects must not lose a grant that was already issued.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(PopulateAuthContext(c.Request.Context(), c)), siwcExchangeTimeout)
	defer cancel()
	tokenData, errExchange := session.service.ExchangeSIWCCodeForTokens(ctx, callback.Code, callback.ClientID, codex.SIWCRedirectURI, session.deviceID, session.pkce)
	if errExchange != nil {
		log.Warnf("SIWC code exchange for %s failed: %v", session.name, errExchange)
		siwcError(c, http.StatusBadGateway, "exchange_failed", "the SIWC authorization code could not be exchanged; start a new binding")
		return
	}
	if !codex.SIWCGrantMatchesAccount(tokenData, session.accountID) {
		siwcError(c, http.StatusConflict, "account_mismatch", "the browser was signed in to another ChatGPT account")
		return
	}
	updated, errCommit := h.authManager.BindCodexSIWC(ctx, session.targetID, session.epoch, session.accountID, tokenData, func() error { return h.siwc.checkCurrent(session) })
	if errCommit != nil {
		log.Errorf("save SIWC binding of %s: %v", session.name, errCommit)
		if errors.Is(errCommit, codex.ErrSIWCTarget) {
			siwcError(c, http.StatusConflict, "target_changed", "the credential changed while it was being bound; start a new binding")
			return
		}
		siwcError(c, http.StatusInternalServerError, "persist_failed", "the SIWC binding could not be saved; start a new binding")
		return
	}
	if h.postAuthPersistHook != nil {
		if errHook := h.postAuthPersistHook(ctx, updated); errHook != nil {
			log.Warnf("SIWC binding of %s was saved, but the post-auth hook failed: %v", session.name, errHook)
		}
	}
	response := gin.H{"status": "ok", "name": session.name, "siwc_status": coreauth.CodexSIWCStateOf(updated, time.Now())}
	if expiry, ok := coreauth.CodexSIWCExpiry(updated); ok {
		response["expires_at"] = expiry.UTC().Format(time.RFC3339)
	}
	c.JSON(http.StatusOK, response)
}

// handleSIWCFieldPatch serves the use_siwc switch of PATCH /auth-files/fields. It reports whether
// the request was handled, which includes rejecting any edit of the partition itself.
func (h *Handler) handleSIWCFieldPatch(c *gin.Context, name string, fields map[string]json.RawMessage) bool {
	var raw json.RawMessage
	found := false
	for key, value := range fields {
		switch root := rootAuthFileField(strings.TrimSpace(key)); {
		case strings.EqualFold(root, codex.SIWCKey):
			c.JSON(http.StatusBadRequest, gin.H{"error": "siwc cannot be edited; bind the credential instead"})
			return true
		case strings.EqualFold(root, codex.UseSIWCKey):
			raw, found = value, true
		}
	}
	if !found {
		return false
	}
	var enabled *bool
	if errDecode := json.Unmarshal(raw, &enabled); errDecode != nil || enabled == nil || len(fields) != 1 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "use_siwc must be a boolean and the only field of the request"})
		return true
	}
	target := h.findAuthByName(name)
	if target == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "auth file not found"})
		return true
	}
	_, errSwitch := h.authManager.SetCodexSIWCEnabled(c.Request.Context(), target.ID, *enabled)
	switch {
	case errSwitch == nil:
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	case errors.Is(errSwitch, coreauth.ErrCodexSIWCNotBound):
		c.JSON(http.StatusBadRequest, gin.H{"error": coreauth.ErrCodexSIWCNotBound.Error()})
	case errors.Is(errSwitch, codex.ErrSIWCTarget):
		c.JSON(http.StatusBadRequest, gin.H{"error": "use_siwc requires a file-backed Codex OAuth credential"})
	default:
		log.Errorf("switch SIWC of %s: %v", name, errSwitch)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save use_siwc"})
	}
	return true
}

// checkSIWCAccountPatch keeps the account of a bound credential fixed: its partition belongs to
// that account.
func checkSIWCAccountPatch(auth *coreauth.Auth, fields map[string]json.RawMessage) error {
	if !coreauth.CodexSIWCBound(auth) {
		return nil
	}
	for key, raw := range fields {
		if rootAuthFileField(strings.TrimSpace(key)) != "account_id" {
			continue
		}
		var value string
		if json.Unmarshal(raw, &value) != nil || strings.TrimSpace(value) != codex.CredentialAccountID(auth.Metadata) {
			return errors.New("account_id of a credential with a SIWC binding cannot be changed")
		}
	}
	return nil
}
