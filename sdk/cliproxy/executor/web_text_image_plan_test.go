package executor

import (
	"context"
	"testing"
)

func TestPinWebTextImagePlan(t *testing.T) {
	zip := WebTextImagePlan{Zip: true, MaxImages: 3, ZipMaxImages: 300, ZipMaxBytes: 1 << 20}
	inline := WebTextImagePlan{MaxImages: 1}

	// Without a budget nothing is recorded.
	if got := PinWebTextImagePlan(context.Background(), zip); got != zip {
		t.Fatalf("plan = %+v", got)
	}
	if _, ok := WebTextImagePlanPinned(context.Background()); ok {
		t.Fatal("no plan without a budget")
	}

	ctx := WithWebTextSendBudget(context.Background(), 2)
	if _, ok := WebTextImagePlanPinned(ctx); ok {
		t.Fatal("no plan before the first pin")
	}
	if got := PinWebTextImagePlan(ctx, zip); got != zip {
		t.Fatalf("first pin = %+v", got)
	}
	// A later pin (another attempt, after a config reload) keeps the first.
	if got := PinWebTextImagePlan(ctx, inline); got != zip {
		t.Fatalf("second pin = %+v", got)
	}
	derived := context.WithValue(ctx, struct{}{}, 1)
	if got, ok := WebTextImagePlanPinned(derived); !ok || got != zip {
		t.Fatalf("pinned = %+v %t", got, ok)
	}
}

func TestWebTextImagePlanner(t *testing.T) {
	t.Cleanup(func() { SetWebTextImagePlanner(nil) })
	SetWebTextImagePlanner(nil)
	if _, ok := PlanWebTextImages("a", "openai", nil); ok {
		t.Fatal("no planner registered")
	}
	SetWebTextImagePlanner(func(alias, source string, original []byte) WebTextImagePlan {
		return WebTextImagePlan{Zip: alias == "a" && source == "openai" && string(original) == "x"}
	})
	if plan, ok := PlanWebTextImages("a", "openai", []byte("x")); !ok || !plan.Zip {
		t.Fatalf("plan = %+v %t", plan, ok)
	}
}
