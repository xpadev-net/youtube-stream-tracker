package k8s

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/xpadev-net/youtube-stream-tracker/internal/k8s/apis/streamtracker/v1alpha1"
	"github.com/xpadev-net/youtube-stream-tracker/internal/k8s/store"
	"github.com/xpadev-net/youtube-stream-tracker/internal/model"
)

// fakeTransitioner simulates the live phase of each monitor, independent of
// the (possibly stale) phase carried by the cached *model.Monitor.
type fakeTransitioner struct {
	mu   sync.Mutex
	live map[string]model.MonitorStatus
	// liveEnd, if set for an id, is the live scheduled end time (which may
	// differ from the cached one if a PATCH extended it).
	liveEnd map[string]time.Time
	calls   []string
}

func (f *fakeTransitioner) StopExpiredReservation(_ context.Context, id string, current model.MonitorStatus, now time.Time, tolerance time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, id)
	if f.live[id] != current {
		return false, nil
	}
	if end, ok := f.liveEnd[id]; ok && !now.After(end.Add(tolerance)) {
		return false, nil
	}
	f.live[id] = model.StatusStopped
	return true, nil
}

type fakePodDeleter struct {
	deleted []string
}

func (f *fakePodDeleter) DeleteWorkerPod(_ context.Context, id string) error {
	f.deleted = append(f.deleted, id)
	return nil
}

func reservationMonitor(id string, status model.MonitorStatus, end *time.Time) *model.Monitor {
	return &model.Monitor{ID: id, Status: status, Config: model.MonitorConfig{ScheduledEndTime: end}}
}

func TestStopAbandonedReservations(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tolerance := 30 * time.Second
	r := &Reconciler{timeout: tolerance}

	pastBeyondTolerance := now.Add(-tolerance - time.Second)
	pastWithinTolerance := now.Add(-tolerance + time.Second)
	future := now.Add(time.Hour)

	tests := []struct {
		name        string
		monitor     *model.Monitor
		live        model.MonitorStatus
		wantStopped bool
	}{
		{"scheduled past end", reservationMonitor("a", model.StatusScheduled, &pastBeyondTolerance), model.StatusScheduled, true},
		{"initializing past end", reservationMonitor("a", model.StatusInitializing, &pastBeyondTolerance), model.StatusInitializing, true},
		{"waiting past end", reservationMonitor("a", model.StatusWaiting, &pastBeyondTolerance), model.StatusWaiting, true},
		{"within tolerance", reservationMonitor("a", model.StatusScheduled, &pastWithinTolerance), model.StatusScheduled, false},
		{"end in future", reservationMonitor("a", model.StatusScheduled, &future), model.StatusScheduled, false},
		{"no end time", reservationMonitor("a", model.StatusWaiting, nil), model.StatusWaiting, false},
		{"monitoring is skipped", reservationMonitor("a", model.StatusMonitoring, &pastBeyondTolerance), model.StatusMonitoring, false},
		{"cached waiting but live monitoring", reservationMonitor("a", model.StatusWaiting, &pastBeyondTolerance), model.StatusMonitoring, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := &fakeTransitioner{live: map[string]model.MonitorStatus{"a": tt.live}}
			pods := &fakePodDeleter{}
			result := &ReconcileResult{}

			got := r.stopAbandonedReservations(context.Background(), []*model.Monitor{tt.monitor}, tr, pods, now, result)

			if got["a"] != tt.wantStopped {
				t.Fatalf("stopped = %v, want %v", got["a"], tt.wantStopped)
			}
			if tt.wantStopped {
				if tr.live["a"] != model.StatusStopped {
					t.Errorf("live phase = %s, want stopped", tr.live["a"])
				}
				if len(pods.deleted) != 1 || pods.deleted[0] != "a" {
					t.Errorf("deleted pods = %v, want [a]", pods.deleted)
				}
				if result.AbandonedReservations != 1 {
					t.Errorf("AbandonedReservations = %d, want 1", result.AbandonedReservations)
				}
			} else {
				if len(pods.deleted) != 0 {
					t.Errorf("Pod must not be deleted, got %v", pods.deleted)
				}
				if tr.live["a"] != tt.live {
					t.Errorf("live phase changed to %s", tr.live["a"])
				}
				if result.AbandonedReservations != 0 {
					t.Errorf("AbandonedReservations = %d, want 0", result.AbandonedReservations)
				}
			}
		})
	}
}

func TestStopAbandonedReservationsMonitoringNeverTransitioned(t *testing.T) {
	now := time.Now()
	past := now.Add(-time.Hour)
	r := &Reconciler{timeout: time.Second}
	tr := &fakeTransitioner{live: map[string]model.MonitorStatus{"a": model.StatusMonitoring}}

	r.stopAbandonedReservations(context.Background(), []*model.Monitor{reservationMonitor("a", model.StatusMonitoring, &past)}, tr, &fakePodDeleter{}, now, &ReconcileResult{})

	if len(tr.calls) != 0 {
		t.Errorf("monitoring monitor must not even attempt a transition, got calls %v", tr.calls)
	}
}

func TestStopAbandonedReservationsLiveDeadlineExtended(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	cachedEnd := now.Add(-time.Hour)
	r := &Reconciler{timeout: 30 * time.Second}
	tr := &fakeTransitioner{
		live:    map[string]model.MonitorStatus{"a": model.StatusScheduled},
		liveEnd: map[string]time.Time{"a": now.Add(time.Hour)}, // extended by PATCH
	}
	pods := &fakePodDeleter{}

	got := r.stopAbandonedReservations(context.Background(), []*model.Monitor{reservationMonitor("a", model.StatusScheduled, &cachedEnd)}, tr, pods, now, &ReconcileResult{})

	if got["a"] || tr.live["a"] != model.StatusScheduled || len(pods.deleted) != 0 {
		t.Errorf("extended reservation must not be stopped: stopped=%v live=%s deleted=%v", got["a"], tr.live["a"], pods.deleted)
	}
}

// --- full ReconcileStartup tests ---

func newReconcileFixture(t *testing.T, runInformer bool) (*Reconciler, *store.Store, *fake.Clientset) {
	t.Helper()
	scheme := runtime.NewScheme()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		v1alpha1.GVR: "StreamMonitorList",
	})
	s := store.NewStore(dyn, "default")
	if runInformer {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go s.Run(ctx)
		syncCtx, syncCancel := context.WithTimeout(ctx, 5*time.Second)
		defer syncCancel()
		if !s.WaitForCacheSync(syncCtx) {
			t.Fatal("timed out waiting for cache sync")
		}
	}
	cs := fake.NewSimpleClientset()
	c := &Client{clientset: cs, namespace: "default"}
	return NewReconciler(c, s, nil, "", time.Second), s, cs
}

func addWorkerPod(t *testing.T, cs *fake.Clientset, monitorID string) {
	t.Helper()
	_, err := cs.CoreV1().Pods("default").Create(context.Background(), &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      PodNamePrefix + monitorID,
			Namespace: "default",
			Labels:    map[string]string{LabelApp: LabelAppValue, LabelMonitorID: monitorID},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("create pod: %v", err)
	}
}

func podExists(t *testing.T, cs *fake.Clientset, monitorID string) bool {
	t.Helper()
	_, err := cs.CoreV1().Pods("default").Get(context.Background(), PodNamePrefix+monitorID, metav1.GetOptions{})
	return err == nil
}

// A Pod whose live monitor is active but absent from the (stale) cached
// snapshot — e.g. just created by the schedule promoter — must be kept.
func TestReconcileStartupKeepsPodOfLiveActiveMonitorMissingFromSnapshot(t *testing.T) {
	// Informer not running: the cache snapshot is empty, as if stale.
	r, s, cs := newReconcileFixture(t, false)
	if _, err := s.Create(context.Background(), store.CreateMonitorParams{
		ID: "promoted", StreamURL: "https://www.youtube.com/watch?v=promoted", CallbackURL: "https://example.com/cb",
		Config: model.DefaultMonitorConfig(), InitialPhase: model.StatusInitializing,
	}); err != nil {
		t.Fatal(err)
	}
	addWorkerPod(t, cs, "promoted")

	result, err := r.ReconcileStartup(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !podExists(t, cs, "promoted") {
		t.Error("Pod of a live-active monitor was deleted")
	}
	if result.OrphanedPods != 0 {
		t.Errorf("OrphanedPods = %d, want 0", result.OrphanedPods)
	}
}

// A truly orphaned Pod (no StreamMonitor at all) is still deleted.
func TestReconcileStartupDeletesTrulyOrphanedPod(t *testing.T) {
	r, _, cs := newReconcileFixture(t, false)
	addWorkerPod(t, cs, "ghost")

	result, err := r.ReconcileStartup(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if podExists(t, cs, "ghost") || result.OrphanedPods != 1 {
		t.Errorf("orphan not cleaned up: exists=%v orphaned=%d", podExists(t, cs, "ghost"), result.OrphanedPods)
	}
}

// An abandoned reservation is handled exactly once: it must not also be
// counted as a missing, zombie or orphaned Pod in the same pass.
func TestReconcileStartupAbandonedReservationHandledOnce(t *testing.T) {
	r, s, cs := newReconcileFixture(t, true)
	ctx := context.Background()
	end := time.Now().Add(-time.Hour)
	cfg := model.DefaultMonitorConfig()
	cfg.ScheduledEndTime = &end
	for _, id := range []string{"gone-pod", "with-pod"} {
		if _, err := s.Create(ctx, store.CreateMonitorParams{
			ID: id, StreamURL: "https://www.youtube.com/watch?v=" + id, CallbackURL: "https://example.com/cb",
			Config: cfg, InitialPhase: model.StatusWaiting,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// "with-pod" has a Pod; "gone-pod" does not (would be "missing" otherwise).
	addWorkerPod(t, cs, "with-pod")

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		a, errA := s.GetByID(ctx, "gone-pod")
		b, errB := s.GetByID(ctx, "with-pod")
		if errA == nil && errB == nil && a.Status == model.StatusWaiting && b.Status == model.StatusWaiting {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	result, err := r.ReconcileStartup(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.AbandonedReservations != 2 {
		t.Errorf("AbandonedReservations = %d, want 2", result.AbandonedReservations)
	}
	if result.MissingPods != 0 || result.ZombiePods != 0 || result.OrphanedPods != 0 {
		t.Errorf("abandoned reservations double-handled: missing=%d zombie=%d orphaned=%d", result.MissingPods, result.ZombiePods, result.OrphanedPods)
	}
	if podExists(t, cs, "with-pod") {
		t.Error("Pod of abandoned reservation was not deleted")
	}
}

func TestStopAbandonedReservationsSkipsPromotionInFlight(t *testing.T) {
	now := time.Now()
	past := now.Add(-time.Hour)
	r := &Reconciler{timeout: time.Second}
	done := r.MarkPromoting("a")
	defer done()
	tr := &fakeTransitioner{live: map[string]model.MonitorStatus{"a": model.StatusScheduled}}
	pods := &fakePodDeleter{}

	got := r.stopAbandonedReservations(context.Background(), []*model.Monitor{reservationMonitor("a", model.StatusScheduled, &past)}, tr, pods, now, &ReconcileResult{})

	if got["a"] || len(tr.calls) != 0 || len(pods.deleted) != 0 {
		t.Errorf("promotion in flight must be skipped: stopped=%v calls=%v deleted=%v", got["a"], tr.calls, pods.deleted)
	}
}

func TestNewReconcilerCapsMissingPodGraceBelowTimeout(t *testing.T) {
	short := NewReconciler(nil, nil, nil, "", 2*time.Second)
	if short.missingPodGrace >= 2*time.Second {
		t.Fatalf("grace %v must be well below a 2s timeout", short.missingPodGrace)
	}
	def := NewReconciler(nil, nil, nil, "", 30*time.Second)
	if def.missingPodGrace != defaultMissingPodGrace {
		t.Fatalf("grace = %v, want %v", def.missingPodGrace, defaultMissingPodGrace)
	}
}

func createInitializingMonitor(t *testing.T, s *store.Store, id string) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.Create(ctx, store.CreateMonitorParams{
		ID: id, StreamURL: "https://www.youtube.com/watch?v=" + id, CallbackURL: "https://example.com/cb",
		Config: model.DefaultMonitorConfig(), InitialPhase: model.StatusInitializing,
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if m, err := s.GetByID(ctx, id); err == nil && m.Status == model.StatusInitializing {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("monitor never appeared in cache")
}

// A Pod created during the missing-Pod grace (e.g. by another replica's
// promoter or the create API) must not get its monitor marked as error.
func TestReconcileStartupMissingPodCreatedDuringGraceStaysActive(t *testing.T) {
	r, s, cs := newReconcileFixture(t, true)
	r.missingPodGrace = 300 * time.Millisecond
	r.missingPodMinAge = 0
	createInitializingMonitor(t, s, "racy")

	// The first live Pod GET reports NotFound and signals a goroutine to
	// create the Pod (not from inside the reactor, which would re-enter the
	// fake clientset). Only the post-grace re-check can then see it.
	var gets atomic.Int32
	firstGet := make(chan struct{})
	cs.PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if gets.Add(1) == 1 {
			close(firstGet)
			return true, nil, apierrors.NewNotFound(corev1.Resource("pods"), PodNamePrefix+"racy")
		}
		return false, nil, nil
	})
	go func() {
		<-firstGet
		addWorkerPod(t, cs, "racy")
	}()

	result, err := r.ReconcileStartup(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n := gets.Load(); n < 2 {
		t.Errorf("Pod GET count = %d, want the grace re-check to run (>= 2)", n)
	}
	if result.MissingPods != 0 {
		t.Errorf("MissingPods = %d, want 0", result.MissingPods)
	}
	m, err := s.GetByID(context.Background(), "racy")
	if err != nil {
		t.Fatal(err)
	}
	if m.Status != model.StatusInitializing {
		t.Errorf("status = %s, want initializing", m.Status)
	}
}

// A Pod that is still missing after the grace is flagged as before.
func TestReconcileStartupMissingPodAfterGraceMarksError(t *testing.T) {
	r, s, _ := newReconcileFixture(t, true)
	r.missingPodGrace = 50 * time.Millisecond
	r.missingPodMinAge = 0
	createInitializingMonitor(t, s, "lost")

	result, err := r.ReconcileStartup(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.MissingPods != 1 {
		t.Errorf("MissingPods = %d, want 1", result.MissingPods)
	}
	// GetByID reads the informer cache, which lags the write; poll for it.
	var got model.MonitorStatus
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if m, err := s.GetByID(context.Background(), "lost"); err == nil {
			got = m.Status
			if got == model.StatusError {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got != model.StatusError {
		t.Errorf("status = %s, want error", got)
	}
}

// A monitor that entered its phase moments ago may still be waiting for its
// Pod (slower than the grace, or created by another replica), so it must not
// be marked as error.
func TestReconcileStartupFreshPhaseMissingPodIsNotJudged(t *testing.T) {
	r, s, _ := newReconcileFixture(t, true)
	r.missingPodGrace = 10 * time.Millisecond
	createInitializingMonitor(t, s, "fresh")

	result, err := r.ReconcileStartup(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.MissingPods != 0 {
		t.Errorf("MissingPods = %d, want 0 for a monitor younger than the min age", result.MissingPods)
	}
	m, err := s.GetByID(context.Background(), "fresh")
	if err != nil {
		t.Fatal(err)
	}
	if m.Status != model.StatusInitializing {
		t.Errorf("status = %s, want initializing", m.Status)
	}
	if m.PhaseChangedAt == nil {
		t.Error("PhaseChangedAt not set by Create")
	}
}
