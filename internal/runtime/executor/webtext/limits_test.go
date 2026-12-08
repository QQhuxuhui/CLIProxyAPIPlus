package webtext

import (
	"strings"
	"sync"
	"testing"
)

// resetCodecForTest drops the shared codec so the next o200k call builds a
// fresh one (with a not yet built reverse vocabulary).
func resetCodecForTest() {
	codecOnce = sync.Once{}
	codec, codecErr = nil, nil
}

// TestTruncateConcurrentFreshCodec runs concurrent first truncations on a
// fresh codec; with -race it detects unsynchronized lazy codec state.
func TestTruncateConcurrentFreshCodec(t *testing.T) {
	resetCodecForTest()
	t.Cleanup(resetCodecForTest)
	text := strings.Repeat("hello world, 你好世界 ", 50)
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			out, err := truncateToTokens(text, 10)
			if err != nil {
				errs <- err
				return
			}
			if out == "" || !strings.HasPrefix(text, out) {
				t.Errorf("unexpected truncation %q", out)
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}
