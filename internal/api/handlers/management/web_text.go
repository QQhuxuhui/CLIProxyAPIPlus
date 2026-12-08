package management

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webtext"
)

// webTextSnapshot is the snapshot source; tests replace it.
var webTextSnapshot = func() any { return webtext.Snapshot() }

// GetWebTextModels reports the web text line state: activation, hidden-model
// discovery, per-alias candidate availability and counters. It is read-only.
func (h *Handler) GetWebTextModels(c *gin.Context) {
	c.JSON(http.StatusOK, webTextSnapshot())
}
