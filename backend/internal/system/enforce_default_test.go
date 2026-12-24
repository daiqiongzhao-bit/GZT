package system

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"shiftworkbench/internal/db"
	"shiftworkbench/internal/models"

	"github.com/gin-gonic/gin"
)

func resetEnforceCache() {
	enforceCache.mu.Lock()
	enforceCache.mode = ""
	enforceCache.at = time.Time{}
	enforceCache.mu.Unlock()
}

func TestEnforceDefaultIsOnAndFailClosed(t *testing.T) {
	t.Setenv("RBAC_ENFORCE", "")
	origDB := db.DB
	db.DB = nil
	t.Cleanup(func() {
		db.DB = origDB
		resetEnforceCache()
	})
	resetEnforceCache()

	if got := EnforceMode(); got != ModeOn {
		t.Fatalf("default EnforceMode should be on, got %s", got)
	}
	if got := normalizeMode("unexpected"); got != ModeOn {
		t.Fatalf("invalid mode should normalize to on, got %s", got)
	}
}

func TestGuardByPathModeOnBlocksUnauthorized(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var path, perm string
	for k, p := range routePerms {
		if p == PermAuth || p == "" || !strings.HasPrefix(k, "GET /api/") {
			continue
		}
		path = strings.TrimPrefix(k, "GET ")
		perm = p
		break
	}
	if perm == "" {
		t.Skip("no GET route perm found")
	}

	t.Run("on_blocks", func(t *testing.T) {
		t.Setenv("RBAC_ENFORCE", "on")
		r := gin.New()
		r.GET(path, func(c *gin.Context) {
			c.Set(CtxClaimsKey, &models.Claims{UserID: 0, Role: models.RoleExecutor})
			c.Next()
		}, GuardByPath(), func(c *gin.Context) { c.Status(http.StatusOK) })
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != http.StatusForbidden {
			t.Fatalf("ModeOn expected 403 for user without perm %s, got %d", perm, w.Code)
		}
	})

	t.Run("log_allows", func(t *testing.T) {
		t.Setenv("RBAC_ENFORCE", "log")
		r := gin.New()
		r.GET(path, func(c *gin.Context) {
			c.Set(CtxClaimsKey, &models.Claims{UserID: 0, Role: models.RoleExecutor})
			c.Next()
		}, GuardByPath(), func(c *gin.Context) { c.Status(http.StatusOK) })
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("ModeLog expected pass-through 200, got %d", w.Code)
		}
	})
}
