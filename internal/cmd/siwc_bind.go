package cmd

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/browser"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	log "github.com/sirupsen/logrus"
)

const (
	siwcBindTimeout       = 5 * time.Minute
	siwcManualPromptDelay = 15 * time.Second
)

// siwcBindTarget is the credential a CLI binding was started for.
type siwcBindTarget struct {
	path      string
	accountID string
	deviceID  string
	clientID  string
	proxyURL  string
}

// DoSIWCBind runs the Sign in with ChatGPT (SIWC) flow for an existing Codex credential file and
// stores the grant in it. A running server picks the change up through its file watcher. It
// reports whether the binding was saved.
func DoSIWCBind(cfg *config.Config, target string, options *LoginOptions) bool {
	if options == nil {
		options = &LoginOptions{}
	}
	if errBind := runSIWCBind(context.Background(), cfg, target, options); errBind != nil {
		var authErr *codex.AuthenticationError
		if errors.As(errBind, &authErr) {
			log.Error(codex.GetUserFriendlyMessage(authErr))
		}
		fmt.Printf("Sign in with ChatGPT binding failed: %v\n", errBind)
		return false
	}
	fmt.Println("Sign in with ChatGPT binding saved.")
	return true
}

// resolveSIWCBindTarget accepts an absolute path or a bare file name inside the auth directory.
func resolveSIWCBindTarget(cfg *config.Config, raw string) (*siwcBindTarget, error) {
	if cfg == nil || strings.TrimSpace(cfg.AuthDir) == "" {
		return nil, fmt.Errorf("auth-dir is not configured")
	}
	if cfg.Home.Enabled {
		return nil, fmt.Errorf("SIWC binding needs local credential files and is not available in Home mode")
	}
	raw = strings.TrimSpace(raw)
	authDir, errDir := util.ResolveAuthDir(cfg.AuthDir)
	if errDir != nil {
		return nil, fmt.Errorf("resolve auth-dir: %w", errDir)
	}
	path := raw
	if !filepath.IsAbs(raw) {
		if raw == "" || raw == "." || raw == ".." || strings.ContainsAny(raw, `/\`) {
			return nil, fmt.Errorf("expected an absolute path or a bare file name")
		}
		path = filepath.Join(authDir, raw)
	}
	resolved, errPath := codex.ResolveSIWCPath(authDir, path)
	if errPath != nil {
		return nil, errPath
	}
	metadata, errRead := codex.ReadCredentialMap(resolved)
	if errRead != nil {
		return nil, fmt.Errorf("read credential file: %w", errRead)
	}
	if errTarget := codex.ValidateSIWCTarget(metadata); errTarget != nil {
		return nil, errTarget
	}
	result := &siwcBindTarget{path: resolved, accountID: codex.CredentialAccountID(metadata)}
	section, _ := metadata[codex.SIWCKey].(map[string]any)
	if deviceID, _ := section["device_id"].(string); codex.IsValidUUID(deviceID) {
		result.deviceID = strings.ToLower(strings.TrimSpace(deviceID))
	} else {
		result.deviceID = uuid.NewString()
	}
	clientID, _ := section["client_id"].(string)
	result.clientID = strings.TrimSpace(clientID)

	// The server identifies a credential by its path relative to auth-dir; the same key selects
	// the same bind6 address or provider proxy as its requests.
	proxyURL, _ := metadata["proxy_url"].(string)
	authID := filepath.Base(resolved)
	if realDir, errReal := filepath.EvalSymlinks(authDir); errReal == nil {
		if relative, errRel := filepath.Rel(realDir, resolved); errRel == nil {
			authID = relative
		}
	}
	result.proxyURL = cfg.ResolveProxyURLFor(proxyURL, "codex", authID)
	return result, nil
}

func runSIWCBind(ctx context.Context, cfg *config.Config, rawTarget string, options *LoginOptions) error {
	target, errTarget := resolveSIWCBindTarget(cfg, rawTarget)
	if errTarget != nil {
		return errTarget
	}
	port := codex.SIWCCallbackPort
	if options.CallbackPort > 0 {
		port = options.CallbackPort
	}
	redirectURI := fmt.Sprintf("http://%s:%d%s", codex.SIWCCallbackHost, port, codex.SIWCCallbackPath)
	pkce, errPKCE := codex.GeneratePKCECodes()
	state, errState := codex.GenerateRandomBase64URL()
	nonce, errNonce := codex.GenerateRandomBase64URL()
	if errRandom := errors.Join(errPKCE, errState, errNonce); errRandom != nil {
		return errRandom
	}
	service := codex.NewCodexAuthWithProxyURL(cfg, target.proxyURL)
	var authURL string
	var errURL error
	if target.clientID != "" {
		authURL, errURL = service.GenerateSIWCReauthURL(target.clientID, state, nonce, target.deviceID, redirectURI, pkce)
	} else {
		authURL, errURL = service.GenerateSIWCAuthURL(state, nonce, target.deviceID, redirectURI, pkce)
	}
	if errURL != nil {
		return errURL
	}

	server := codex.NewOAuthServer(port)
	if errStart := server.Start(); errStart != nil {
		if strings.Contains(errStart.Error(), "already in use") {
			return codex.NewAuthenticationError(codex.ErrPortInUse, errStart)
		}
		return fmt.Errorf("start callback server: %w", errStart)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if errStop := server.Stop(stopCtx); errStop != nil {
			log.Warnf("stop callback server: %v", errStop)
		}
	}()

	opened := false
	if !options.NoBrowser && browser.IsAvailable() {
		if errOpen := browser.OpenURL(authURL); errOpen != nil {
			log.Warnf("Failed to open the browser: %v", errOpen)
		} else {
			opened = true
		}
	}
	if !opened {
		util.PrintSSHTunnelInstructions(port)
	}
	fmt.Printf("Sign in with the ChatGPT account of this credential and approve the request:\n%s\n", authURL)

	prompt := options.Prompt
	if prompt == nil {
		prompt = defaultProjectPrompt()
	}
	result, errWait := waitSIWCCallback(server, prompt)
	if errWait != nil {
		return errWait
	}
	if result.Error != "" {
		return fmt.Errorf("authorization failed: %s", result.Error)
	}
	if result.State != state {
		return fmt.Errorf("state mismatch")
	}
	clientID := strings.TrimSpace(result.ClientID)
	if clientID == "" {
		clientID = target.clientID
	} else if target.clientID != "" && clientID != target.clientID {
		return fmt.Errorf("the callback client ID does not match the existing registration")
	}
	exchangeCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	tokenData, errExchange := service.ExchangeSIWCCodeForTokens(exchangeCtx, result.Code, clientID, redirectURI, target.deviceID, pkce)
	if errExchange != nil {
		return errExchange
	}
	return saveSIWCBinding(target, tokenData)
}

func saveSIWCBinding(target *siwcBindTarget, tokenData *codex.CodexSIWCTokenData) error {
	if !codex.SIWCGrantMatchesAccount(tokenData, target.accountID) {
		return fmt.Errorf("the browser was signed in to another ChatGPT account")
	}
	enable := true
	return codex.CommitSIWC(target.path, codex.SIWCCommit{
		AccountID: target.accountID,
		Section:   func(map[string]any) map[string]any { return tokenData.ToMap() },
		Enable:    &enable,
	})
}

// waitSIWCCallback waits for the local callback. After a short delay it also accepts a pasted
// callback URL, for browsers that cannot reach this machine.
func waitSIWCCallback(server *codex.OAuthServer, prompt func(string) (string, error)) (*codex.OAuthResult, error) {
	type outcome struct {
		result *codex.OAuthResult
		err    error
	}
	callback := make(chan outcome, 1)
	go func() {
		result, errWait := server.WaitForCallback(siwcBindTimeout)
		callback <- outcome{result, errWait}
	}()
	timer := time.NewTimer(siwcManualPromptDelay)
	defer timer.Stop()
	var input <-chan string
	var inputErr <-chan error
	for {
		select {
		case done := <-callback:
			return done.result, done.err
		case <-timer.C:
			input, inputErr = misc.AsyncPrompt(prompt, "Paste the callback URL (or press Enter to keep waiting): ")
		case text := <-input:
			input, inputErr = nil, nil
			parsed, errParse := misc.ParseOAuthCallback(text)
			if errParse != nil {
				return nil, errParse
			}
			if parsed == nil {
				continue
			}
			return &codex.OAuthResult{Code: parsed.Code, State: parsed.State, ClientID: parsed.ClientID, Error: parsed.Error}, nil
		case <-inputErr:
			// No usable terminal: keep waiting for the local callback.
			input, inputErr = nil, nil
		}
	}
}
