package auth

import (
	"testing"
	"time"
)

func TestCodexQuotaObservationsCoverOnlyCodexCredentials(t *testing.T) {
	observed := time.Unix(1000, 0)
	m := NewManager(nil, nil, nil)
	m.auths = map[string]*Auth{
		"codex": {ID: "codex", Provider: "codex", FileName: "codex.json", Attributes: map[string]string{"plan_type": "plus"}, Metadata: map[string]any{"account_id": "acct"}, Quota: QuotaState{ObservedAt: observed, Signals: map[string]string{"X": "1"}}},
		"off":   {ID: "off", Provider: "codex", Disabled: true, Metadata: map[string]any{"plan_type": "free"}},
		"dead":  {ID: "dead", Provider: "codex", AuthFailures: codexAuthFailureThreshold},
		// One 401 from a revoked token blocks the account with no recovery time, as the
		// pool snapshot counts it, even below the consecutive-failure threshold.
		"revoked": {ID: "revoked", Provider: "codex", AuthFailures: 1, Status: StatusError, Unavailable: true, LastError: &Error{Code: "unauthorized", HTTPStatus: 401}},
		"cooling": {ID: "cooling", Provider: "codex", Quota: QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: time.Now().Add(time.Hour)}},
		"other":   {ID: "other", Provider: "gemini"},
	}
	got := map[string]CodexQuotaObservation{}
	for _, item := range m.CodexQuotaObservations() {
		got[item.ID] = item
	}
	if len(got) != 5 {
		t.Fatalf("observations = %v", got)
	}
	if item := got["codex"]; item.Name != "codex.json" || item.Plan != "plus" || item.AccountID != "acct" || !item.ObservedAt.Equal(observed) || item.Signals["X"] != "1" {
		t.Fatalf("codex = %+v", item)
	}
	if item := got["off"]; !item.Disabled || item.Plan != "free" || item.Name != "off" {
		t.Fatalf("off = %+v", item)
	}
	if !got["dead"].Invalid || !got["revoked"].Invalid {
		t.Fatalf("dead = %+v, revoked = %+v", got["dead"], got["revoked"])
	}
	if got["codex"].Invalid || got["cooling"].Invalid || got["off"].Invalid {
		t.Fatalf("usable, cooling or disabled marked invalid: %+v", got)
	}
}
