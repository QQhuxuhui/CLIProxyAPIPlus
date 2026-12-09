package auth

import (
	"context"
	"errors"
	"strings"
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/webtextclient"
)

type selfClassifiedTestError struct{}

func (selfClassifiedTestError) Error() string {
	return `{"error":{"code":"web_text_config_changed","message":"web text configuration changed"}}`
}
func (selfClassifiedTestError) WebTextClientCode() string { return webtextclient.CodeModelUnavailable }

// A self-classified web text error is mapped even while the auth alias table
// does not (yet) hold the model; an unclassified error of a normal model is not.
func TestWebTextPublicErrorSelfClassifiedOutsideAliasTable(t *testing.T) {
	SetCodexWebTextModels(nil)
	t.Cleanup(func() { SetCodexWebTextModels(nil) })
	m := NewManager(nil, nil, nil)
	cfg := &internalconfig.Config{}
	cfg.WebText.ErrorStatus = 535
	m.SetConfig(cfg)

	got := m.webTextPublicError(context.Background(), []string{"codex"}, "web-c", selfClassifiedTestError{})
	var public *webtextclient.Error
	if !errors.As(got, &public) || public.Code != webtextclient.CodeModelUnavailable || public.StatusCode() != 535 {
		t.Fatalf("mapped = %v", got)
	}
	if strings.Contains(strings.ToLower(public.Error()), "web") {
		t.Fatalf("public error leaks the source: %s", public.Error())
	}
	plain := errors.New("upstream failed")
	if m.webTextPublicError(context.Background(), []string{"codex"}, "web-c", plain) != plain {
		t.Fatal("an unclassified error of a normal model must not be mapped")
	}
}
