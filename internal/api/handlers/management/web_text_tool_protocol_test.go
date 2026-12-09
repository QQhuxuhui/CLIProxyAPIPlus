package management

import (
	"net/http"
	"strings"
	"testing"
)

const toolProtocolFixture = `port: 8317
web-text:
  enabled: true
  discovery-interval: 30m
  models:
    - alias: Web-A
      tool-protocol: action
      candidates:
        - model: m-one
    - alias: web-b
      candidates:
        - model: m-two
`

func (e *webTextHandlerEnv) toolProtocols(t *testing.T) (string, map[string]string) {
	t.Helper()
	etag, body := e.get(t)
	cfg, _ := body["config"].(map[string]any)
	models, _ := cfg["models"].([]any)
	out := map[string]string{}
	for _, raw := range models {
		model, _ := raw.(map[string]any)
		alias, _ := model["alias"].(string)
		value, _ := model["tool-protocol"].(string)
		out[alias] = value
	}
	return etag, out
}

func TestWebTextToolProtocolOldClientKeepsDiskValue(t *testing.T) {
	env := newWebTextHandlerEnv(t, toolProtocolFixture, aliasConflictControl{})
	etag, protocols := env.toolProtocols(t)
	if protocols["Web-A"] != "action" || protocols["web-b"] != "" {
		t.Fatalf("initial = %v", protocols)
	}
	// An older page sends the alias (different case) without tool-protocol.
	body := `{"enabled":true,"discovery-interval":"45m","models":[{"alias":"web-a","candidates":[{"model":"m-one"}]},{"alias":"web-b","candidates":[{"model":"m-two"}]}]}`
	env.put(t, etag, body)
	etag2, protocols := env.toolProtocols(t)
	if protocols["web-a"] != "action" || protocols["web-b"] != "" {
		t.Fatalf("after omitted save = %v", protocols)
	}
	disk := env.disk(t)
	if strings.Count(disk, "tool-protocol: action") != 1 || !strings.Contains(disk, "discovery-interval: 45m") {
		t.Fatalf("disk = %s", disk)
	}
	if env.h.cfg.WebText.Models[0].ToolProtocol != "action" {
		t.Fatalf("runtime = %+v", env.h.cfg.WebText.Models)
	}

	// Explicit values win: auto on web-a, tool_call on web-b.
	body = `{"enabled":true,"discovery-interval":"45m","models":[{"alias":"web-a","tool-protocol":"auto","candidates":[{"model":"m-one"}]},{"alias":"web-b","tool-protocol":"tool_call","candidates":[{"model":"m-two"}]}]}`
	env.put(t, etag2, body)
	etag3, protocols := env.toolProtocols(t)
	if protocols["web-a"] != "auto" || protocols["web-b"] != "tool_call" || etag3 == etag2 {
		t.Fatalf("after explicit save = %v (etag %s vs %s)", protocols, etag3, etag2)
	}
	if disk = env.disk(t); !strings.Contains(disk, "tool-protocol: auto") || !strings.Contains(disk, "tool-protocol: tool_call") {
		t.Fatalf("disk = %s", disk)
	}

	// A new alias that omits the field stays empty (auto).
	body = `{"enabled":true,"discovery-interval":"45m","models":[{"alias":"web-c","candidates":[{"model":"m-three"}]}]}`
	env.put(t, etag3, body)
	if _, protocols = env.toolProtocols(t); protocols["web-c"] != "" || len(protocols) != 1 {
		t.Fatalf("new alias = %v", protocols)
	}
}

func TestWebTextToolProtocolRejectsInvalid(t *testing.T) {
	env := newWebTextHandlerEnv(t, toolProtocolFixture, aliasConflictControl{})
	etag, _ := env.get(t)
	for _, value := range []string{`"xml"`, `1`, `"tool-call"`} {
		body := `{"enabled":true,"models":[{"alias":"web-a","tool-protocol":` + value + `,"candidates":[{"model":"m-one"}]}]}`
		rec, decoded := env.do(t, http.MethodPut, etag, body, env.h.PutWebTextConfig)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("tool-protocol %s: status = %d body=%s", value, rec.Code, rec.Body.String())
		}
		if _, ok := decoded["problems"]; !ok {
			t.Fatalf("tool-protocol %s: body lacks problems: %s", value, rec.Body.String())
		}
	}
	// Unknown model fields are still rejected.
	body := `{"enabled":true,"models":[{"alias":"web-a","toolprotocolx":"action","candidates":[{"model":"m-one"}]}]}`
	if rec, _ := env.do(t, http.MethodPut, etag, body, env.h.PutWebTextConfig); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field: status = %d", rec.Code)
	}
	if got, _ := env.get(t); got != etag {
		t.Fatal("rejected PUT changed the config")
	}
}
