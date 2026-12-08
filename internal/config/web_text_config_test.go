package config

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestParseConfigBytesWebTextDefaults(t *testing.T) {
	cfg, errParse := ParseConfigBytes([]byte("host: ''\n"))
	if errParse != nil {
		t.Fatalf("ParseConfigBytes() error = %v", errParse)
	}
	wt := cfg.WebText
	if wt.Enabled {
		t.Fatal("Enabled = true, want false")
	}
	if wt.ErrorStatus != DefaultWebTextErrorStatus {
		t.Fatalf("ErrorStatus = %d, want %d", wt.ErrorStatus, DefaultWebTextErrorStatus)
	}
	if wt.DiscoveryInterval != "30m" {
		t.Fatalf("DiscoveryInterval = %q, want 30m", wt.DiscoveryInterval)
	}
	if wt.DiscoveryIntervalDuration() != 30*time.Minute {
		t.Fatalf("DiscoveryIntervalDuration() = %v", wt.DiscoveryIntervalDuration())
	}
	if wt.MaxConcurrencyPerAccount != 2 {
		t.Fatalf("MaxConcurrencyPerAccount = %d, want 2", wt.MaxConcurrencyPerAccount)
	}
	if len(wt.Models) != 0 {
		t.Fatalf("Models = %#v, want empty", wt.Models)
	}
}

func TestWebTextNormalize(t *testing.T) {
	c := WebTextConfig{
		ErrorStatus:              200,
		DiscoveryInterval:        "30s",
		MaxConcurrencyPerAccount: -3,
		Models: []WebTextModel{
			{Alias: "  ", Candidates: []WebTextCandidate{{Model: "m"}}},
			{Alias: " web-a ", Candidates: []WebTextCandidate{{Model: " "}, {Model: " m1 ", ThinkingEffort: true}}},
			{Alias: "WEB-A", Candidates: []WebTextCandidate{{Model: "m2"}}},
			{Alias: "web-b", Candidates: []WebTextCandidate{{Model: ""}}},
			{Alias: "web-c", Candidates: []WebTextCandidate{{Model: "m3", MaxChars: -5, ContextLimitTokens: -1}}},
		},
	}
	warnings := c.Normalize()
	if len(warnings) == 0 {
		t.Fatal("expected warnings")
	}
	if c.ErrorStatus != 529 {
		t.Fatalf("ErrorStatus = %d, want 529", c.ErrorStatus)
	}
	if c.DiscoveryInterval != "30m" {
		t.Fatalf("DiscoveryInterval = %q, want 30m", c.DiscoveryInterval)
	}
	if c.MaxConcurrencyPerAccount != 2 {
		t.Fatalf("MaxConcurrencyPerAccount = %d, want 2", c.MaxConcurrencyPerAccount)
	}
	if len(c.Models) != 2 {
		t.Fatalf("Models = %#v, want 2 entries", c.Models)
	}
	first := c.Models[0]
	if first.Alias != "web-a" || len(first.Candidates) != 1 || first.Candidates[0].Model != "m1" || !first.Candidates[0].ThinkingEffort {
		t.Fatalf("first model = %#v", first)
	}
	second := c.Models[1]
	if second.Alias != "web-c" || second.Candidates[0].MaxChars != 0 || second.Candidates[0].ContextLimitTokens != 0 {
		t.Fatalf("second model = %#v", second)
	}
}

func TestWebTextNormalizeRepairs(t *testing.T) {
	cases := []struct {
		name string
		in   WebTextConfig
		want WebTextConfig
	}{
		{"error status 600", WebTextConfig{ErrorStatus: 600}, WebTextConfig{ErrorStatus: 529, DiscoveryInterval: "30m", MaxConcurrencyPerAccount: 2}},
		{"valid values kept", WebTextConfig{ErrorStatus: 503, DiscoveryInterval: " 1m ", MaxConcurrencyPerAccount: 5}, WebTextConfig{ErrorStatus: 503, DiscoveryInterval: "1m", MaxConcurrencyPerAccount: 5}},
		{"bad duration", WebTextConfig{DiscoveryInterval: "soon"}, WebTextConfig{ErrorStatus: 529, DiscoveryInterval: "30m", MaxConcurrencyPerAccount: 2}},
		{"zero concurrency", WebTextConfig{MaxConcurrencyPerAccount: 0}, WebTextConfig{ErrorStatus: 529, DiscoveryInterval: "30m", MaxConcurrencyPerAccount: 2}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.in
			got.Normalize()
			if got.ErrorStatus != tc.want.ErrorStatus || got.DiscoveryInterval != tc.want.DiscoveryInterval || got.MaxConcurrencyPerAccount != tc.want.MaxConcurrencyPerAccount {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
	if d := (WebTextConfig{DiscoveryInterval: "45m"}).DiscoveryIntervalDuration(); d != 45*time.Minute {
		t.Fatalf("DiscoveryIntervalDuration(45m) = %v", d)
	}
	if d := (WebTextConfig{DiscoveryInterval: "10s"}).DiscoveryIntervalDuration(); d != 30*time.Minute {
		t.Fatalf("DiscoveryIntervalDuration(10s) = %v", d)
	}
}

func TestWebTextCandidateEffectiveLimits(t *testing.T) {
	const gatePrefix = "chatgpt_alpha_model_external_access_reserved"
	cases := []struct {
		candidate WebTextCandidate
		tokens    int
		chars     int
	}{
		{WebTextCandidate{Model: gatePrefix + "_gate_12"}, 100000, 0},
		{WebTextCandidate{Model: gatePrefix + "_gate_13"}, 100000, 0},
		{WebTextCandidate{Model: gatePrefix + "_gate_14"}, 22000, 0},
		{WebTextCandidate{Model: gatePrefix + "_gate_*"}, 22000, 0},
		{WebTextCandidate{Model: "gpt-6-t-mini"}, 22000, 118000},
		{WebTextCandidate{Model: "gpt-6-t-mini", ContextLimitTokens: 50000, MaxChars: 90000}, 50000, 90000},
		{WebTextCandidate{Model: gatePrefix + "_gate_12", ContextLimitTokens: 30000, MaxChars: 40000}, 30000, 40000},
		{WebTextCandidate{Model: "gpt-6-t-mini", MaxChars: -1}, 22000, 0},
	}
	for _, tc := range cases {
		if got := tc.candidate.EffectiveContextLimit(); got != tc.tokens {
			t.Errorf("%+v EffectiveContextLimit() = %d, want %d", tc.candidate, got, tc.tokens)
		}
		if got := tc.candidate.EffectiveMaxChars(); got != tc.chars {
			t.Errorf("%+v EffectiveMaxChars() = %d, want %d", tc.candidate, got, tc.chars)
		}
	}
}

func TestWebTextActive(t *testing.T) {
	if ok, reason := WebTextActive(nil); ok || reason == "" {
		t.Fatalf("nil cfg: got %t %q", ok, reason)
	}
	cfg := &Config{}
	if ok, reason := WebTextActive(cfg); ok || !strings.Contains(reason, "enabled") {
		t.Fatalf("disabled: got %t %q", ok, reason)
	}
	cfg.WebText.Enabled = true
	if ok, reason := WebTextActive(cfg); !ok || reason != "" {
		t.Fatalf("enabled: got %t %q", ok, reason)
	}
	cfg.NonStreamKeepAliveInterval = 5
	if ok, reason := WebTextActive(cfg); ok || !strings.Contains(reason, "nonstream-keepalive-interval") {
		t.Fatalf("keepalive: got %t %q", ok, reason)
	}
	cfg.NonStreamKeepAliveInterval = 0
	cfg.Home.Enabled = true
	if ok, reason := WebTextActive(cfg); ok || !strings.Contains(reason, "home") {
		t.Fatalf("home: got %t %q", ok, reason)
	}
}

func TestParseConfigBytesWebTextExample(t *testing.T) {
	data, errRead := os.ReadFile("../../config.example.yaml")
	if errRead != nil {
		t.Fatalf("read example: %v", errRead)
	}
	// Extract the commented web-text block and uncomment it.
	var block []string
	inBlock := false
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "# web-text:") {
			inBlock = true
		}
		if !inBlock {
			continue
		}
		if !strings.HasPrefix(line, "# ") {
			break
		}
		block = append(block, strings.TrimPrefix(line, "# "))
	}
	if len(block) == 0 {
		t.Fatal("web-text example block not found in config.example.yaml")
	}
	yamlText := strings.Join(block, "\n") + "\n"
	yamlText = strings.Replace(yamlText, "enabled: false", "enabled: true", 1)

	cfg, errParse := ParseConfigBytes([]byte(yamlText))
	if errParse != nil {
		t.Fatalf("ParseConfigBytes() error = %v\n%s", errParse, yamlText)
	}
	wt := cfg.WebText
	if !wt.Enabled || wt.ErrorStatus != 529 || wt.DiscoveryInterval != "30m" || wt.MaxConcurrencyPerAccount != 2 {
		t.Fatalf("scalars = %+v", wt)
	}
	if len(wt.Models) != 2 || wt.Models[0].Alias != "gpt-6-web" || wt.Models[1].Alias != "gpt-6-web-max" {
		t.Fatalf("models = %+v", wt.Models)
	}
	maxCands := wt.Models[1].Candidates
	if len(maxCands) != 3 || maxCands[0].ContextLimitTokens != 100000 || maxCands[1].EffectiveContextLimit() != 100000 || !maxCands[2].ThinkingEffort {
		t.Fatalf("gpt-6-web-max candidates = %+v", maxCands)
	}
	if !wt.Models[0].Candidates[0].ThinkingEffort || wt.Models[0].Candidates[0].EffectiveMaxChars() != 118000 {
		t.Fatalf("gpt-6-web candidate = %+v", wt.Models[0].Candidates[0])
	}
}

func TestWebTextNormalizeDropsAliasWithSlash(t *testing.T) {
	c := WebTextConfig{
		Models: []WebTextModel{
			{Alias: "team/web-a", Candidates: []WebTextCandidate{{Model: "m1"}}},
			{Alias: " /web-b", Candidates: []WebTextCandidate{{Model: "m2"}}},
			{Alias: "web-c", Candidates: []WebTextCandidate{{Model: "m3"}}},
		},
	}
	warnings := c.Normalize()
	if len(c.Models) != 1 || c.Models[0].Alias != "web-c" {
		t.Fatalf("Models = %#v, want only web-c", c.Models)
	}
	slashWarnings := 0
	for _, warning := range warnings {
		if strings.Contains(warning, "'/'") {
			slashWarnings++
		}
	}
	if slashWarnings != 2 {
		t.Fatalf("warnings = %q, want 2 slash warnings", warnings)
	}
}

func TestWebTextNormalizeDropsAliasWithThinkingSuffix(t *testing.T) {
	c := WebTextConfig{
		Models: []WebTextModel{
			{Alias: "web-a(high)", Candidates: []WebTextCandidate{{Model: "m1"}}},
			{Alias: " web-b(8192) ", Candidates: []WebTextCandidate{{Model: "m2"}}},
			{Alias: "web-c", Candidates: []WebTextCandidate{{Model: "m3"}}},
		},
	}
	warnings := c.Normalize()
	if len(c.Models) != 1 || c.Models[0].Alias != "web-c" {
		t.Fatalf("Models = %#v, want only web-c", c.Models)
	}
	suffixWarnings := 0
	for _, warning := range warnings {
		if strings.Contains(warning, "thinking suffix") {
			suffixWarnings++
		}
	}
	if suffixWarnings != 2 {
		t.Fatalf("thinking suffix warnings = %d (%v), want 2", suffixWarnings, warnings)
	}
}
