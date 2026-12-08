package webtext

import (
	"strings"
	"testing"
)

func TestSanitizeErrorMessageUnicodeCaseChange(t *testing.T) {
	// U+023A grows from 2 to 3 bytes when lowercased; U+212A (Kelvin sign)
	// shrinks from 3 bytes to 1. Offsets in a lowered copy must not be used
	// on the original.
	cases := [][2]string{
		{"Ⱥ overloaded", "Ⱥ unavailable"},
		{"ȺȺȺ Slow_Down", "ȺȺȺ unavailable"},
		{"KK server_is_OVERLOADED now", "KK unavailable now"},
		{"KKKK overloaded tail", "KKKK unavailable tail"},
		{"plain overloaded and slow_down", "plain unavailable and unavailable"},
	}
	for _, tc := range cases {
		in, want := tc[0], tc[1]
		got := sanitizeErrorMessage(in)
		if got != want {
			t.Fatalf("sanitizeErrorMessage(%q) = %q, want %q", in, got, want)
		}
		e := &GatewayError{Status: 503, Code: "x", Message: in}
		if body := strings.ToLower(e.Error()); strings.Contains(body, "overloaded") || strings.Contains(body, "slow_down") {
			t.Fatalf("Error() leaked banned fragment: %s", body)
		}
	}
}

func TestGateNumberUnicodeCaseChange(t *testing.T) {
	cases := map[string]int{
		"gpt-6_gate_12": 12,
		"GPT-6_GATE_3":  3,
		"ȺȺȺ_gate_7":    7,
		"KK_gate_12":    12,
		"gpt-6":         -1,
	}
	for in, want := range cases {
		if got := gateNumber(in); got != want {
			t.Fatalf("gateNumber(%q) = %d, want %d", in, got, want)
		}
	}
}
