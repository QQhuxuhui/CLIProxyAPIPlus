package management

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestGetWebTextModelsReturnsSnapshot(t *testing.T) {
	gin.SetMode(gin.TestMode)
	original := webTextSnapshot
	t.Cleanup(func() { webTextSnapshot = original })
	webTextSnapshot = func() any {
		return map[string]any{
			"enabled":         true,
			"disabled_reason": "",
			"aliases":         []map[string]any{{"alias": "web-a"}},
		}
	}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/web-text/models", nil)
	(&Handler{}).GetWebTextModels(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v; body=%s", err, rec.Body.String())
	}
	if body["enabled"] != true {
		t.Fatalf("enabled = %v, want true; body=%s", body["enabled"], rec.Body.String())
	}
	aliases, _ := body["aliases"].([]any)
	if len(aliases) != 1 {
		t.Fatalf("aliases = %v, want one entry", body["aliases"])
	}
}

func TestGetWebTextModelsDefaultSnapshotSerializes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/web-text/models", nil)
	(&Handler{}).GetWebTextModels(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !json.Valid(rec.Body.Bytes()) {
		t.Fatalf("body is not JSON: %s", rec.Body.String())
	}
}
