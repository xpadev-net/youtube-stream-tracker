package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/xpadev-net/youtube-stream-tracker/internal/ids"
	"github.com/xpadev-net/youtube-stream-tracker/internal/k8s/apis/streamtracker/v1alpha1"
	"github.com/xpadev-net/youtube-stream-tracker/internal/k8s/store"
	"github.com/xpadev-net/youtube-stream-tracker/internal/model"
)

func TestIsValidYouTubeWatchURL(t *testing.T) {
	tests := []struct {
		name string
		url  string
		want bool
	}{
		{
			name: "valid YouTube watch URL",
			url:  "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
			want: true,
		},
		{
			name: "valid YouTube watch URL without www",
			url:  "https://youtube.com/watch?v=dQw4w9WgXcQ",
			want: true,
		},
		{
			name: "valid YouTube watch URL with http",
			url:  "http://www.youtube.com/watch?v=dQw4w9WgXcQ",
			want: true,
		},
		{
			name: "invalid URL - not YouTube",
			url:  "https://example.com/watch?v=dQw4w9WgXcQ",
			want: false,
		},
		{
			name: "invalid URL - wrong domain",
			url:  "https://youtu.be/dQw4w9WgXcQ",
			want: false,
		},
		{
			name: "invalid URL - missing video ID",
			url:  "https://www.youtube.com/watch",
			want: false,
		},
		{
			name: "invalid URL - short video ID",
			url:  "https://www.youtube.com/watch?v=short",
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isValidYouTubeWatchURL(tt.url); got != tt.want {
				t.Errorf("isValidYouTubeWatchURL(%v) = %v, want %v", tt.url, got, tt.want)
			}
		})
	}
}

func TestNewHandler(t *testing.T) {
	repo := &store.Store{}
	handler := NewHandler(repo, 50, nil, "internal-key", "signing-key", "stream-monitor-secrets", "internal-api-key", "webhook-signing-key", 10*time.Minute)

	if handler.repo != repo {
		t.Error("NewHandler() repo not set correctly")
	}

	if handler.maxMonitors != 50 {
		t.Errorf("NewHandler() maxMonitors = %v, want 50", handler.maxMonitors)
	}

	if handler.internalAPIKey != "internal-key" {
		t.Errorf("NewHandler() internalAPIKey = %v, want internal-key", handler.internalAPIKey)
	}

	if handler.webhookSigningKey != "signing-key" {
		t.Errorf("NewHandler() webhookSigningKey = %v, want signing-key", handler.webhookSigningKey)
	}
}

// TestCreateMonitorRequest tests the request structure
func TestCreateMonitorRequest(t *testing.T) {
	req := CreateMonitorRequest{
		StreamURL:   "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		CallbackURL: "https://example.com/webhook",
	}

	jsonData, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("Failed to marshal CreateMonitorRequest: %v", err)
	}

	var unmarshaled CreateMonitorRequest
	err = json.Unmarshal(jsonData, &unmarshaled)
	if err != nil {
		t.Fatalf("Failed to unmarshal CreateMonitorRequest: %v", err)
	}

	if unmarshaled.StreamURL != req.StreamURL {
		t.Errorf("Unmarshaled StreamURL = %v, want %v", unmarshaled.StreamURL, req.StreamURL)
	}

	if unmarshaled.CallbackURL != req.CallbackURL {
		t.Errorf("Unmarshaled CallbackURL = %v, want %v", unmarshaled.CallbackURL, req.CallbackURL)
	}
}

func TestUpdateMonitorStatusValidation(t *testing.T) {
	// Setup a handler with a fake repo that returns stats
	repo := &store.Store{}
	handler := NewHandler(repo, 50, nil, "internal-key", "signing-key", "stream-monitor-secrets", "internal-api-key", "webhook-signing-key", 10*time.Minute)

	router := setupTestRouter()
	router.PUT("/internal/v1/monitors/:monitor_id/status", handler.UpdateMonitorStatus)

	// Prepare a request with invalid stream_status
	validID := ids.NewMonitorID()
	body := `{"status":"monitoring","stream_status":"invalid_status"}`
	w := httptest.NewRecorder()
	req := httptest.NewRequest("PUT", "/internal/v1/monitors/"+validID+"/status", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for invalid stream_status, got %d", w.Code)
	}

	// Prepare a request with invalid health.video
	body = `{"status":"monitoring","health":{"video":"bad","audio":"ok"}}`
	w = httptest.NewRecorder()
	req = httptest.NewRequest("PUT", "/internal/v1/monitors/"+validID+"/status", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for invalid health.video, got %d", w.Code)
	}
}

// TestMonitorIDValidation tests that monitor IDs are validated correctly
func TestMonitorIDValidation(t *testing.T) {
	validID := ids.NewMonitorID()
	if !ids.IsValidMonitorID(validID) {
		t.Errorf("Generated monitor ID %v should be valid", validID)
	}

	invalidIDs := []string{
		"invalid",
		"mon-",
		"monitor-123",
		"",
	}

	for _, id := range invalidIDs {
		if ids.IsValidMonitorID(id) {
			t.Errorf("Monitor ID %v should be invalid", id)
		}
	}
}

// TestResponseStructures tests the response structures
func TestResponseStructures(t *testing.T) {
	// Test CreateMonitorResponse
	createResp := CreateMonitorResponse{
		MonitorID: "mon-123",
		Status:    "initializing",
		CreatedAt: "2026-01-24T00:00:00Z",
	}

	jsonData, err := json.Marshal(createResp)
	if err != nil {
		t.Fatalf("Failed to marshal CreateMonitorResponse: %v", err)
	}

	var unmarshaled CreateMonitorResponse
	err = json.Unmarshal(jsonData, &unmarshaled)
	if err != nil {
		t.Fatalf("Failed to unmarshal CreateMonitorResponse: %v", err)
	}

	if unmarshaled.MonitorID != createResp.MonitorID {
		t.Errorf("Unmarshaled MonitorID = %v, want %v", unmarshaled.MonitorID, createResp.MonitorID)
	}

	// Test DeleteMonitorResponse
	deleteResp := DeleteMonitorResponse{
		MonitorID: "mon-123",
		Deleted:   true,
		DeletedAt: "2026-01-24T00:00:00Z",
	}

	jsonData, err = json.Marshal(deleteResp)
	if err != nil {
		t.Fatalf("Failed to marshal DeleteMonitorResponse: %v", err)
	}

	var unmarshaledDelete DeleteMonitorResponse
	err = json.Unmarshal(jsonData, &unmarshaledDelete)
	if err != nil {
		t.Fatalf("Failed to unmarshal DeleteMonitorResponse: %v", err)
	}

	if unmarshaledDelete.MonitorID != deleteResp.MonitorID {
		t.Errorf("Unmarshaled MonitorID = %v, want %v", unmarshaledDelete.MonitorID, deleteResp.MonitorID)
	}
	if unmarshaledDelete.Deleted != deleteResp.Deleted {
		t.Errorf("Unmarshaled Deleted = %v, want %v", unmarshaledDelete.Deleted, deleteResp.Deleted)
	}
	if unmarshaledDelete.DeletedAt != deleteResp.DeletedAt {
		t.Errorf("Unmarshaled DeletedAt = %v, want %v", unmarshaledDelete.DeletedAt, deleteResp.DeletedAt)
	}
}

// TestHealthResponse tests the health response structure
func TestHealthResponse(t *testing.T) {
	health := HealthResponse{
		Video:       "ok",
		Audio:       "ok",
		LastCheckAt: "2026-01-24T00:00:00Z",
	}

	jsonData, err := json.Marshal(health)
	if err != nil {
		t.Fatalf("Failed to marshal HealthResponse: %v", err)
	}

	var unmarshaled HealthResponse
	err = json.Unmarshal(jsonData, &unmarshaled)
	if err != nil {
		t.Fatalf("Failed to unmarshal HealthResponse: %v", err)
	}

	if unmarshaled.Video != health.Video {
		t.Errorf("Unmarshaled Video = %v, want %v", unmarshaled.Video, health.Video)
	}
}

// TestStatsResponse tests the stats response structure
func TestStatsResponse(t *testing.T) {
	stats := StatsResponse{
		TotalSegmentsAnalyzed: 100,
		BlackoutEvents:        5,
		SilenceEvents:         3,
	}

	jsonData, err := json.Marshal(stats)
	if err != nil {
		t.Fatalf("Failed to marshal StatsResponse: %v", err)
	}

	var unmarshaled StatsResponse
	err = json.Unmarshal(jsonData, &unmarshaled)
	if err != nil {
		t.Fatalf("Failed to unmarshal StatsResponse: %v", err)
	}

	if unmarshaled.TotalSegmentsAnalyzed != stats.TotalSegmentsAnalyzed {
		t.Errorf("Unmarshaled TotalSegmentsAnalyzed = %v, want %v", unmarshaled.TotalSegmentsAnalyzed, stats.TotalSegmentsAnalyzed)
	}
}

// TestPaginationInfo tests pagination structure
func TestPaginationInfo(t *testing.T) {
	pagination := PaginationInfo{
		Total:  100,
		Limit:  50,
		Offset: 0,
	}

	jsonData, err := json.Marshal(pagination)
	if err != nil {
		t.Fatalf("Failed to marshal PaginationInfo: %v", err)
	}

	var unmarshaled PaginationInfo
	err = json.Unmarshal(jsonData, &unmarshaled)
	if err != nil {
		t.Fatalf("Failed to unmarshal PaginationInfo: %v", err)
	}

	if unmarshaled.Total != pagination.Total {
		t.Errorf("Unmarshaled Total = %v, want %v", unmarshaled.Total, pagination.Total)
	}
}

// Helper function to create a test router
func setupTestRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	return gin.New()
}

// TestHandlerStructure tests that handler can be created without errors
func TestHandlerStructure(t *testing.T) {
	router := setupTestRouter()
	repo := &store.Store{}

	handler := NewHandler(repo, 50, nil, "test-key", "test-signing-key", "stream-monitor-secrets", "internal-api-key", "webhook-signing-key", 10*time.Minute)

	// Test that handler can be used in a route
	router.GET("/test", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"handler": "created"})
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/test", nil)
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Test router status = %v, want %v", w.Code, http.StatusOK)
	}

	_ = handler // Suppress unused variable warning
}

// TestDeleteMonitorInvalidID tests that DeleteMonitor returns 404 for invalid monitor IDs.
func TestDeleteMonitorInvalidID(t *testing.T) {
	handler := NewHandler(&store.Store{}, 50, nil, "key", "sign", "secrets", "ak", "sk", 10*time.Minute)
	router := setupTestRouter()
	router.DELETE("/api/v1/monitors/:monitor_id", handler.DeleteMonitor)

	tests := []struct {
		name       string
		monitorID  string
		wantStatus int
	}{
		{"invalid format", "invalid-id", http.StatusNotFound},
		{"empty", "", http.StatusNotFound}, // no route matches empty segment, gin returns 404
		{"wrong prefix", "xxx-019cc345-8cb0-7360-92b8-b2053687b94e", http.StatusNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequest("DELETE", "/api/v1/monitors/"+tt.monitorID, nil)
			router.ServeHTTP(w, req)
			if w.Code != tt.wantStatus {
				t.Errorf("DELETE %s: got status %d, want %d", tt.monitorID, w.Code, tt.wantStatus)
			}
		})
	}
}

func TestShouldDeferPodCreation(t *testing.T) {
	now := time.Now()
	lead := 10 * time.Minute
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }

	tests := []struct {
		name  string
		start *time.Time
		want  bool
	}{
		{"no start time", nil, false},
		{"far future", at(time.Hour), true},
		{"just beyond lead", at(lead + time.Second), true},
		{"exactly at lead", at(lead), false},
		{"inside lead window", at(5 * time.Minute), false},
		{"already past", at(-time.Minute), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := model.DefaultMonitorConfig()
			cfg.ScheduledStartTime = tt.start
			if got := shouldDeferPodCreation(cfg, now, lead); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestApplyConfigOverridesNormalizesScheduleTimes(t *testing.T) {
	s := time.Date(2026, 1, 1, 18, 0, 0, 100_000_000, time.UTC)
	e := time.Date(2026, 1, 1, 18, 0, 0, 900_000_000, time.UTC)
	got := applyConfigOverrides(model.DefaultMonitorConfig(), &MonitorConfigRequest{ScheduledStartTime: &s, ScheduledEndTime: &e})
	if got.ScheduledStartTime.Nanosecond() != 0 || got.ScheduledEndTime.Nanosecond() != 0 {
		t.Error("schedule times must be truncated to whole seconds")
	}
	if got.Validate() == nil {
		t.Error("same-second start/end must fail validation (end not after start)")
	}
}

func TestListMonitorsAcceptsScheduledFilter(t *testing.T) {
	if !listableMonitorStatuses[model.StatusScheduled] {
		t.Error("list filter must accept scheduled")
	}
	if validMonitorStatuses[model.StatusScheduled] {
		t.Error("workers must not be able to report scheduled")
	}
}

func TestNormalizeYouTubeWatchURL(t *testing.T) {
	const canonical = "https://www.youtube.com/watch?v=dQw4w9WgXcQ"
	valid := []string{
		"https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		"http://youtube.com/watch?v=dQw4w9WgXcQ",
		"https://www.youtube.com/watch?v=dQw4w9WgXcQ&foo=1",
		"https://www.youtube.com/watch?v=dQw4w9WgXcQ&t=30s&list=abc",
		"https://www.youtube.com/watch?v=dQw4w9WgXcQ#frag",
	}
	for _, u := range valid {
		got, ok := normalizeYouTubeWatchURL(u)
		if !ok || got != canonical {
			t.Errorf("normalize(%q) = %q, %v; want %q, true", u, got, ok, canonical)
		}
	}
	invalid := []string{
		"https://www.youtube.com/watch?v=dQw4w9WgXcQextra", // 12+ ID chars
		"https://www.youtube.com/watch?v=dQw4w9WgXc",       // 10 chars
		"https://www.youtube.com/watch?v=dQw4w9WgXcQ/x",
		"https://www.youtube.com/watch?foo=1&v=dQw4w9WgXcQ",
		"https://evil.com/?u=https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		"https://www.youtube.com.evil.com/watch?v=dQw4w9WgXcQ",
	}
	for _, u := range invalid {
		if got, ok := normalizeYouTubeWatchURL(u); ok {
			t.Errorf("normalize(%q) = %q, want invalid", u, got)
		}
	}
}

func newAPITestStore(t *testing.T) *store.Store {
	t.Helper()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{v1alpha1.GVR: "StreamMonitorList"})
	s := store.NewStore(dyn, "default")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go s.Run(ctx)
	syncCtx, syncCancel := context.WithTimeout(ctx, 5*time.Second)
	defer syncCancel()
	if !s.WaitForCacheSync(syncCtx) {
		t.Fatal("timed out waiting for cache sync")
	}
	return s
}

func doJSON(router *gin.Engine, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func TestRequestBodyTooLarge(t *testing.T) {
	h := NewHandler(&store.Store{}, 50, nil, "key", "sign", "secrets", "ak", "sk", 10*time.Minute)
	router := setupTestRouter()
	router.POST("/api/v1/monitors", h.CreateMonitor)
	router.PATCH("/api/v1/monitors/:monitor_id", h.PatchMonitor)
	router.PUT("/internal/v1/monitors/:monitor_id/status", h.UpdateMonitorStatus)
	router.POST("/internal/v1/monitors/:monitor_id/terminate", h.TerminateMonitor)

	big := `{"stream_url":"https://www.youtube.com/watch?v=dQw4w9WgXcQ","callback_url":"https://example.com","metadata":{"x":"` +
		strings.Repeat("a", maxRequestBodyBytes) + `"}}`
	id := ids.NewMonitorID()
	padded := `{"stream_url":"x","callback_url":"y"}` + strings.Repeat(" ", maxRequestBodyBytes)
	if w := doJSON(router, "POST", "/api/v1/monitors", padded); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("trailing padding: status %d, want 413", w.Code)
	}
	for _, tc := range []struct{ method, path string }{
		{"POST", "/api/v1/monitors"},
		{"PATCH", "/api/v1/monitors/" + id},
		{"PUT", "/internal/v1/monitors/" + id + "/status"},
		{"POST", "/internal/v1/monitors/" + id + "/terminate"},
	} {
		w := doJSON(router, tc.method, tc.path, big)
		if w.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("%s %s: status %d, want 413 (%s)", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
}

func TestCreateMonitorMetadataTooLarge(t *testing.T) {
	h := NewHandler(&store.Store{}, 50, nil, "key", "sign", "secrets", "ak", "sk", 10*time.Minute)
	router := setupTestRouter()
	router.POST("/api/v1/monitors", h.CreateMonitor)

	body := `{"stream_url":"https://www.youtube.com/watch?v=dQw4w9WgXcQ","callback_url":"https://example.com/cb","metadata":{"x":"` +
		strings.Repeat("a", maxMetadataBytes) + `"}}`
	w := doJSON(router, "POST", "/api/v1/monitors", body)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "metadata") {
		t.Errorf("status %d body %s, want 400 mentioning metadata", w.Code, w.Body.String())
	}
}

func TestListMonitorsInvalidLimit(t *testing.T) {
	h := NewHandler(newAPITestStore(t), 50, nil, "key", "sign", "secrets", "ak", "sk", 10*time.Minute)
	router := setupTestRouter()
	router.GET("/api/v1/monitors", h.ListMonitors)

	for _, q := range []string{"abc", "0", "-1", "101", "1.5"} {
		w := doJSON(router, "GET", "/api/v1/monitors?limit="+q, "")
		if w.Code != http.StatusBadRequest {
			t.Errorf("limit=%s: status %d, want 400", q, w.Code)
		}
	}
	for _, q := range []string{"1", "100"} {
		w := doJSON(router, "GET", "/api/v1/monitors?limit="+q, "")
		if w.Code != http.StatusOK {
			t.Errorf("limit=%s: status %d, want 200 (%s)", q, w.Code, w.Body.String())
		}
	}
}

func TestPatchMonitorOnlyScheduled(t *testing.T) {
	repo := newAPITestStore(t)
	h := NewHandler(repo, 50, nil, "key", "sign", "secrets", "ak", "sk", 10*time.Minute)
	router := setupTestRouter()
	router.PATCH("/api/v1/monitors/:monitor_id", h.PatchMonitor)
	ctx := context.Background()

	create := func(videoID string, phase model.MonitorStatus) string {
		id := ids.NewMonitorID()
		cfg := model.DefaultMonitorConfig()
		if _, err := repo.Create(ctx, store.CreateMonitorParams{
			ID: id, StreamURL: "https://www.youtube.com/watch?v=" + videoID,
			CallbackURL: "https://example.com/cb", Config: cfg, InitialPhase: phase,
		}); err != nil {
			t.Fatal(err)
		}
		// PatchMonitor merges config from the informer cache, which lags the
		// live write; wait until the monitor is visible there.
		deadline := time.Now().Add(5 * time.Second)
		for {
			if m, err := repo.GetByID(ctx, id); err == nil && m.Status == phase {
				return id
			}
			if time.Now().After(deadline) {
				t.Fatalf("monitor %s never reached phase %s in cache", id, phase)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	body := `{"config":{"check_interval_sec":30}}`

	scheduled := create("sched000001", model.StatusScheduled)
	if w := doJSON(router, "PATCH", "/api/v1/monitors/"+scheduled, body); w.Code != http.StatusOK {
		t.Errorf("scheduled: status %d, want 200 (%s)", w.Code, w.Body.String())
	}

	running := create("run00000001", model.StatusInitializing)
	w := doJSON(router, "PATCH", "/api/v1/monitors/"+running, body)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "MONITOR_NOT_PATCHABLE") {
		t.Errorf("initializing: status %d body %s, want 409 MONITOR_NOT_PATCHABLE", w.Code, w.Body.String())
	}
}
