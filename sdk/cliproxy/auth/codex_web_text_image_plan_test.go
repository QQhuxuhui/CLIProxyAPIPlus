package auth

import (
	"context"
	"testing"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

func TestRequirePaidCodexSelection(t *testing.T) {
	paid := authSelectionEligibility{requirePaidCodex: true}
	normal := authSelectionEligibility{}
	cases := []struct {
		provider, plan string
		paid           bool
	}{
		{"codex", "plus", true},
		{"codex", " ProMax ", true},
		{"codex", "self_serve_business_prolite", true},
		{"codex", "free", false},
		{"codex", " FREE ", false},
		{"codex", "", false},
		{"claude", "plus", false},
	}
	for _, tc := range cases {
		auth := &Auth{ID: "a", Provider: tc.provider, Attributes: map[string]string{"plan_type": tc.plan}}
		if got := paid.allows(auth); got != tc.paid {
			t.Fatalf("%s/%q: paid route allows = %t, want %t", tc.provider, tc.plan, got, tc.paid)
		}
		if !normal.allows(auth) {
			t.Fatalf("%s/%q: a normal request must not be filtered", tc.provider, tc.plan)
		}
	}
	if paid.allows(&Auth{ID: "a", Provider: "codex"}) {
		t.Fatal("an account without attributes is not paid")
	}
	if !authSelectionEligibilityForRequest(context.Background(), cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.RequirePaidCodexAuthMetadataKey: true}}).requirePaidCodex {
		t.Fatal("the metadata key must reach the eligibility")
	}
}

func useImagePlanner(t *testing.T, zip func(original []byte) bool) *int {
	t.Helper()
	SetCodexWebTextModels([]string{"web-alias"})
	calls := 0
	cliproxyexecutor.SetWebTextImagePlanner(func(alias, source string, original []byte) cliproxyexecutor.WebTextImagePlan {
		calls++
		return cliproxyexecutor.WebTextImagePlan{Zip: zip(original), MaxImages: 3, ZipMaxImages: 300, ZipMaxBytes: 1 << 20}
	})
	t.Cleanup(func() {
		SetCodexWebTextModels(nil)
		cliproxyexecutor.SetWebTextImagePlanner(nil)
	})
	return &calls
}

func TestApplyWebTextImagePlan(t *testing.T) {
	calls := useImagePlanner(t, func(original []byte) bool { return string(original) == "zip" })
	providers := []string{"codex"}
	key := cliproxyexecutor.RequirePaidCodexAuthMetadataKey
	budget := func() context.Context { return cliproxyexecutor.WithWebTextSendBudget(context.Background(), 2) }

	// A nil metadata map (ExecuteCount) is not written.
	zipReq := cliproxyexecutor.Request{Model: "web-alias", Payload: []byte("zip")}
	out := applyWebTextImagePlan(budget(), providers, "web-alias", zipReq, cliproxyexecutor.Options{})
	if out.Metadata[key] != true {
		t.Fatalf("metadata = %v", out.Metadata)
	}

	// The caller's map is not modified, and reusing the same Options for a
	// normal request does not carry the restriction over.
	shared := map[string]any{"other": 1}
	opts := cliproxyexecutor.Options{Metadata: shared}
	zipped := applyWebTextImagePlan(budget(), providers, "web-alias", zipReq, opts)
	if zipped.Metadata[key] != true || zipped.Metadata["other"] != 1 {
		t.Fatalf("metadata = %v", zipped.Metadata)
	}
	if _, leaked := shared[key]; leaked || len(shared) != 1 {
		t.Fatalf("the caller's map was modified: %v", shared)
	}
	plain := applyWebTextImagePlan(budget(), providers, "web-alias", cliproxyexecutor.Request{Model: "web-alias", Payload: []byte("text")}, zipped)
	if _, present := plain.Metadata[key]; present {
		t.Fatalf("a normal request kept the restriction: %v", plain.Metadata)
	}

	// The client body snapshot wins over the payload.
	snap := applyWebTextImagePlan(budget(), providers, "web-alias", cliproxyexecutor.Request{Model: "web-alias", Payload: []byte("text")}, cliproxyexecutor.Options{ClientRequestBody: []byte("zip")})
	if snap.Metadata[key] != true {
		t.Fatal("the plan must use the client request body")
	}

	// A second entry of the same logical request keeps the first decision.
	ctx := budget()
	before := *calls
	first := applyWebTextImagePlan(ctx, providers, "web-alias", zipReq, cliproxyexecutor.Options{})
	second := applyWebTextImagePlan(ctx, providers, "web-alias", cliproxyexecutor.Request{Model: "web-alias", Payload: []byte("text")}, cliproxyexecutor.Options{})
	if first.Metadata[key] != true || second.Metadata[key] != true || *calls != before+1 {
		t.Fatalf("the pinned plan was not reused (calls %d -> %d)", before, *calls)
	}

	// Other models and providers are left alone.
	untouched := applyWebTextImagePlan(budget(), providers, "gpt-6-luna", zipReq, opts)
	if _, present := untouched.Metadata[key]; present || len(untouched.Metadata) != 1 {
		t.Fatalf("metadata = %v", untouched.Metadata)
	}
	other := applyWebTextImagePlan(budget(), []string{"claude"}, "web-alias", zipReq, opts)
	if _, present := other.Metadata[key]; present {
		t.Fatal("non-codex providers are not planned")
	}
}

func TestApplyWebTextImagePlanWithoutPlanner(t *testing.T) {
	SetCodexWebTextModels([]string{"web-alias"})
	cliproxyexecutor.SetWebTextImagePlanner(nil)
	t.Cleanup(func() { SetCodexWebTextModels(nil) })
	opts := cliproxyexecutor.Options{}
	out := applyWebTextImagePlan(context.Background(), []string{"codex"}, "web-alias", cliproxyexecutor.Request{Model: "web-alias"}, opts)
	if out.Metadata != nil {
		t.Fatalf("metadata = %v", out.Metadata)
	}
}

// ExecuteCount reaches the image plan with a nil metadata map.
func TestExecuteCountWithZipPlanAndNilMetadata(t *testing.T) {
	useImagePlanner(t, func([]byte) bool { return true })
	m := NewManager(nil, &FillFirstSelector{}, nil)
	_, errCount := m.ExecuteCount(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "web-alias", Payload: []byte("zip")}, cliproxyexecutor.Options{})
	if errCount == nil {
		t.Fatal("no account is registered: an error is expected, not a panic")
	}
}
