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
	// imagePlan is the image handling decision of the first attempt; later
	// attempts and re-entries of the same logical request keep it.
	imagePlan atomic.Pointer[WebTextImagePlan]
	// codexShape is the alias codex-shape setting of the first attempt (the
	// boxed value may be nil: the setting is off); later attempts reuse it.
	codexShape atomic.Pointer[webTextPinned]
}

// webTextPinned boxes a pinned value so that a nil value can be recorded.
type webTextPinned struct{ value any }

// WebTextImagePlan is the image handling decision of one web-text logical
// request, taken before the first account selection.
type WebTextImagePlan struct {
	// Zip sends the request images as one zip attachment; such a request is
	// served by paid Codex accounts only.
	Zip bool
	// MaxImages is the limit for inline images at decision time.
	MaxImages int
	// ZipMaxImages is the limit for images sent as a zip attachment.
	ZipMaxImages int
	// ZipMaxBytes bounds the zip file and the sum of its image bytes.
	ZipMaxBytes int
}

// WebTextImagePlanner decides the image plan of a web-text request from the
// alias, the client format and the client request body.
type WebTextImagePlanner func(alias, sourceFormat string, original []byte) WebTextImagePlan

var webTextImagePlanner atomic.Pointer[WebTextImagePlanner]

// SetWebTextImagePlanner registers the web-text image planner (nil clears it).
func SetWebTextImagePlanner(planner WebTextImagePlanner) {
	if planner == nil {
		webTextImagePlanner.Store(nil)
		return
	}
	webTextImagePlanner.Store(&planner)
}

// PlanWebTextImages runs the registered planner. ok is false when none is
// registered.
func PlanWebTextImages(alias, sourceFormat string, original []byte) (plan WebTextImagePlan, ok bool) {
	planner := webTextImagePlanner.Load()
	if planner == nil {
		return WebTextImagePlan{}, false
	}
	return (*planner)(alias, sourceFormat, original), true
}

// PinWebTextImagePlan returns the image plan of the logical request: the
// first call records plan, every later call returns the recorded value.
// Without a budget it returns plan unchanged.
func PinWebTextImagePlan(ctx context.Context, plan WebTextImagePlan) WebTextImagePlan {
	budget := webTextSendBudgetFrom(ctx)
	if budget == nil {
		return plan
	}
	if budget.imagePlan.CompareAndSwap(nil, &plan) {
		return plan
	}
	return *budget.imagePlan.Load()
}

// WebTextImagePlanPinned returns the recorded image plan of the logical
// request; ok is false when none was recorded yet.
func WebTextImagePlanPinned(ctx context.Context) (plan WebTextImagePlan, ok bool) {
	budget := webTextSendBudgetFrom(ctx)
	if budget == nil {
		return WebTextImagePlan{}, false
	}
	recorded := budget.imagePlan.Load()
	if recorded == nil {
		return WebTextImagePlan{}, false
	}
	return *recorded, true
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
	_, ok := TakeWebTextSendTicket(ctx)
	return ok
}

// SendTicket is the one-shot receipt of one send drawn from a logical
// request's budget. Refund gives the send back at most once.
type SendTicket struct {
	budget   *webTextSendBudget
	refunded atomic.Bool
}

// Refund returns the send to the budget. Only the first call has an effect
// and the budget never drops below zero; it reports whether the send was
// returned.
func (t *SendTicket) Refund() bool {
	if t == nil || t.budget == nil || !t.refunded.CompareAndSwap(false, true) {
		return false
	}
	for {
		used := t.budget.used.Load()
		if used <= 0 {
			return false
		}
		if t.budget.used.CompareAndSwap(used, used-1) {
			return true
		}
	}
}

// TakeWebTextSendTicket consumes one send like TakeWebTextSend and returns
// its ticket: (nil, true) without a budget, (ticket, true) when the send was
// drawn and (nil, false) when the budget is exhausted.
func TakeWebTextSendTicket(ctx context.Context) (*SendTicket, bool) {
	budget := webTextSendBudgetFrom(ctx)
	if budget == nil {
		return nil, true
	}
	for {
		used := budget.used.Load()
		if used >= budget.max {
			return nil, false
		}
		if budget.used.CompareAndSwap(used, used+1) {
			return &SendTicket{budget: budget}, true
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

// PinWebTextCodexShape returns the codex-shape setting of the logical
// request: the first call records shape (nil included), every later call
// returns the recorded value. Without a budget it returns shape unchanged.
func PinWebTextCodexShape(ctx context.Context, shape any) any {
	budget := webTextSendBudgetFrom(ctx)
	if budget == nil {
		return shape
	}
	if budget.codexShape.CompareAndSwap(nil, &webTextPinned{value: shape}) {
		return shape
	}
	return budget.codexShape.Load().value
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
