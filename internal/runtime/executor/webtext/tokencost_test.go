package webtext

import (
	"strings"
	"testing"
	"time"
)

// pathologicalTexts are single pre-token runs whose BPE cost is superlinear.
var pathologicalTexts = map[string]string{
	"1 MiB of x":         strings.Repeat("x", 1<<20),
	"1 MiB of one CJK":   strings.Repeat("中", (1<<20)/3),
	"1 MiB of digits":    strings.Repeat("7", 1<<20),
	"1 MiB of one emoji": strings.Repeat("🚀", (1<<20)/4),
}

func TestCountTokensBoundedCost(t *testing.T) {
	for name, text := range pathologicalTexts {
		done := make(chan int, 1)
		go func() {
			n, _ := CountTokens(text)
			done <- n
		}()
		select {
		case n := <-done:
			if n <= 0 {
				t.Fatalf("%s: count %d", name, n)
			}
		case <-time.After(2 * costTimeoutScale * time.Second):
			t.Fatalf("%s: CountTokens did not finish within 2s", name)
		}
	}
}

func TestTruncateToTokensBoundedCost(t *testing.T) {
	for name, text := range pathologicalTexts {
		done := make(chan string, 1)
		go func() {
			out, _ := truncateToTokens(text, 1000)
			done <- out
		}()
		select {
		case out := <-done:
			if out == "" || !strings.HasPrefix(text, out) || len(out) >= len(text) {
				t.Fatalf("%s: truncated to %d bytes", name, len(out))
			}
		case <-time.After(2 * costTimeoutScale * time.Second):
			t.Fatalf("%s: truncateToTokens did not finish within 2s", name)
		}
	}
}

func TestBudgetPathologicalRunBoundedCost(t *testing.T) {
	text := strings.Repeat("x", 256<<10)
	total, _ := CountTokens(text)
	want, _ := truncateToTokens(text, total/2)
	done := make(chan runResult, 1)
	go func() { done <- runBudget(t, text, total/2, 64) }()
	select {
	case res := <-done:
		if res.err != nil || res.outcome.End != EndProxyBudget || res.text() != want {
			t.Fatalf("outcome=%+v err=%v", res.outcome, res.err)
		}
	case <-time.After(5 * costTimeoutScale * time.Second):
		t.Fatal("budget stage did not finish within 5s")
	}
}
