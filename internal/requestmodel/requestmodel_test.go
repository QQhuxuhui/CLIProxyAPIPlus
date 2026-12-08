package requestmodel

import "testing"

func TestForRequestPath(t *testing.T) {
	cases := []struct{ path, model, want string }{
		{"/v1/messages", "claude-fable-5-dd-a-bew", "web-a"},
		{"/v1/messages/count_tokens/", "claude-fable-5-dd-a-bew(high)", "web-a(high)"},
		{"/v1beta/interactions", "models/web-a", "web-a"},
		{"/v1beta/interactions", " models/web-a(high) ", "web-a(high)"},
		{"/v1beta/interactions", "models/", "models/"},
		{"/v1/chat/completions", "models/web-a", "models/web-a"},
		{"/v1/responses", "claude-fable-5-dd-a-bew", "claude-fable-5-dd-a-bew"},
	}
	for _, tc := range cases {
		if got := ForRequestPath(tc.path, tc.model); got != tc.want {
			t.Errorf("ForRequestPath(%q, %q) = %q, want %q", tc.path, tc.model, got, tc.want)
		}
	}
}

func TestPathModel(t *testing.T) {
	cases := map[string]string{
		"/v1beta/models/web-a:generateContent": "web-a",
		"/v1beta/models/web-a":                 "web-a",
		"/v1beta/interactions":                 "",
	}
	for path, want := range cases {
		if got := PathModel(path); got != want {
			t.Errorf("PathModel(%q) = %q, want %q", path, got, want)
		}
	}
}
