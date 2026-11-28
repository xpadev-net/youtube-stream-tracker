package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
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

func TestPhaseReportAllowed(t *testing.T) {
	tests := []struct {
		cur, next model.MonitorStatus
		want      bool
	}{
		{model.StatusInitializing, model.StatusWaiting, true},
		{model.StatusWaiting, model.StatusMonitoring, true},
		{model.StatusMonitoring, model.StatusMonitoring, true},
		{model.StatusMonitoring, model.StatusWaiting, false},
		{model.StatusMonitoring, model.StatusCompleted, true},
		{model.StatusWaiting, model.StatusError, true},
		{model.StatusStopped, model.StatusMonitoring, false},
		{model.StatusStopped, model.StatusError, false},
		{model.StatusStopped, model.StatusStopped, true},
		{model.StatusCompleted, model.StatusMonitoring, false},
		{model.StatusError, model.StatusCompleted, false},
		{model.StatusScheduled, model.StatusMonitoring, true},
		{model.StatusWaiting, model.StatusScheduled, false},
	}
	for _, tt := range tests {
		if got := PhaseReportAllowed(tt.cur, tt.next); got != tt.want {
			t.Errorf("PhaseReportAllowed(%s,%s)=%v want %v", tt.cur, tt.next, got, tt.want)
		}
	}
}

func createInPhase(t *testing.T, s *Store, id string, phase model.MonitorStatus, cfg model.MonitorConfig) {
	t.Helper()
	if _, err := s.Create(context.Background(), CreateMonitorParams{
		ID: id, StreamURL: "https://www.youtube.com/watch?v=" + id, CallbackURL: "https://example.com/cb",
		Config: cfg, InitialPhase: phase,
	}); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, id, phase)
}

// A worker report arriving after the gateway stopped an expired reservation
// must not overwrite "stopped".
func TestReportPhaseCannotOverwriteStopped(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	createInPhase(t, s, "rp1", model.StatusWaiting, model.DefaultMonitorConfig())

	if cur, err := s.ReportPhase(ctx, "rp1", model.StatusMonitoring); err != nil || cur != model.StatusMonitoring {
		t.Fatalf("forward report: cur=%s err=%v", cur, err)
	}
	if ok, err := s.UpdateStatusWithCondition(ctx, "rp1", model.StatusMonitoring, model.StatusStopped); err != nil || !ok {
		t.Fatalf("stop: ok=%v err=%v", ok, err)
	}
	cur, err := s.ReportPhase(ctx, "rp1", model.StatusMonitoring)
	if !errors.Is(err, ErrPhaseRejected) || cur != model.StatusStopped {
		t.Fatalf("late report: cur=%s err=%v, want rejected by stopped", cur, err)
	}
	waitForStatus(t, s, "rp1", model.StatusStopped)
	if _, err := s.ReportPhase(ctx, "missing", model.StatusMonitoring); !errors.Is(err, ErrMonitorNotFound) {
		t.Errorf("missing monitor err = %v", err)
	}
}

func TestPhaseTransitionTimeOnlyChangesWithPhase(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	createInPhase(t, s, "pt1", model.StatusInitializing, model.DefaultMonitorConfig())
	m, _ := s.GetByID(ctx, "pt1")
	if m.PhaseChangedAt == nil {
		t.Fatal("PhaseChangedAt not set on create")
	}
	first := *m.PhaseChangedAt

	time.Sleep(1100 * time.Millisecond) // timestamps have 1s resolution
	if _, err := s.ReportPhase(ctx, "pt1", model.StatusInitializing); err != nil {
		t.Fatal(err)
	}
	live, _ := s.getLive(ctx, "pt1")
	ts, _, _ := unstructured.NestedString(live.Object, "status", "phaseTransitionTime")
	if ts != first.UTC().Format(time.RFC3339) {
		t.Errorf("same-phase report changed timestamp: %s vs %s", ts, first.UTC().Format(time.RFC3339))
	}
	if _, err := s.ReportPhase(ctx, "pt1", model.StatusWaiting); err != nil {
		t.Fatal(err)
	}
	live, _ = s.getLive(ctx, "pt1")
	ts2, _, _ := unstructured.NestedString(live.Object, "status", "phaseTransitionTime")
	if ts2 == ts {
		t.Error("phase change did not update phaseTransitionTime")
	}
}

// Evidence from the worker that the stream is live blocks the abandoned
// stop even if the phase never reached "monitoring".
func TestStopExpiredReservationSkipsLiveStream(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	cfg := model.DefaultMonitorConfig()
	end := time.Now().Add(-time.Hour)
	cfg.ScheduledEndTime = &end
	createInPhase(t, s, "live1", model.StatusWaiting, cfg)

	if err := s.UpdateStats(ctx, &model.MonitorStats{MonitorID: "live1", StreamStatus: model.StreamStatusLive}); err != nil {
		t.Fatal(err)
	}
	ok, err := s.StopExpiredReservation(ctx, "live1", model.StatusWaiting, time.Now(), time.Minute)
	if err != nil || ok {
		t.Fatalf("stop of live stream: ok=%v err=%v, want skipped", ok, err)
	}
}

// The age condition is evaluated on the live object, so a phase re-entered
// after the caller's snapshot is not matched by a stale candidate.
func TestUpdateStatusIfOlderThanUsesLiveTimestamp(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	createInPhase(t, s, "age1", model.StatusInitializing, model.DefaultMonitorConfig())

	ok, err := s.UpdateStatusIfOlderThan(ctx, "age1", model.StatusInitializing, model.StatusError, time.Hour)
	if err != nil || ok {
		t.Fatalf("fresh phase: ok=%v err=%v, want skipped", ok, err)
	}
	ok, err = s.UpdateStatusIfOlderThan(ctx, "age1", model.StatusInitializing, model.StatusError, 0)
	if err != nil || !ok {
		t.Fatalf("no min age: ok=%v err=%v, want applied", ok, err)
	}
}

func TestUpdateMonitorRejectsNonScheduled(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if _, err := s.Create(ctx, CreateMonitorParams{
		ID: "mon-run", StreamURL: "https://www.youtube.com/watch?v=run",
		CallbackURL: "https://example.com/cb", Config: model.DefaultMonitorConfig(),
		InitialPhase: model.StatusInitializing,
	}); err != nil {
		t.Fatal(err)
	}
	cb := "https://example.com/other"
	_, err := s.UpdateMonitor(ctx, "mon-run", UpdateMonitorParams{CallbackURL: &cb})
	if !errors.Is(err, ErrMonitorNotPatchable) {
		t.Fatalf("err = %v, want ErrMonitorNotPatchable", err)
	}
}

func TestCreateDetectsLegacyUnnormalizedDuplicate(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if _, err := s.Create(ctx, CreateMonitorParams{
		ID: "mon-legacy", StreamURL: "http://youtube.com/watch?v=dQw4w9WgXcQ",
		CallbackURL: "https://example.com/cb", Config: model.DefaultMonitorConfig(),
		InitialPhase: model.StatusInitializing,
	}); err != nil {
		t.Fatal(err)
	}
	waitInCache(t, s, "mon-legacy")
	_, err := s.Create(ctx, CreateMonitorParams{
		ID: "mon-new", StreamURL: "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		CallbackURL: "https://example.com/cb", Config: model.DefaultMonitorConfig(),
		InitialPhase: model.StatusInitializing,
	})
	if !errors.Is(err, ErrDuplicateMonitor) {
		t.Fatalf("err = %v, want ErrDuplicateMonitor", err)
	}
}

func TestCreateDetectsLegacyExtraQueryDuplicate(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if _, err := s.Create(ctx, CreateMonitorParams{
		ID: "mon-legacy-q", StreamURL: "https://www.youtube.com/watch?v=dQw4w9WgXcQ&t=30&list=PL1",
		CallbackURL: "https://example.com/cb", Config: model.DefaultMonitorConfig(),
		InitialPhase: model.StatusInitializing,
	}); err != nil {
		t.Fatal(err)
	}
	_, err := s.Create(ctx, CreateMonitorParams{
		ID: "mon-new-q", StreamURL: "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		CallbackURL: "https://example.com/cb", Config: model.DefaultMonitorConfig(),
		InitialPhase: model.StatusInitializing,
	})
	if !errors.Is(err, ErrDuplicateMonitor) {
		t.Fatalf("err = %v, want ErrDuplicateMonitor", err)
	}
}

func TestCreateConcurrentRespectsMaxActive(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	const workers, max = 12, 3
	var wg sync.WaitGroup
	var ok, limited atomic.Int32
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := s.Create(ctx, CreateMonitorParams{
				ID: fmt.Sprintf("mon-c%d", i), StreamURL: fmt.Sprintf("https://www.youtube.com/watch?v=vid%d", i),
				CallbackURL: "https://example.com/cb", Config: model.DefaultMonitorConfig(),
				InitialPhase: model.StatusInitializing, MaxActive: max,
			})
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, ErrMaxMonitors):
				limited.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if ok.Load() != max || limited.Load() != workers-max {
		t.Fatalf("created=%d limited=%d, want %d/%d", ok.Load(), limited.Load(), max, workers-max)
	}
}

func TestCreateConcurrentSameURLCreatesOnce(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	var ok, dup atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := s.Create(ctx, CreateMonitorParams{
				ID: fmt.Sprintf("mon-d%d", i), StreamURL: "https://www.youtube.com/watch?v=same",
				CallbackURL: "https://example.com/cb", Config: model.DefaultMonitorConfig(),
				InitialPhase: model.StatusInitializing,
			})
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, ErrDuplicateMonitor):
				dup.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if ok.Load() != 1 || dup.Load() != 7 {
		t.Fatalf("created=%d dup=%d, want 1/7", ok.Load(), dup.Load())
	}
}

func TestReportStatusOverwritesOnlyProvidedFields(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if _, err := s.Create(ctx, CreateMonitorParams{
		ID: "mon-rs", StreamURL: "https://www.youtube.com/watch?v=rs",
		CallbackURL: "https://example.com/cb", Config: model.DefaultMonitorConfig(),
		InitialPhase: model.StatusInitializing,
	}); err != nil {
		t.Fatal(err)
	}
	five, two, nine := 5, 2, 9
	if _, err := s.ReportStatus(ctx, "mon-rs", model.StatusMonitoring, StatsReport{TotalSegments: &five, BlackoutEvents: &two}); err != nil {
		t.Fatal(err)
	}
	// Second report touches only totalSegments; blackoutEvents must stay 2.
	if _, err := s.ReportStatus(ctx, "mon-rs", model.StatusMonitoring, StatsReport{TotalSegments: &nine}); err != nil {
		t.Fatal(err)
	}
	live, err := s.getLive(ctx, "mon-rs")
	if err != nil {
		t.Fatal(err)
	}
	if v, _, _ := unstructured.NestedInt64(live.Object, "status", "totalSegments"); v != 9 {
		t.Errorf("totalSegments = %d, want 9", v)
	}
	if v, _, _ := unstructured.NestedInt64(live.Object, "status", "blackoutEvents"); v != 2 {
		t.Errorf("blackoutEvents = %d, want 2 (unchanged)", v)
	}
}

func TestReportStatusRejectedWritesNoStats(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if _, err := s.Create(ctx, CreateMonitorParams{
		ID: "mon-rj", StreamURL: "https://www.youtube.com/watch?v=rj",
		CallbackURL: "https://example.com/cb", Config: model.DefaultMonitorConfig(),
		InitialPhase: model.StatusInitializing,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateStatus(ctx, "mon-rj", model.StatusStopped); err != nil {
		t.Fatal(err)
	}
	n := 7
	_, err := s.ReportStatus(ctx, "mon-rj", model.StatusMonitoring, StatsReport{TotalSegments: &n})
	if !errors.Is(err, ErrPhaseRejected) {
		t.Fatalf("err = %v, want ErrPhaseRejected", err)
	}
	live, _ := s.getLive(ctx, "mon-rj")
	if v, _, _ := unstructured.NestedInt64(live.Object, "status", "totalSegments"); v != 0 {
		t.Errorf("totalSegments = %d, want 0", v)
	}
}

// setPhaseAt rewrites status.phase / phaseTransitionTime directly on the live
// object (ts == "" removes the timestamp) to simulate an aged monitor.
func setPhaseAt(t *testing.T, s *Store, id string, phase model.MonitorStatus, ts string) {
	t.Helper()
	ctx := context.Background()
	live, err := s.getLive(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(live.Object, string(phase), "status", "phase")
	if ts == "" {
		unstructured.RemoveNestedField(live.Object, "status", "phaseTransitionTime")
	} else {
		_ = unstructured.SetNestedField(live.Object, ts, "status", "phaseTransitionTime")
	}
	if _, err := s.dyn.Resource(v1alpha1.GVR).Namespace(s.namespace).UpdateStatus(ctx, live, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, id, phase)
}

func TestTerminalGC(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	cutoff := now.Add(-24 * time.Hour)
	ts := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }

	for _, id := range []string{"old", "young", "unknown", "active", "boundary"} {
		createInPhase(t, s, id, model.StatusInitializing, model.DefaultMonitorConfig())
	}
	setPhaseAt(t, s, "old", model.StatusCompleted, ts(48*time.Hour))
	setPhaseAt(t, s, "young", model.StatusError, ts(time.Hour))
	setPhaseAt(t, s, "unknown", model.StatusStopped, "")
	setPhaseAt(t, s, "active", model.StatusMonitoring, ts(48*time.Hour))
	setPhaseAt(t, s, "boundary", model.StatusStopped, cutoff.Format(time.RFC3339))

	// Wait until the cache reflects the timestamps.
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, err := s.ListTerminalOlderThan(ctx, cutoff)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) == 1 && got[0].ID == "old" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("ListTerminalOlderThan = %v, want [old]", got)
		}
		time.Sleep(20 * time.Millisecond)
	}

	for id, want := range map[string]bool{"old": true, "young": false, "unknown": false, "active": false, "boundary": false} {
		ok, err := s.DeleteTerminalIfOlderThan(ctx, id, cutoff)
		if err != nil || ok != want {
			t.Errorf("%s: ok=%v err=%v, want %v", id, ok, err, want)
		}
	}
	if _, err := s.getLive(ctx, "old"); !errors.Is(err, ErrMonitorNotFound) {
		t.Errorf("old should be gone: %v", err)
	}
	for _, id := range []string{"young", "unknown", "active", "boundary"} {
		if _, err := s.getLive(ctx, id); err != nil {
			t.Errorf("%s should remain: %v", id, err)
		}
	}
	if ok, err := s.DeleteTerminalIfOlderThan(ctx, "old", cutoff); ok || err != nil {
		t.Errorf("deleting missing: ok=%v err=%v", ok, err)
	}
}

func TestStampMissingTerminalTransitionTimes(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	for _, id := range []string{"legacy", "dated", "live"} {
		createInPhase(t, s, id, model.StatusInitializing, model.DefaultMonitorConfig())
	}
	setPhaseAt(t, s, "legacy", model.StatusCompleted, "")
	dated := now.Add(-48 * time.Hour).Format(time.RFC3339)
	setPhaseAt(t, s, "dated", model.StatusStopped, dated)
	setPhaseAt(t, s, "live", model.StatusMonitoring, "")

	deadline := time.Now().Add(5 * time.Second)
	for {
		n, err := s.StampMissingTerminalTransitionTimes(ctx, now)
		if err != nil {
			t.Fatal(err)
		}
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stamped = %d, want 1", n)
		}
		time.Sleep(20 * time.Millisecond)
	}

	get := func(id string) string {
		live, err := s.getLive(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		v, _, _ := unstructured.NestedString(live.Object, "status", "phaseTransitionTime")
		return v
	}
	if got := get("legacy"); got != now.Format(time.RFC3339) {
		t.Errorf("legacy stamp = %q, want now", got)
	}
	if got := get("dated"); got != dated {
		t.Errorf("dated changed to %q", got)
	}
	if got := get("live"); got != "" {
		t.Errorf("non-terminal monitor stamped: %q", got)
	}
	// Stamped monitor is not yet expired, and a second pass is a no-op.
	if n, err := s.StampMissingTerminalTransitionTimes(ctx, now.Add(time.Hour)); err != nil || n != 0 {
		t.Errorf("second pass: n=%d err=%v", n, err)
	}
	if ok, err := s.DeleteTerminalIfOlderThan(ctx, "legacy", now.Add(-24*time.Hour)); ok || err != nil {
		t.Errorf("legacy deleted early: ok=%v err=%v", ok, err)
	}
	if ok, err := s.DeleteTerminalIfOlderThan(ctx, "legacy", now.Add(time.Minute)); !ok || err != nil {
		t.Errorf("legacy not deleted after retention: ok=%v err=%v", ok, err)
	}
}

// optsCapturingDyn records the DeleteOptions passed to Delete (the fake
// dynamic client drops them) and optionally fails the call.
type optsCapturingDyn struct {
	dynamic.Interface
	opts    *metav1.DeleteOptions
	failErr error
}

func (d *optsCapturingDyn) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return &optsCapturingNSRes{NamespaceableResourceInterface: d.Interface.Resource(gvr), d: d}
}

type optsCapturingNSRes struct {
	dynamic.NamespaceableResourceInterface
	d *optsCapturingDyn
}

func (r *optsCapturingNSRes) Namespace(ns string) dynamic.ResourceInterface {
	return &optsCapturingRes{ResourceInterface: r.NamespaceableResourceInterface.Namespace(ns), d: r.d}
}

type optsCapturingRes struct {
	dynamic.ResourceInterface
	d *optsCapturingDyn
}

func (r *optsCapturingRes) Delete(ctx context.Context, name string, opts metav1.DeleteOptions, sub ...string) error {
	o := opts
	r.d.opts = &o
	if r.d.failErr != nil {
		return r.d.failErr
	}
	return r.ResourceInterface.Delete(ctx, name, opts, sub...)
}

// The delete must carry the live object's UID and resourceVersion as
// preconditions, and a conflict (the object changed or was replaced after the
// live read) must leave it alone.
func TestTerminalGCDeletePreconditions(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	cutoff := now.Add(-24 * time.Hour)

	createInPhase(t, s, "pre", model.StatusInitializing, model.DefaultMonitorConfig())
	setPhaseAt(t, s, "pre", model.StatusCompleted, now.Add(-48*time.Hour).Format(time.RFC3339))
	// The fake does not assign UIDs; give the object one.
	live, err := s.getLive(ctx, "pre")
	if err != nil {
		t.Fatal(err)
	}
	live.SetUID("uid-1")
	if _, err := s.dyn.Resource(v1alpha1.GVR).Namespace(s.namespace).Update(ctx, live, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	live, _ = s.getLive(ctx, "pre")

	capt := &optsCapturingDyn{Interface: s.dyn, failErr: k8serrors.NewConflict(v1alpha1.GVR.GroupResource(), "pre", errors.New("changed"))}
	s.dyn = capt

	ok, err := s.DeleteTerminalIfOlderThan(ctx, "pre", cutoff)
	if err != nil || ok {
		t.Fatalf("conflict must skip deletion: ok=%v err=%v", ok, err)
	}
	p := capt.opts.Preconditions
	if p == nil || p.UID == nil || *p.UID != live.GetUID() || *p.UID != "uid-1" ||
		p.ResourceVersion == nil || *p.ResourceVersion != live.GetResourceVersion() {
		t.Fatalf("preconditions = %+v, want UID %q and resourceVersion %q", p, live.GetUID(), live.GetResourceVersion())
	}
	if _, err := s.getLive(ctx, "pre"); err != nil {
		t.Fatalf("monitor must remain after conflict: %v", err)
	}

	capt.failErr = nil
	if ok, err := s.DeleteTerminalIfOlderThan(ctx, "pre", cutoff); err != nil || !ok {
		t.Fatalf("delete after conflict cleared: ok=%v err=%v", ok, err)
	}
}
