package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestRateLimitBucketsAreIndependentPerRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// Use a fresh registry so repeated runs (-count=N) don't reuse spent buckets.
	orig := sharedLimiters
	sharedLimiters = &limiterRegistry{limiters: make(map[string]*rateLimiter)}
	t.Cleanup(func() {
		sharedLimiters.Stop()
		sharedLimiters = orig
	})
	r := gin.New()
	ok := func(c *gin.Context) { c.Status(http.StatusOK) }
	r.POST("/m", RateLimit("test-create", 2, time.Minute), ok)
	r.PATCH("/m", RateLimit("test-patch", 2, time.Minute), ok)
	r.DELETE("/m", RateLimit("test-delete", 2, time.Minute), ok)

	do := func(method string) int {
		req := httptest.NewRequest(method, "/m", nil)
		req.Header.Set(HeaderAPIKey, "client-a")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}

	// Exhaust PATCH and DELETE budgets.
	for _, m := range []string{http.MethodPatch, http.MethodDelete} {
		for i := 0; i < 2; i++ {
			if code := do(m); code != http.StatusOK {
				t.Fatalf("%s #%d: status %d, want 200", m, i, code)
			}
		}
		if code := do(m); code != http.StatusTooManyRequests {
			t.Fatalf("%s over limit: status %d, want 429", m, code)
		}
	}
	// POST still has its own full budget.
	for i := 0; i < 2; i++ {
		if code := do(http.MethodPost); code != http.StatusOK {
			t.Fatalf("POST #%d: status %d, want 200 (shared bucket?)", i, code)
		}
	}
	if code := do(http.MethodPost); code != http.StatusTooManyRequests {
		t.Fatalf("POST over limit: status %d, want 429", code)
	}
}
