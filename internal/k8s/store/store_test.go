package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/xpadev-net/youtube-stream-tracker/internal/k8s/apis/streamtracker/v1alpha1"
	"github.com/xpadev-net/youtube-stream-tracker/internal/model"
)

// newTestStore builds a Store backed by the fake dynamic client (no real
// cluster involved) and waits for its informer's initial cache sync.
func newTestStore(t *testing.T) *Store {
	t.Helper()
	scheme := runtime.NewScheme()
	gvrToListKind := map[schema.GroupVersionResource]string{
		v1alpha1.GVR: "StreamMonitorList",
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, gvrToListKind)
	s := NewStore(dyn, "default")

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

// waitInCache polls the informer's cache until id appears with the
// "initializing" status Create always sets (the fake client's watch
// delivers events asynchronously, just like a real cluster — and Create
// itself is two live writes, Create then UpdateStatus, so an object can
// transiently be visible in the cache with no status yet).
func waitInCache(t *testing.T, s *Store, id string) {
	t.Helper()
	waitForStatus(t, s, id, model.StatusInitializing)
}

// waitForStatus polls the informer's cache until id is visible with the
// given status, failing the test if that doesn't happen within the
// deadline. Any GetByID error (including ErrMonitorNotFound, expected
// while the cache hasn't yet observed a just-created object) is retried,
// not treated as an immediate failure.
func waitForStatus(t *testing.T, s *Store, id string, want model.MonitorStatus) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var lastErr error
	var lastStatus model.MonitorStatus
	for time.Now().Before(deadline) {
		got, err := s.GetByID(context.Background(), id)
		if err == nil && got.Status == want {
			return
		}
		lastErr = err
		if err == nil {
			lastStatus = got.Status
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s status=%s in cache: lastErr=%v lastStatus=%s", id, want, lastErr, lastStatus)
}

func TestCreateAndGetByID(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	m, err := s.Create(ctx, CreateMonitorParams{
		ID:           "mon-1",
		StreamURL:    "https://www.youtube.com/watch?v=abc",
		CallbackURL:  "https://example.com/cb",
		Config:       model.DefaultMonitorConfig(),
		InitialPhase: model.StatusInitializing,
	})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if m.Status != model.StatusInitializing {
		t.Fatalf("Status = %v, want %v", m.Status, model.StatusInitializing)
	}
	if m.StreamURL != "https://www.youtube.com/watch?v=abc" {
		t.Fatalf("StreamURL = %v, want the stream URL passed to Create", m.StreamURL)
	}

	waitInCache(t, s, "mon-1")

	got, err := s.GetByID(ctx, "mon-1")
	if err != nil {
		t.Fatalf("GetByID() error = %v", err)
	}
	if got.StreamURL != m.StreamURL {
		t.Errorf("StreamURL = %v, want %v", got.StreamURL, m.StreamURL)
	}
	if got.Status != model.StatusInitializing {
		t.Errorf("Status = %v, want %v (the status subresource write from Create must be visible)", got.Status, model.StatusInitializing)
	}
}

func TestGetByIDNotFound(t *testing.T) {
	s := newTestStore(t)
	_, err := s.GetByID(context.Background(), "does-not-exist")
	if !errors.Is(err, ErrMonitorNotFound) {
		t.Fatalf("GetByID() error = %v, want ErrMonitorNotFound", err)
	}
}

func TestCreateDuplicateStreamURL(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	params := CreateMonitorParams{
		ID:           "mon-1",
		StreamURL:    "https://www.youtube.com/watch?v=dup",
		CallbackURL:  "https://example.com/cb",
		Config:       model.DefaultMonitorConfig(),
		InitialPhase: model.StatusInitializing,
	}
	if _, err := s.Create(ctx, params); err != nil {
		t.Fatalf("first Create() error = %v", err)
	}
	waitInCache(t, s, "mon-1")

	params.ID = "mon-2"
	_, err := s.Create(ctx, params)
	if !errors.Is(err, ErrDuplicateMonitor) {
		t.Fatalf("second Create() error = %v, want ErrDuplicateMonitor", err)
	}
}

func TestCreateSameStreamURLAfterTerminal(t *testing.T) {
	// A monitor in a terminal (non-active) phase should not block a new
	// Create for the same stream URL.
	s := newTestStore(t)
	ctx := context.Background()

	params := CreateMonitorParams{
		ID:           "mon-1",
		StreamURL:    "https://www.youtube.com/watch?v=terminal",
		CallbackURL:  "https://example.com/cb",
		Config:       model.DefaultMonitorConfig(),
		InitialPhase: model.StatusInitializing,
	}
	if _, err := s.Create(ctx, params); err != nil {
		t.Fatalf("first Create() error = %v", err)
	}
	waitInCache(t, s, "mon-1")

	if err := s.UpdateStatus(ctx, "mon-1", model.StatusCompleted); err != nil {
		t.Fatalf("UpdateStatus() error = %v", err)
	}
	waitForStatus(t, s, "mon-1", model.StatusCompleted)

	params.ID = "mon-2"
	if _, err := s.Create(ctx, params); err != nil {
		t.Fatalf("second Create() for same stream URL after terminal status = %v, want nil", err)
	}
}

func TestUpdateStatusWithCondition(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if _, err := s.Create(ctx, CreateMonitorParams{
		ID:           "mon-1",
		StreamURL:    "https://www.youtube.com/watch?v=cas",
		CallbackURL:  "https://example.com/cb",
		Config:       model.DefaultMonitorConfig(),
		InitialPhase: model.StatusInitializing,
	}); err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	updated, err := s.UpdateStatusWithCondition(ctx, "mon-1", model.StatusInitializing, model.StatusWaiting)
	if err != nil {
		t.Fatalf("UpdateStatusWithCondition() error = %v", err)
	}
	if !updated {
		t.Fatal("expected update to succeed when current phase matches")
	}

	// Someone else already changed the phase away from "initializing" (it's
	// now "waiting"), so this condition no longer matches: expect a no-op,
	// not an error — mirrors the old `UPDATE ... WHERE status = $x` SQL.
	updated, err = s.UpdateStatusWithCondition(ctx, "mon-1", model.StatusInitializing, model.StatusMonitoring)
	if err != nil {
		t.Fatalf("UpdateStatusWithCondition() error = %v", err)
	}
	if updated {
		t.Fatal("expected update to be skipped due to condition mismatch")
	}

	// UpdateStatusWithCondition writes live; GetByID reads the informer's
	// cache, which may take a moment to observe the write. Poll for it —
	// if the skipped update had wrongly applied, this would time out
	// seeing "monitoring" forever instead of settling on "waiting".
	waitForStatus(t, s, "mon-1", model.StatusWaiting)
}

func TestUpdateStatusWithConditionNotFound(t *testing.T) {
	s := newTestStore(t)
	updated, err := s.UpdateStatusWithCondition(context.Background(), "does-not-exist", model.StatusInitializing, model.StatusWaiting)
	if err != nil {
		t.Fatalf("UpdateStatusWithCondition() error = %v, want nil", err)
	}
	if updated {
		t.Fatal("expected updated=false for a monitor that doesn't exist")
	}
}

func TestDeleteNotFound(t *testing.T) {
	s := newTestStore(t)
	err := s.Delete(context.Background(), "does-not-exist")
	if !errors.Is(err, ErrMonitorNotFound) {
		t.Fatalf("Delete() error = %v, want ErrMonitorNotFound", err)
	}
}

// TestListNegativeOffsetDoesNotPanic guards against a slice-bounds panic:
// a negative Offset (e.g. forwarded unchecked from a malformed
// ?offset=-1 query parameter) must be clamped to zero rather than passed
// straight into monitors[start:end].
func TestListNegativeOffsetDoesNotPanic(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if _, err := s.Create(ctx, CreateMonitorParams{
		ID:           "mon-1",
		StreamURL:    "https://www.youtube.com/watch?v=neg-offset",
		CallbackURL:  "https://example.com/cb",
		Config:       model.DefaultMonitorConfig(),
		InitialPhase: model.StatusInitializing,
	}); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	waitInCache(t, s, "mon-1")

	monitors, total, err := s.List(ctx, ListParams{Offset: -1})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if total != 1 {
		t.Fatalf("total = %d, want 1", total)
	}
	if len(monitors) != 1 {
		t.Fatalf("len(monitors) = %d, want 1", len(monitors))
	}
}

func TestScheduledReservation(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	start := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	end := start.Add(time.Hour)
	cfg := model.DefaultMonitorConfig()
	cfg.ScheduledStartTime = &start
	cfg.ScheduledEndTime = &end

	m, err := s.Create(ctx, CreateMonitorParams{
		ID:           "mon-sched",
		StreamURL:    "https://www.youtube.com/watch?v=sched",
		CallbackURL:  "https://example.com/cb",
		Config:       cfg,
		InitialPhase: model.StatusScheduled,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if m.Config.ScheduledEndTime == nil || !m.Config.ScheduledEndTime.Equal(end) {
		t.Fatalf("ScheduledEndTime not round-tripped: %v", m.Config.ScheduledEndTime)
	}
	waitForStatus(t, s, "mon-sched", model.StatusScheduled)

	list, err := s.ListScheduled(ctx)
	if err != nil || len(list) != 1 || list[0].ID != "mon-sched" {
		t.Fatalf("ListScheduled = %v, %v", list, err)
	}
	active, _ := s.GetActiveMonitors(ctx)
	if len(active) != 0 {
		t.Errorf("GetActiveMonitors must exclude scheduled, got %d", len(active))
	}
	if n, _ := s.CountActiveMonitors(ctx); n != 1 {
		t.Errorf("CountActiveMonitors = %d, want 1", n)
	}
	// A reservation blocks a duplicate for the same stream URL.
	_, err = s.Create(ctx, CreateMonitorParams{
		ID: "mon-dup", StreamURL: "https://www.youtube.com/watch?v=sched",
		CallbackURL: "https://example.com/cb", Config: model.DefaultMonitorConfig(),
		InitialPhase: model.StatusInitializing,
	})
	if !errors.Is(err, ErrDuplicateMonitor) {
		t.Errorf("duplicate err = %v, want ErrDuplicateMonitor", err)
	}
}

func TestUpdateMonitorRejectsInvertedSchedule(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	start := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	end := start.Add(time.Hour)
	cfg := model.DefaultMonitorConfig()
	cfg.ScheduledStartTime, cfg.ScheduledEndTime = &start, &end
	if _, err := s.Create(ctx, CreateMonitorParams{
		ID: "mon-inv", StreamURL: "https://www.youtube.com/watch?v=inv",
		CallbackURL: "https://example.com/cb", Config: cfg, InitialPhase: model.StatusScheduled,
	}); err != nil {
		t.Fatal(err)
	}

	// Update carries only a later start; the stored end must still be checked.
	later := end.Add(time.Hour)
	upd := model.DefaultMonitorConfig()
	upd.ScheduledStartTime = &later
	_, err := s.UpdateMonitor(ctx, "mon-inv", UpdateMonitorParams{Config: &upd})
	if !errors.Is(err, ErrInvalidSchedule) {
		t.Fatalf("err = %v, want ErrInvalidSchedule", err)
	}
}

func TestTransitionStatusReturnsLiveMonitor(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	start := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	cfg := model.DefaultMonitorConfig()
	cfg.ScheduledStartTime = &start
	if _, err := s.Create(ctx, CreateMonitorParams{
		ID: "mon-tr", StreamURL: "https://www.youtube.com/watch?v=tr",
		CallbackURL: "https://example.com/cb", Config: cfg, InitialPhase: model.StatusScheduled,
	}); err != nil {
		t.Fatal(err)
	}

	// Wrong expected phase: no transition, no monitor.
	m, ok, err := s.TransitionStatus(ctx, "mon-tr", model.StatusWaiting, model.StatusInitializing)
	if err != nil || ok || m != nil {
		t.Fatalf("mismatch: m=%v ok=%v err=%v", m, ok, err)
	}
	m, ok, err = s.TransitionStatus(ctx, "mon-tr", model.StatusScheduled, model.StatusInitializing)
	if err != nil || !ok || m == nil {
		t.Fatalf("transition: m=%v ok=%v err=%v", m, ok, err)
	}
	if m.Status != model.StatusInitializing || m.Config.ScheduledStartTime == nil || !m.Config.ScheduledStartTime.Equal(start) {
		t.Errorf("returned monitor wrong: %+v", m)
	}
}

func TestStopExpiredReservation(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now()
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)

	mk := func(id, url string, end time.Time) {
		cfg := model.DefaultMonitorConfig()
		cfg.ScheduledEndTime = &end
		if _, err := s.Create(ctx, CreateMonitorParams{ID: id, StreamURL: url, CallbackURL: "https://example.com/cb", Config: cfg, InitialPhase: model.StatusScheduled}); err != nil {
			t.Fatalf("Create(%s) error = %v", id, err)
		}
	}
	mk("expired", "https://www.youtube.com/watch?v=exp", past)
	mk("extended", "https://www.youtube.com/watch?v=ext", future)

	if ok, err := s.StopExpiredReservation(ctx, "extended", model.StatusScheduled, now, time.Second); err != nil || ok {
		t.Fatalf("extended deadline: got (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := s.StopExpiredReservation(ctx, "expired", model.StatusWaiting, now, time.Second); err != nil || ok {
		t.Fatalf("phase mismatch: got (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := s.StopExpiredReservation(ctx, "expired", model.StatusScheduled, now, time.Second); err != nil || !ok {
		t.Fatalf("expired: got (%v, %v), want (true, nil)", ok, err)
	}
	waitForStatus(t, s, "expired", model.StatusStopped)
}

func TestIsActiveLive(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if ok, err := s.IsActiveLive(ctx, "missing"); err != nil || ok {
		t.Fatalf("missing: got (%v, %v), want (false, nil)", ok, err)
	}
	if _, err := s.Create(ctx, CreateMonitorParams{ID: "live-1", StreamURL: "https://www.youtube.com/watch?v=live1", CallbackURL: "https://example.com/cb", Config: model.DefaultMonitorConfig(), InitialPhase: model.StatusInitializing}); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if ok, err := s.IsActiveLive(ctx, "live-1"); err != nil || !ok {
		t.Fatalf("initializing: got (%v, %v), want (true, nil)", ok, err)
	}
	if err := s.UpdateStatus(ctx, "live-1", model.StatusStopped); err != nil {
		t.Fatalf("UpdateStatus() error = %v", err)
	}
	if ok, err := s.IsActiveLive(ctx, "live-1"); err != nil || ok {
		t.Fatalf("stopped: got (%v, %v), want (false, nil)", ok, err)
	}
}
