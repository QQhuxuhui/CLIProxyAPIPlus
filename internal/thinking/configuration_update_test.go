package thinking

import "testing"

func TestCollapseConfigurationUpdates(t *testing.T) {
	const update = `{"type":"configuration_update","reasoning":{"effort":"HIGH"}}`
	for _, tc := range []struct {
		name, body, want string
		keep             bool
	}{
		{name: "no items", body: `{"input":[{"type":"message"}],"reasoning":{"effort":"low"}}`, want: `{"input":[{"type":"message"}],"reasoning":{"effort":"low"}}`},
		{name: "string input", body: `{"input":"hi"}`, want: `{"input":"hi"}`},
		{name: "last non-empty effort wins", body: `{"input":[` + update + `,{"type":"message"},{"type":"configuration_update","reasoning":{"effort":" "}}],"reasoning":{"effort":"low"}}`,
			want: `{"input":[{"type":"message"}],"reasoning":{"effort":"high"}}`},
		{name: "suffix keeps the top level", keep: true, body: `{"input":[` + update + `],"reasoning":{"effort":"low"}}`, want: `{"input":[],"reasoning":{"effort":"low"}}`},
		{name: "no effort", body: `{"input":[{"type":"configuration_update"}]}`, want: `{"input":[]}`},
	} {
		if got := string(CollapseConfigurationUpdates([]byte(tc.body), tc.keep)); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.name, got, tc.want)
		}
	}
}
