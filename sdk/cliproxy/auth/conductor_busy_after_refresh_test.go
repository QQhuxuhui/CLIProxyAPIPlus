package auth

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

const busyAfterRefreshProvider = "busy-after-refresh"

type busyAfterRefreshUnauthorizedError struct{}

func (busyAfterRefreshUnauthorizedError) Error() string   { return "unauthorized" }
func (busyAfterRefreshUnauthorizedError) StatusCode() int { return http.StatusUnauthorized }

// busyAfterRefreshExecutor fails the first call on the "-a" auth with 401 and
// the retry after the refresh with AccountBusy; every other auth succeeds.
// bootstrap moves the 401 of streams into the first stream chunk.
type busyAfterRefreshExecutor struct {
	bootstrap bool

	mu        sync.Mutex
	calls     []string
	refreshes int
}

func (e *busyAfterRefreshExecutor) Identifier() string { return busyAfterRefreshProvider }

func (e *busyAfterRefreshExecutor) next(auth *Auth) (attempt int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, auth.ID)
	for _, id := range e.calls {
		if id == auth.ID {
			attempt++
		}
	}
	return attempt
}

func (e *busyAfterRefreshExecutor) errorFor(auth *Auth, attempt int) error {
	if !strings.HasSuffix(auth.ID, "-a") {
		return nil
	}
	if attempt == 1 {
		return busyAfterRefreshUnauthorizedError{}
	}
	return busyCapacityTestError{}
}

func (e *busyAfterRefreshExecutor) Execute(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if err := e.errorFor(auth, e.next(auth)); err != nil {
		return cliproxyexecutor.Response{}, err
	}
	return cliproxyexecutor.Response{Payload: []byte(auth.ID)}, nil
}

func (e *busyAfterRefreshExecutor) CountTokens(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return e.Execute(ctx, auth, req, opts)
}

func (e *busyAfterRefreshExecutor) ExecuteStream(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	attempt := e.next(auth)
	err := e.errorFor(auth, attempt)
	chunks := make(chan cliproxyexecutor.StreamChunk, 1)
	switch {
	case err == nil:
		chunks <- cliproxyexecutor.StreamChunk{Payload: []byte(auth.ID)}
	case e.bootstrap && attempt == 1:
		chunks <- cliproxyexecutor.StreamChunk{Err: err}
	default:
		return nil, err
	}
	close(chunks)
	return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
}

func (e *busyAfterRefreshExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	e.mu.Lock()
	e.refreshes++
	e.mu.Unlock()
	refreshed := auth.Clone()
	refreshed.Metadata["access_token"] = "fresh-" + uuid.NewString()
	return refreshed, nil
}

func (e *busyAfterRefreshExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func (e *busyAfterRefreshExecutor) snapshot() ([]string, int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.calls...), e.refreshes
}

// An AccountBusy error from the retry after a successful 401 refresh must be
// handled like a busy first attempt: no recorded failure, no cooldown, and the
// request rotates to the next auth.
func TestBusyAfterUnauthorizedRefreshRotatesWithoutRecording(t *testing.T) {
	const model = "busy-after-refresh-model"
	for _, tc := range []struct {
		name      string
		mode      string
		bootstrap bool
	}{
		{name: "execute", mode: "execute"},
		{name: "count", mode: "count"},
		{name: "stream", mode: "stream"},
		{name: "stream-bootstrap", mode: "stream", bootstrap: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			m.SetRetryConfig(0, 0, 8)
			executor := &busyAfterRefreshExecutor{bootstrap: tc.bootstrap}
			m.RegisterExecutor(executor)
			base := uuid.NewString()
			reg := registry.GetGlobalRegistry()
			ids := map[string]string{}
			for _, suffix := range []string{"a", "b"} {
				id := base + "-" + suffix
				ids[suffix] = id
				auth := &Auth{ID: id, Provider: busyAfterRefreshProvider, Status: StatusActive, Metadata: map[string]any{"access_token": "stale", "refresh_token": "rt"}}
				reg.RegisterClient(id, busyAfterRefreshProvider, []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { reg.UnregisterClient(id) })
				if _, errRegister := m.Register(context.Background(), auth); errRegister != nil {
					t.Fatalf("register %s: %v", suffix, errRegister)
				}
			}

			req := cliproxyexecutor.Request{Model: model}
			var served string
			switch tc.mode {
			case "execute":
				resp, err := m.Execute(context.Background(), []string{busyAfterRefreshProvider}, req, cliproxyexecutor.Options{})
				if err != nil {
					t.Fatalf("Execute: %v", err)
				}
				served = string(resp.Payload)
			case "count":
				resp, err := m.ExecuteCount(context.Background(), []string{busyAfterRefreshProvider}, req, cliproxyexecutor.Options{})
				if err != nil {
					t.Fatalf("ExecuteCount: %v", err)
				}
				served = string(resp.Payload)
			default:
				result, err := m.ExecuteStream(context.Background(), []string{busyAfterRefreshProvider}, req, cliproxyexecutor.Options{Stream: true})
				if err != nil {
					t.Fatalf("ExecuteStream: %v", err)
				}
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatalf("stream chunk error: %v", chunk.Err)
					}
					served += string(chunk.Payload)
				}
			}

			calls, refreshes := executor.snapshot()
			if served != ids["b"] {
				t.Fatalf("served by %q, want the next auth %q (calls %v)", served, ids["b"], calls)
			}
			if refreshes != 1 || len(calls) != 3 || calls[0] != ids["a"] || calls[1] != ids["a"] || calls[2] != ids["b"] {
				t.Fatalf("calls = %v refreshes = %d, want [a, a(after refresh), b] and one refresh", calls, refreshes)
			}
			busy, ok := m.GetByID(ids["a"])
			if !ok {
				t.Fatal("auth a missing")
			}
			if blocked, _, _ := isAuthBlockedForModel(busy, model, time.Now()); blocked {
				t.Fatal("busy auth was cooled down after the refresh retry")
			}
			if busy.Status == StatusError || busy.LastError != nil || busy.AuthFailures != 0 || busy.Quota.Exceeded {
				t.Fatalf("busy auth recorded a failure: status=%v lastError=%v authFailures=%d quota=%+v", busy.Status, busy.LastError, busy.AuthFailures, busy.Quota)
			}
			if state := busy.ModelStates[model]; state != nil && (state.Unavailable || state.LastError != nil || state.Quota.Exceeded) {
				t.Fatalf("busy auth model state recorded a failure: %+v", state)
			}
		})
	}
}
