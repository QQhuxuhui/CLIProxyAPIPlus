package webtext

import (
	"runtime"
	"strings"
	"testing"
)

// decodeFragments feeds total bytes of visible text as n append fragments
// and returns the bytes allocated while decoding them.
func decodeFragments(n, total int) uint64 {
	frag := strings.Repeat("a", total/n)
	lines := make([]string, 0, n)
	lines = append(lines, appendLine(frag))
	for i := 1; i < n; i++ {
		lines = append(lines, contLine(frag))
	}
	d := NewDecoder()
	d.FeedLine(assistantMsg("m1", "", "gpt-6"))
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for _, l := range lines {
		d.FeedLine(l)
	}
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func TestDecoderAppendAllocationsLinear(t *testing.T) {
	const total = 1 << 20
	few := decodeFragments(1024, total)
	many := decodeFragments(8192, total)
	// Per-line decoding costs grow with the line count; the text accumulation
	// must not copy the whole text on each fragment (that is ~total*n/2 bytes,
	// about 4 GiB for 8192 fragments).
	perLine := many / 8192
	if perLine > 16<<10 {
		t.Fatalf("allocated %d bytes per fragment for %d fragments (%d bytes for 1024)", perLine, 8192, few)
	}
}

func BenchmarkDecoderAppendFragments(b *testing.B) {
	frag := strings.Repeat("a", 64)
	line := contLine(frag)
	first := appendLine(frag)
	start := assistantMsg("m1", "", "gpt-6")
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		d := NewDecoder()
		d.FeedLine(start)
		d.FeedLine(first)
		for j := 0; j < 4096; j++ {
			d.FeedLine(line)
		}
	}
}
