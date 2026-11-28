package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/xpadev-net/youtube-stream-tracker/internal/monitortoken"
)

func TestInternalAPIKeyAuthPerMonitor(t *testing.T) {
	gin.SetMode(gin.TestMode)
	build := func(legacy bool) *gin.Engine {
		r := gin.New()
		g := r.Group("/internal/v1")
		g.Use(InternalAPIKeyAuth("master", legacy))
		g.PUT("/monitors/:monitor_id/status", func(c *gin.Context) { c.Status(http.StatusOK) })
		return r
	}
	do := func(r *gin.Engine, id, key string) int {
		req := httptest.NewRequest(http.MethodPut, "/internal/v1/monitors/"+id+"/status", nil)
		if key != "" {
			req.Header.Set(HeaderInternalAPIKey, key)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}
	tokA := monitortoken.Derive("master", "a")

	r := build(true)
	if c := do(r, "a", tokA); c != 200 {
		t.Fatalf("own token: %d", c)
	}
	if c := do(r, "b", tokA); c != 401 {
		t.Fatalf("other monitor token: %d", c)
	}
	if c := do(r, "b", ""); c != 401 {
		t.Fatalf("missing key: %d", c)
	}
	if c := do(r, "b", "master"); c != 200 {
		t.Fatalf("legacy key allowed: %d", c)
	}

	r = build(false)
	if c := do(r, "b", "master"); c != 401 {
		t.Fatalf("legacy key must be rejected: %d", c)
	}
	if c := do(r, "a", tokA); c != 200 {
		t.Fatalf("own token: %d", c)
	}
}
