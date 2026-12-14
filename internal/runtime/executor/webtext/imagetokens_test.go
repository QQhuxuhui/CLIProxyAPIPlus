package webtext

import "testing"

// TestImageTokensMeasured replays the Codex line measurements of 2026-12-14
// (spec 4.2): size, then the tokens for auto, low, high and original.
func TestImageTokensMeasured(t *testing.T) {
	cases := []struct {
		w, h                      int
		auto, low, high, original int64
	}{
		{64, 64, 5, 5, 5, 5},
		{200, 200, 59, 59, 59, 59},
		{256, 256, 77, 77, 77, 77},
		{300, 1200, 457, 77, 457, 457},
		{384, 384, 173, 173, 173, 173},
		{512, 512, 308, 308, 308, 308},
		{513, 513, 347, 308, 347, 347},
		{640, 480, 361, 231, 361, 361},
		{768, 768, 692, 308, 692, 692},
		{800, 600, 571, 231, 571, 571},
		{1000, 40, 77, 20, 77, 77},
		{1024, 1024, 1229, 308, 1229, 1229},
		{1280, 720, 1105, 173, 1105, 1105},
		{1536, 1024, 1844, 212, 1844, 1844},
		{1600, 1600, 3001, 308, 3001, 3001},
		{1920, 1080, 2449, 173, 2449, 2449},
		{2048, 1536, 3687, 231, 2942, 3687},
		{2048, 2048, 4916, 308, 3001, 4916},
		{2560, 1440, 4321, 173, 2765, 4321},
		{3000, 2000, 7107, 212, 2881, 7107},
		{4096, 4096, 19661, 308, 3001, 19661},
	}
	for _, c := range cases {
		for detail, want := range map[string]int64{"": c.auto, "auto": c.auto, "low": c.low, "high": c.high, "original": c.original} {
			if got := imageTokens(c.w, c.h, detail); got != want {
				t.Errorf("imageTokens(%d, %d, %q) = %d, want %d", c.w, c.h, detail, got, want)
			}
		}
	}
}

// A high detail image whose scaled side is a whole number of patches up to
// floating point error keeps all of them (the formula gives 50x50).
func TestImageTokensHighFloatingPoint(t *testing.T) {
	for _, side := range []int{1708, 1928, 1600, 2048} {
		if got := imageTokens(side, side, "high"); got != 3001 {
			t.Errorf("imageTokens(%d, %d, high) = %d, want 3001", side, side, got)
		}
	}
}

func TestImageTokensRange(t *testing.T) {
	for _, size := range [][2]int{{0, 10}, {10, 0}, {-1, 10}, {16385, 10}, {10, 16385}} {
		if got := imageTokens(size[0], size[1], ""); got != 0 {
			t.Errorf("imageTokens(%d, %d) = %d, want 0", size[0], size[1], got)
		}
	}
	// The largest counted image: 512x512 patches.
	if got, want := imageTokens(16384, 16384, "original"), int64(512*512*6/5+1); got != want {
		t.Errorf("largest image = %d, want %d", got, want)
	}
	if got := imageTokens(1, 1, " LOW "); got != 2 {
		t.Errorf("1x1 low = %d, want 2", got)
	}
}
