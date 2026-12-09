package management

import (
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

const messagesPerHourFixture = `# keep me
port: 8317
web-text:
  enabled: true
  discovery-interval: 30m
  messages-per-hour: 75
  custom-key: kept
  models:
    - alias: web-a
      candidates:
        - model: m-one
`

func putWebTextBody(messagesPerHour string) string {
	field := ""
	if messagesPerHour != "" {
		field = `"messages-per-hour":` + messagesPerHour + `,`
	}
	return `{"enabled":true,"discovery-interval":"30m",` + field + `"models":[{"alias":"web-a","candidates":[{"model":"m-one"}]}]}`
}

func (e *webTextHandlerEnv) messagesPerHour(t *testing.T) (string, float64) {
	t.Helper()
	etag, body := e.get(t)
	cfg, _ := body["config"].(map[string]any)
	value, ok := cfg["messages-per-hour"].(float64)
	if !ok {
		t.Fatalf("GET config lacks messages-per-hour: %v", cfg)
	}
	return etag, value
}

func (e *webTextHandlerEnv) put(t *testing.T, etag, body string) {
	t.Helper()
	rec, decoded := e.do(t, http.MethodPut, etag, body, e.h.PutWebTextConfig)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT %s status = %d body=%s", body, rec.Code, rec.Body.String())
	}
	if got, _ := e.get(t); decoded["etag"] != got {
		t.Fatalf("PUT etag = %v, GET etag = %s", decoded["etag"], got)
	}
}

func TestWebTextMessagesPerHourSaveReloadETag(t *testing.T) {
	env := newWebTextHandlerEnv(t, messagesPerHourFixture, aliasConflictControl{})
	etag75, value := env.messagesPerHour(t)
	if value != 75 {
		t.Fatalf("initial messages-per-hour = %v", value)
	}

	env.put(t, etag75, putWebTextBody("0"))
	etag0, value := env.messagesPerHour(t)
	if value != 0 || etag0 == etag75 {
		t.Fatalf("after 0: value=%v etag=%s (75 etag %s)", value, etag0, etag75)
	}
	disk := env.disk(t)
	if !strings.Contains(disk, "messages-per-hour: 0") || !strings.Contains(disk, "custom-key: kept") || !strings.Contains(disk, "# keep me") {
		t.Fatalf("disk after 0 = %s", disk)
	}
	if env.h.cfg.WebText.EffectiveMessagesPerHour() != 0 {
		t.Fatalf("runtime messages-per-hour = %d, want 0", env.h.cfg.WebText.EffectiveMessagesPerHour())
	}

	env.put(t, etag0, putWebTextBody("120"))
	etag120, value := env.messagesPerHour(t)
	if value != 120 || etag120 == etag0 || etag120 == etag75 {
		t.Fatalf("after 120: value=%v etag=%s", value, etag120)
	}
	if disk = env.disk(t); !strings.Contains(disk, "messages-per-hour: 120") || strings.Count(disk, "messages-per-hour") != 1 {
		t.Fatalf("disk after 120 = %s", disk)
	}
	reloaded, errParse := config.ParseWebTextSubtree([]byte(disk))
	if errParse != nil || reloaded.EffectiveMessagesPerHour() != 120 {
		t.Fatalf("reload = %d, %v", reloaded.EffectiveMessagesPerHour(), errParse)
	}
	if env.h.cfg.WebText.EffectiveMessagesPerHour() != 120 {
		t.Fatalf("runtime messages-per-hour = %d, want 120", env.h.cfg.WebText.EffectiveMessagesPerHour())
	}
}

func TestWebTextMessagesPerHourOmittedKeepsDiskValue(t *testing.T) {
	disk := strings.Replace(messagesPerHourFixture, "messages-per-hour: 75", "messages-per-hour: 40", 1)
	env := newWebTextHandlerEnv(t, disk, aliasConflictControl{})
	etag, value := env.messagesPerHour(t)
	if value != 40 {
		t.Fatalf("initial = %v", value)
	}
	// An older client does not know the field; changing another field must
	// not reset the budget.
	body := strings.Replace(putWebTextBody(""), `"30m"`, `"45m"`, 1)
	env.put(t, etag, body)
	if _, value = env.messagesPerHour(t); value != 40 {
		t.Fatalf("after omitted save = %v, want 40", value)
	}
	if got := env.disk(t); !strings.Contains(got, "messages-per-hour: 40") || !strings.Contains(got, "discovery-interval: 45m") {
		t.Fatalf("disk = %s", got)
	}
}

func TestWebTextMessagesPerHourNullResets(t *testing.T) {
	disk := strings.Replace(messagesPerHourFixture, "messages-per-hour: 75", "messages-per-hour: 0", 1)
	env := newWebTextHandlerEnv(t, disk, aliasConflictControl{})
	etag, value := env.messagesPerHour(t)
	if value != 0 {
		t.Fatalf("initial = %v", value)
	}
	env.put(t, etag, putWebTextBody("null"))
	etagDefault, value := env.messagesPerHour(t)
	if value != 75 || etagDefault == etag {
		t.Fatalf("after null: value=%v etag=%s", value, etagDefault)
	}
	if got := env.disk(t); strings.Contains(got, "messages-per-hour") {
		t.Fatalf("null must delete the key: %s", got)
	}
	if env.h.cfg.WebText.MessagesPerHour != nil {
		t.Fatalf("runtime messages-per-hour = %v, want nil", *env.h.cfg.WebText.MessagesPerHour)
	}
}

func TestWebTextMessagesPerHourRejectsInvalid(t *testing.T) {
	env := newWebTextHandlerEnv(t, messagesPerHourFixture, aliasConflictControl{})
	etag, _ := env.get(t)
	for _, value := range []string{"-1", "10001", `"75"`, "1.5"} {
		rec, _ := env.do(t, http.MethodPut, etag, putWebTextBody(value), env.h.PutWebTextConfig)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("messages-per-hour %s: status = %d body=%s", value, rec.Code, rec.Body.String())
		}
	}
	if got, _ := env.get(t); got != etag {
		t.Fatal("rejected PUT changed the config")
	}
}
