package webtext

import (
	"net/http"
	"strings"
	"sync"
)

// slots counts in-flight web text requests per auth ID. It is package level so
// executors re-created on config hot reload share it; a slot taken by an old
// executor is released when its request ends.
var slots = struct {
	mu     sync.Mutex
	counts map[string]int
}{counts: map[string]int{}}

// acquireSlot takes one concurrency slot for authID. It returns a release
// function (safe to call more than once) or nil when the account is busy.
func acquireSlot(authID string, limit int) func() {
	authID = strings.TrimSpace(authID)
	if limit < 1 {
		limit = 1
	}
	slots.mu.Lock()
	if slots.counts[authID] >= limit {
		slots.mu.Unlock()
		return nil
	}
	slots.counts[authID]++
	slots.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			slots.mu.Lock()
			if slots.counts[authID] <= 1 {
				delete(slots.counts, authID)
			} else {
				slots.counts[authID]--
			}
			slots.mu.Unlock()
		})
	}
}

// AccountBusyError reports that the selected account already runs the
// configured maximum of concurrent web text requests. The conductor rotates
// to another account without penalising this one.
type AccountBusyError struct {
	AuthID string
}

func (e *AccountBusyError) Error() string {
	return `{"error":{"message":"web text account is at its concurrency limit","type":"rate_limit_error","code":"account_busy"}}`
}

// StatusCode returns 429.
func (e *AccountBusyError) StatusCode() int { return http.StatusTooManyRequests }

// AccountBusy marks the error as a per-account capacity signal.
func (e *AccountBusyError) AccountBusy() bool { return true }
