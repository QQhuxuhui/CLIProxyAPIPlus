package executor

import (
	"context"
	"sync/atomic"
)

type webTextSendBudgetKey struct{}

type webTextSendBudget struct {
	max  int64
	used atomic.Int64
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

func webTextSendBudgetFrom(ctx context.Context) *webTextSendBudget {
	if ctx == nil {
		return nil
	}
	budget, _ := ctx.Value(webTextSendBudgetKey{}).(*webTextSendBudget)
	return budget
}
