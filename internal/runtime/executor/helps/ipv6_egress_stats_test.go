package helps

import (
	"context"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/proxyutil"
)

func TestIPv6EgressStatsSnapshot(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	stats := newIPv6EgressStats(func() time.Time { return now })
	stats.SetClassifier(func(record usage.Record) (string, string) {
		line := IPv6EgressLineCodex
		if record.Model == "web-gpt" {
			line = IPv6EgressLineWeb
		}
		if record.AuthID == "bound" {
			return line, IPv6EgressGroupBound
		}
		if record.AuthID == "outside" {
			return line, ""
		}
		return line, IPv6EgressGroupUnbound
	})
	publish := func(authID, model string, failed bool, status int, ttft time.Duration) {
		stats.HandleUsage(context.Background(), usage.Record{AuthID: authID, Model: model, Failed: failed, Fail: usage.Failure{StatusCode: status}, TTFT: ttft})
	}
	for range 30 {
		publish("bound", "gpt-6-luna", false, 0, 2*time.Second)
	}
	for range 10 {
		publish("bound", "gpt-6-luna", true, 503, 0)
	}
	publish("plain", "gpt-6-luna", true, 401, 0)
	publish("plain", "gpt-6-luna", true, 429, 0)
	publish("plain", "web-gpt", false, 0, time.Second)
	publish("outside", "gpt-6-luna", false, 0, time.Second)
	stats.HandleUsage(context.Background(), usage.Record{AuthID: "bound", Model: "gpt-6-luna", AdditionalModel: true})

	// Old minutes fall out of a short window but stay in a long one.
	now = now.Add(30 * time.Minute)
	publish("bound", "gpt-6-luna", false, 0, 4*time.Second)

	short := stats.Snapshot(5)
	if got := short.Lines[0].Groups[IPv6EgressGroupBound]; got.Attempts != 1 || got.Success != 1 || got.TTFTP50MS != 4000 {
		t.Fatalf("5-minute bound codex = %+v", got)
	}
	long := stats.Snapshot(60)
	bound := long.Lines[0].Groups[IPv6EgressGroupBound]
	if bound.Attempts != 41 || bound.Success != 31 || bound.Overload != 10 || bound.ActiveAccounts != 1 {
		t.Fatalf("60-minute bound codex = %+v", bound)
	}
	plain := long.Lines[0].Groups[IPv6EgressGroupUnbound]
	if plain.Attempts != 2 || plain.AuthFail != 1 || plain.RateLimited != 1 {
		t.Fatalf("60-minute unbound codex = %+v", plain)
	}
	if web := long.Lines[1].Groups[IPv6EgressGroupUnbound]; long.Lines[1].Line != IPv6EgressLineWeb || web.Attempts != 1 || web.Success != 1 {
		t.Fatalf("web line = %+v", web)
	}
	if len(long.Lines[0].Points) != 60 || long.StepMinutes != 1 {
		t.Fatalf("points = %d, step = %d", len(long.Lines[0].Points), long.StepMinutes)
	}
	if long.InvalidatedAccounts[IPv6EgressGroupUnbound] != 1 || long.SeenAccounts[IPv6EgressGroupBound] != 1 || long.SeenAccounts[IPv6EgressGroupUnbound] != 1 {
		t.Fatalf("accounts: invalidated %v seen %v", long.InvalidatedAccounts, long.SeenAccounts)
	}
	// 31 of 41 codex attempts succeeded: the 70-79% decile.
	if got := long.Distribution[IPv6EgressGroupBound][7]; got != 1 {
		t.Fatalf("distribution = %v", long.Distribution[IPv6EgressGroupBound])
	}
	if day := stats.Snapshot(24 * 60); day.StepMinutes != 15 || len(day.Lines[0].Points) < 96 {
		t.Fatalf("24h step = %d, points = %d", day.StepMinutes, len(day.Lines[0].Points))
	}
}

func TestIPv6EgressClassify(t *testing.T) {
	cfg := &config.Config{}
	cfg.IPv6Egress = config.IPv6EgressConfig{Enable: true, Prefix: "2001:db8:1:ff80::/57", Percent: 50}
	cfg.WebImageModels = []string{"gpt-image-web"}
	cfg.WebText.Models = []config.WebTextModel{{Alias: "web-gpt"}}

	var bound, plain string
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		if proxyutil.Bind6Selected(50, id) {
			bound = id
		} else {
			plain = id
		}
	}
	if bound == "" || plain == "" {
		t.Fatal("test ids do not cover both groups")
	}
	if line, group := IPv6EgressClassify(cfg, "codex", bound, "gpt-6-luna", ""); line != IPv6EgressLineCodex || group != IPv6EgressGroupBound {
		t.Fatalf("bound codex = %s/%s", line, group)
	}
	if line, group := IPv6EgressClassify(cfg, "codex", plain, "web-gpt", ""); line != IPv6EgressLineWeb || group != IPv6EgressGroupUnbound {
		t.Fatalf("unbound web = %s/%s", line, group)
	}
	if line, _ := IPv6EgressClassify(cfg, "codex", plain, "x", "gpt-image-web"); line != IPv6EgressLineWeb {
		t.Fatalf("web image alias line = %s", line)
	}
	if _, group := IPv6EgressClassify(cfg, "claude", bound, "claude-x", ""); group != "" {
		t.Fatalf("other provider group = %q", group)
	}
	cfg.IPv6Egress.Enable = false
	if _, group := IPv6EgressClassify(cfg, "codex", bound, "gpt-6-luna", ""); group != "" {
		t.Fatalf("disabled group = %q", group)
	}
}
