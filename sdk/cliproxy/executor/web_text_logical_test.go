package executor

import (
	"context"
	"errors"
	"testing"
)

func TestWebTextLogicalRequestReuseAndSettleOnce(t *testing.T) {
	var starts, settles int
	var last WebTextLogicalSummary
	SetWebTextLiveHooks(&WebTextLiveHooks{
		Start:  func() { starts++ },
		Settle: func(_ context.Context, s WebTextLogicalSummary) { settles++; last = s },
	})
	t.Cleanup(func() { SetWebTextLiveHooks(nil) })

	ctx, created := EnsureWebTextLogicalRequest(context.Background(), "web-a", 2)
	if !created || !HasWebTextSendBudget(ctx) || !WebTextLogicalActive(ctx) {
		t.Fatal("state not created")
	}
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	again, createdAgain := EnsureWebTextLogicalRequest(child, "web-a", 2)
	if createdAgain || again != child {
		t.Fatal("an existing state must be reused")
	}
	TakeWebTextSend(ctx)
	if WebTextSendsUsed(again) != 1 {
		t.Fatal("the budget must be shared")
	}

	NoteWebTextAttempt(again, "acct-a", "502")
	MarkWebTextActionFallback(again)
	NoteWebTextAttempt(again, "acct-b", "401 token_revoked")
	NoteWebTextAttempt(again, "acct-c", "ok")
	NoteWebTextConversationSend(again)
	NoteWebTextStopReason(again, "codex_retry_window")

	SettleWebTextLogicalRequest(again, nil)
	SettleWebTextLogicalRequest(ctx, errors.New("late"))
	if starts != 1 || settles != 1 {
		t.Fatalf("starts/settles = %d/%d, want 1/1", starts, settles)
	}
	want := []string{"first", "retry+reminder", "reminder"}
	if len(last.Attempts) != len(want) {
		t.Fatalf("attempts = %+v", last.Attempts)
	}
	for i, stage := range want {
		if last.Attempts[i].Stage != stage {
			t.Fatalf("attempt %d stage = %q, want %q", i, last.Attempts[i].Stage, stage)
		}
	}
	if last.Failed || last.Canceled || last.Sends != 1 || !last.Fallback || last.StopReason != "codex_retry_window" || last.Model != "web-a" {
		t.Fatalf("summary = %+v", last)
	}
}

func TestWebTextLogicalRequestCancelIsNotAFailure(t *testing.T) {
	var got WebTextLogicalSummary
	SetWebTextLiveHooks(&WebTextLiveHooks{Settle: func(_ context.Context, s WebTextLogicalSummary) { got = s }})
	t.Cleanup(func() { SetWebTextLiveHooks(nil) })
	ctx, _ := EnsureWebTextLogicalRequest(context.Background(), "web-a", 2)
	SettleWebTextLogicalRequest(ctx, context.Canceled)
	if got.Failed || !got.Canceled {
		t.Fatalf("summary = %+v, want canceled", got)
	}
}
