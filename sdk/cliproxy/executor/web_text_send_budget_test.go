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

// TestWebTextSendTicket covers the refund API (spec §4.1 A2).
func TestWebTextSendTicket(t *testing.T) {
	if ticket, ok := TakeWebTextSendTicket(context.Background()); ticket != nil || !ok {
		t.Fatalf("no budget = (%v, %v), want (nil, true)", ticket, ok)
	}
	var nilTicket *SendTicket
	if nilTicket.Refund() {
		t.Fatal("a nil ticket refunded")
	}
	ctx := WithWebTextSendBudget(context.Background(), 2)
	first, ok := TakeWebTextSendTicket(ctx)
	if first == nil || !ok {
		t.Fatal("first send refused")
	}
	if _, ok = TakeWebTextSendTicket(ctx); !ok {
		t.Fatal("second send refused")
	}
	if ticket, ok := TakeWebTextSendTicket(ctx); ticket != nil || ok {
		t.Fatalf("exhausted = (%v, %v), want (nil, false)", ticket, ok)
	}
	if !first.Refund() || first.Refund() {
		t.Fatal("Refund must take effect exactly once")
	}
	if got := WebTextSendsUsed(ctx); got != 1 {
		t.Fatalf("used = %d, want 1 after one refund", got)
	}
	if !TakeWebTextSend(ctx) || TakeWebTextSend(ctx) {
		t.Fatal("the refunded send must be available exactly once")
	}

	// The budget never drops below zero.
	empty := WithWebTextSendBudget(context.Background(), 1)
	ticket, _ := TakeWebTextSendTicket(empty)
	budget := webTextSendBudgetFrom(empty)
	budget.used.Store(0)
	if ticket.Refund() || WebTextSendsUsed(empty) != 0 {
		t.Fatalf("refund below zero: used = %d", WebTextSendsUsed(empty))
	}
}
