package executor

import (
	"context"
	"sync"
	"testing"
)

func TestWebTextSendBudget(t *testing.T) {
	if !TakeWebTextSend(context.Background()) || WebTextSendsUsed(context.Background()) != 0 {
		t.Fatal("a context without a budget must always allow sends")
	}
	ctx := WithWebTextSendBudget(context.Background(), 2)
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	if !TakeWebTextSend(ctx) || !TakeWebTextSend(child) {
		t.Fatal("the first two sends must be allowed, also through a derived context")
	}
	if TakeWebTextSend(child) {
		t.Fatal("a third send must be refused")
	}
	if got := WebTextSendsUsed(ctx); got != 2 {
		t.Fatalf("used = %d, want 2", got)
	}
}

func TestWebTextSendBudgetConcurrent(t *testing.T) {
	ctx := WithWebTextSendBudget(context.Background(), 5)
	var wg sync.WaitGroup
	var mu sync.Mutex
	allowed := 0
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if TakeWebTextSend(ctx) {
				mu.Lock()
				allowed++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if allowed != 5 {
		t.Fatalf("allowed = %d, want 5", allowed)
	}
}

func TestWebTextActionFallbackMark(t *testing.T) {
	MarkWebTextActionFallback(context.Background())
	if WebTextActionFallback(context.Background()) {
		t.Fatal("a context without a budget is never marked")
	}
	ctx := WithWebTextSendBudget(context.Background(), 2)
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	if WebTextActionFallback(ctx) {
		t.Fatal("a new budget must not be marked")
	}
	MarkWebTextActionFallback(child)
	if !WebTextActionFallback(ctx) || !WebTextActionFallback(child) {
		t.Fatal("the mark must be shared by every context of the logical request")
	}
}

func TestPinWebTextToolProtocol(t *testing.T) {
	if got := PinWebTextToolProtocol(context.Background(), "tool_call"); got != "tool_call" {
		t.Fatalf("without budget: %q", got)
	}
	ctx := WithWebTextSendBudget(context.Background(), 2)
	if got := PinWebTextToolProtocol(ctx, "action"); got != "action" {
		t.Fatalf("first: %q", got)
	}
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	if got := PinWebTextToolProtocol(child, "tool_call"); got != "action" {
		t.Fatalf("later attempt: %q", got)
	}
}
