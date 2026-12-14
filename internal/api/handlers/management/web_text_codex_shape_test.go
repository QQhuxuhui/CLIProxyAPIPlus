package management

import (
	"strings"
	"testing"
)

const codexShapeFixture = `port: 8317
web-text:
  enabled: true
  discovery-interval: 30m
  models:
    - alias: Web-A
      candidates:
        - model: m-one
      codex-shape:
        enabled: true
        prefix-tokens: 4147
        prefix-cached-tokens: 3968
        access-programs: '{"cyber":"standard"}'
    - alias: web-b
      candidates:
        - model: m-two
`

// A page that does not know codex-shape saves the alias without the block:
// the block on disk stays. An explicit block (or null) replaces it.
func TestWebTextCodexShapeOldClientKeepsDiskValue(t *testing.T) {
	env := newWebTextHandlerEnv(t, codexShapeFixture, aliasConflictControl{})
	etag, _ := env.get(t)
	body := `{"enabled":true,"discovery-interval":"45m","models":[{"alias":"web-a","candidates":[{"model":"m-one"}]},{"alias":"web-b","candidates":[{"model":"m-two"}]}]}`
	env.put(t, etag, body)
	disk := env.disk(t)
	if strings.Count(disk, "codex-shape:") != 1 || !strings.Contains(disk, "prefix-tokens: 4147") || !strings.Contains(disk, "prefix-cached-tokens: 3968") || !strings.Contains(disk, "discovery-interval: 45m") {
		t.Fatalf("disk = %s", disk)
	}
	models := env.h.cfg.WebText.Models
	if models[0].CodexShape == nil || models[0].CodexShape.PrefixTokens != 4147 || models[1].CodexShape != nil {
		t.Fatalf("runtime = %+v", models)
	}

	etag, _ = env.get(t)
	body = `{"enabled":true,"models":[{"alias":"web-a","codex-shape":{"enabled":true,"prefix-tokens":100},"candidates":[{"model":"m-one"}]},{"alias":"web-b","candidates":[{"model":"m-two"}]}]}`
	env.put(t, etag, body)
	if disk = env.disk(t); !strings.Contains(disk, "prefix-tokens: 100") || strings.Contains(disk, "prefix-cached-tokens") {
		t.Fatalf("disk after explicit block = %s", disk)
	}

	// A disabled block survives a save from a page that does not know it.
	etag, _ = env.get(t)
	body = `{"enabled":true,"models":[{"alias":"web-a","codex-shape":{"enabled":false,"prefix-tokens":100,"prefix-cached-tokens":64},"candidates":[{"model":"m-one"}]},{"alias":"web-b","candidates":[{"model":"m-two"}]}]}`
	env.put(t, etag, body)
	etag, _ = env.get(t)
	body = `{"enabled":true,"discovery-interval":"50m","models":[{"alias":"web-a","candidates":[{"model":"m-one"}]},{"alias":"web-b","candidates":[{"model":"m-two"}]}]}`
	env.put(t, etag, body)
	if disk = env.disk(t); !strings.Contains(disk, "prefix-cached-tokens: 64") || !strings.Contains(disk, "enabled: false") || !strings.Contains(disk, "discovery-interval: 50m") {
		t.Fatalf("disk after saving a disabled block = %s", disk)
	}

	etag, _ = env.get(t)
	body = `{"enabled":true,"models":[{"alias":"web-a","codex-shape":null,"candidates":[{"model":"m-one"}]},{"alias":"web-b","candidates":[{"model":"m-two"}]}]}`
	env.put(t, etag, body)
	if disk = env.disk(t); strings.Contains(disk, "codex-shape") {
		t.Fatalf("disk after null = %s", disk)
	}
}
