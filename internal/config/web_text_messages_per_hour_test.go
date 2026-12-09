package config

import (
	"strings"
	"testing"
)

func intValue(v int) *int { return &v }

func TestWebTextEffectiveMessagesPerHour(t *testing.T) {
	cases := []struct {
		name string
		in   *int
		want int
	}{
		{name: "unset", in: nil, want: DefaultWebTextMessagesPerHour},
		{name: "off", in: intValue(0), want: 0},
		{name: "custom", in: intValue(120), want: 120},
		{name: "max", in: intValue(10000), want: 10000},
		{name: "negative", in: intValue(-1), want: DefaultWebTextMessagesPerHour},
		{name: "too large", in: intValue(10001), want: DefaultWebTextMessagesPerHour},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := (WebTextConfig{MessagesPerHour: tc.in}).EffectiveMessagesPerHour(); got != tc.want {
				t.Fatalf("EffectiveMessagesPerHour() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestWebTextNormalizeMessagesPerHour(t *testing.T) {
	for _, bad := range []int{-5, 10001} {
		wt := WebTextConfig{MessagesPerHour: intValue(bad)}
		warnings := wt.Normalize()
		if len(warnings) != 1 || !strings.Contains(warnings[0], "messages-per-hour") {
			t.Fatalf("%d: warnings = %v", bad, warnings)
		}
		if wt.MessagesPerHour == nil || *wt.MessagesPerHour != DefaultWebTextMessagesPerHour {
			t.Fatalf("%d: normalized = %v", bad, wt.MessagesPerHour)
		}
	}
	src := intValue(0)
	wt := WebTextConfig{MessagesPerHour: src}
	if warnings := wt.Normalize(); len(warnings) != 0 {
		t.Fatalf("0 warnings = %v", warnings)
	}
	if wt.MessagesPerHour == nil || *wt.MessagesPerHour != 0 {
		t.Fatalf("0 normalized = %v", wt.MessagesPerHour)
	}
	unset := WebTextConfig{}
	unset.Normalize()
	if unset.MessagesPerHour != nil {
		t.Fatal("Normalize must keep an unset messages-per-hour unset")
	}
	// A normalized copy must not alias the source pointer.
	n := NormalizedWebTextConfig(WebTextConfig{MessagesPerHour: src})
	*src = 50
	if *n.MessagesPerHour != 0 {
		t.Fatal("normalized copy shares the messages-per-hour pointer")
	}
}

func TestWebTextMessagesPerHourYAMLRoundTrip(t *testing.T) {
	data := webTextPersistFixture
	etags := map[string]int{}
	for _, value := range []int{75, 0, 120} {
		wt, errParse := ParseWebTextSubtree([]byte(data))
		if errParse != nil {
			t.Fatal(errParse)
		}
		wt.MessagesPerHour = intValue(value)
		out, cfg := replaceAndReload(t, data, wt)
		if !strings.Contains(out, "future-key: keep-me") || strings.Count(out, "messages-per-hour:") != 1 {
			t.Fatalf("value %d: yaml = %s", value, out)
		}
		if got := cfg.WebText.EffectiveMessagesPerHour(); got != value {
			t.Fatalf("value %d: reloaded = %d", value, got)
		}
		reparsed, _ := ParseWebTextSubtree([]byte(out))
		if !strings.Contains(string(WebTextConfigJSON(reparsed)), `"messages-per-hour":`) {
			t.Fatalf("canonical json lacks messages-per-hour: %s", WebTextConfigJSON(reparsed))
		}
		etags[WebTextConfigETag(reparsed)] = value
		data = out
	}
	if len(etags) != 3 {
		t.Fatalf("etags must differ per value: %v", etags)
	}

	// Removing the value deletes the key and falls back to the default.
	wt, _ := ParseWebTextSubtree([]byte(data))
	wt.MessagesPerHour = nil
	out, cfg := replaceAndReload(t, data, wt)
	if strings.Contains(out, "messages-per-hour") || cfg.WebText.EffectiveMessagesPerHour() != DefaultWebTextMessagesPerHour {
		t.Fatalf("nil must delete the key: %s", out)
	}
	if got := (WebTextConfig{}); WebTextConfigETag(got) != WebTextConfigETag(WebTextConfig{MessagesPerHour: intValue(75)}) {
		t.Fatal("unset and explicit default must share the etag")
	}
}
