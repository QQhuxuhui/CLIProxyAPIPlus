package executor

import (
	"context"
	"sync/atomic"
)

type webTextSendBudgetKey struct{}

type webTextSendBudget struct {
	max  int64
	used atomic.Int64
	// fallback is set once an ACTION request entered the fallback (the
	// reminder retry is about to be sent), so an attempt on another account
	// continues with the reminder and accepts only a valid call.
	fallback atomic.Bool
	// toolProtocol is the alias tool-protocol setting of the first attempt;
	// later account attempts reuse it, so a config reload between attempts
	// cannot switch a logical request between protocols.
	toolProtocol atomic.Pointer[string]
}

// WithWebTextSendBudget attaches a per-logical-request budget of upstream
// conversation sends. Every context derived from the result shares it, so
// account retries of one client request draw from the same budget.
func WithWebTextSendBudget(ctx context.Context, max int) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if max < 0 {
		max = 0
	}
	return context.WithValue(ctx, webTextSendBudgetKey{}, &webTextSendBudget{max: int64(max)})
}

// TakeWebTextSend consumes one send and reports whether it was allowed. A
// context without a budget always allows the send.
func TakeWebTextSend(ctx context.Context) bool {
	budget := webTextSendBudgetFrom(ctx)
	if budget == nil {
		return true
	}
	for {
		used := budget.used.Load()
		if used >= budget.max {
			return false
		}
		if budget.used.CompareAndSwap(used, used+1) {
			return true
		}
	}
}

// WebTextSendsUsed reports the consumed sends (0 when no budget is attached).
func WebTextSendsUsed(ctx context.Context) int {
	budget := webTextSendBudgetFrom(ctx)
	if budget == nil {
		return 0
	}
	return int(budget.used.Load())
}

// MarkWebTextActionFallback records that the logical request entered the
// ACTION fallback. It is a no-op without a budget.
func MarkWebTextActionFallback(ctx context.Context) {
	if budget := webTextSendBudgetFrom(ctx); budget != nil {
		budget.fallback.Store(true)
	}
}

// WebTextActionFallback reports whether the logical request already entered
// the ACTION fallback (false without a budget).
func WebTextActionFallback(ctx context.Context) bool {
	budget := webTextSendBudgetFrom(ctx)
	return budget != nil && budget.fallback.Load()
}

// PinWebTextToolProtocol returns the tool-protocol setting of the logical
// request: the first call records protocol, every later call returns the
// recorded value. Without a budget it returns protocol unchanged.
func PinWebTextToolProtocol(ctx context.Context, protocol string) string {
	budget := webTextSendBudgetFrom(ctx)
	if budget == nil {
		return protocol
	}
	if budget.toolProtocol.CompareAndSwap(nil, &protocol) {
		return protocol
	}
	return *budget.toolProtocol.Load()
}

func webTextSendBudgetFrom(ctx context.Context) *webTextSendBudget {
	if ctx == nil {
		return nil
	}
	budget, _ := ctx.Value(webTextSendBudgetKey{}).(*webTextSendBudget)
	return budget
}
