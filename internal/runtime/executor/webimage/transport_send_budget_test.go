package webimage

import (
	"context"
	"errors"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/webtextclient"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

func conversationPosts(c *textServerCapture) (prepare, conversation int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range c.paths {
		switch p {
		case "POST /backend-api/f/conversation/prepare":
			prepare++
		case "POST /backend-api/f/conversation":
			conversation++
		}
	}
	return prepare, conversation
}

// A counted request draws the send budget right before the conversation POST;
// an exhausted budget sends nothing after prepare. Uncounted requests ignore
// the budget.
func TestOpenConversationSendBudget(t *testing.T) {
	server, capture := newTextTestServer(t, textServerOptions{})
	executor := newTextTestExecutor(t, server.URL)
	ctx := cliproxyexecutor.WithWebTextSendBudget(context.Background(), 1)

	counted := testConversationRequest()
	counted.CountSend = true
	response, errOpen := executor.OpenConversation(ctx, testTextCredentials(), counted)
	if errOpen != nil {
		t.Fatalf("first send: %v", errOpen)
	}
	_ = response.Body.Close()
	if cliproxyexecutor.WebTextSendsUsed(ctx) != 1 {
		t.Fatalf("used = %d", cliproxyexecutor.WebTextSendsUsed(ctx))
	}

	_, errOpen = executor.OpenConversation(ctx, testTextCredentials(), counted)
	if !errors.Is(errOpen, ErrSendBudgetExhausted) {
		t.Fatalf("second send: %v", errOpen)
	}
	var classifier webtextclient.Classifier
	if !errors.As(errOpen, &classifier) || classifier.WebTextClientCode() != webtextclient.CodeModelUnavailable {
		t.Fatalf("budget error is not classified: %v", errOpen)
	}
	if RequestSent(errOpen) {
		t.Fatalf("budget error must not report a sent request")
	}
	prepare, conversation := conversationPosts(capture)
	if prepare != 2 || conversation != 1 {
		t.Fatalf("prepare %d conversation %d", prepare, conversation)
	}

	uncounted := testConversationRequest()
	response, errOpen = executor.OpenConversation(ctx, testTextCredentials(), uncounted)
	if errOpen != nil {
		t.Fatalf("uncounted send: %v", errOpen)
	}
	_ = response.Body.Close()
	if _, conversation = conversationPosts(capture); conversation != 2 || cliproxyexecutor.WebTextSendsUsed(ctx) != 1 {
		t.Fatalf("conversation %d used %d", conversation, cliproxyexecutor.WebTextSendsUsed(ctx))
	}
}
