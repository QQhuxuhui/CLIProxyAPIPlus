package webtext

import (
	"net/http"
	"strings"
	"sync"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

// slots counts in-flight web text requests per auth ID. It is package level so
// executors re-created on config hot reload share it; a slot taken by an old
// executor is released when its request ends. accounts counts the same slots
// per upstream account key (two credentials of one account share an entry) and
// total is the sum of counts; both feed the live metrics.
var slots = struct {
	mu       sync.Mutex
	counts   map[string]int
	accounts map[string]int
	total    int
}{counts: map[string]int{}, accounts: map[string]int{}}

// acquireAccountSlot takes one concurrency slot for the credential of auth,
// recording its account key for the live metrics.
func acquireAccountSlot(auth *cliproxyauth.Auth, limit int) func() {
	key := ""
	if auth != nil {
		key = cliproxyauth.CodexWebTextAccountKey(auth)
	}
	return acquireSlotForAccount(authID(auth), key, limit)
}

// acquireSlot takes one concurrency slot for authID. It returns a release
// function (safe to call more than once) or nil when the account is busy.
func acquireSlot(authID string, limit int) func() {
	return acquireSlotForAccount(authID, "", limit)
}

func acquireSlotForAccount(authID, accountKey string, limit int) func() {
	authID = strings.TrimSpace(authID)
	accountKey = strings.TrimSpace(accountKey)
	if accountKey == "" {
		accountKey = "auth:" + authID
	}
	if limit < 1 {
		limit = 1
	}
	slots.mu.Lock()
	if slots.counts[authID] >= limit {
		slots.mu.Unlock()
		return nil
	}
	if slots.accounts == nil {
		slots.accounts = map[string]int{}
	}
	slots.counts[authID]++
	slots.accounts[accountKey]++
	slots.total++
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
			if slots.accounts[accountKey] <= 1 {
				delete(slots.accounts, accountKey)
			} else {
				slots.accounts[accountKey]--
			}
			if slots.total > 0 {
				slots.total--
			}
			slots.mu.Unlock()
		})
	}
}

// inflightSlots returns the in-flight accounts (deduplicated by account key)
// and credentials (sum of slots).
func inflightSlots() (accounts, credentials int) {
	slots.mu.Lock()
	defer slots.mu.Unlock()
	return len(slots.accounts), slots.total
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
