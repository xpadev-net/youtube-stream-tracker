package k8s

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/xpadev-net/youtube-stream-tracker/internal/model"
)

type fakeScheduleStore struct {
	mu     sync.Mutex
	phases map[string]model.MonitorStatus
	mons   map[string]*model.Monitor
	live   map[string]*model.Monitor // optional: differs from mons to simulate a stale cache
}

func newFakeScheduleStore(ms ...*model.Monitor) *fakeScheduleStore {
	s := &fakeScheduleStore{phases: map[string]model.MonitorStatus{}, mons: map[string]*model.Monitor{}, live: map[string]*model.Monitor{}}
	for _, m := range ms {
		s.phases[m.ID] = m.Status
		s.mons[m.ID] = m
	}
	return s
}

func (s *fakeScheduleStore) ListScheduled(context.Context) ([]*model.Monitor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*model.Monitor
	for id, m := range s.mons {
		if s.phases[id] == model.StatusScheduled {
			out = append(out, m)
		}
	}
	return out, nil
}

func (s *fakeScheduleStore) UpdateStatusWithCondition(_ context.Context, id string, cur, next model.MonitorStatus) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.phases[id] != cur {
		return false, nil
	}
	s.phases[id] = next
	return true, nil
}

func (s *fakeScheduleStore) TransitionStatus(ctx context.Context, id string, cur, next model.MonitorStatus) (*model.Monitor, bool, error) {
	ok, err := s.UpdateStatusWithCondition(ctx, id, cur, next)
	if err != nil || !ok {
		return nil, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if live, has := s.live[id]; has {
		return live, true, nil
	}
	return s.mons[id], true, nil
}

func (f *fakePodCreator) MarkPromoting(string) func() { return func() {} }

type fakePodCreator struct {
	created []string
	err     error
}

func (f *fakePodCreator) CreateMonitorPod(_ context.Context, m *model.Monitor, _, _, _, _, _ string) error {
	f.created = append(f.created, m.ID)
	return f.err
}

func reservation(id string, start *time.Time) *model.Monitor {
	return &model.Monitor{ID: id, Status: model.StatusScheduled, Config: model.MonitorConfig{ScheduledStartTime: start}}
}

func newTestPromoter(s scheduleStore, p podCreator, now time.Time) *SchedulePromoter {
	sp := NewSchedulePromoter(s, p, 10*time.Minute, "k", "w", "sec", "ik", "sk")
	sp.now = func() time.Time { return now }
	return sp
}

func TestTickPromotesOnlyWithinLeadTime(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	far := now.Add(time.Hour)
	near := now.Add(5 * time.Minute)
	past := now.Add(-time.Minute)
	boundary := now.Add(10 * time.Minute)

	st := newFakeScheduleStore(
		reservation("far", &far),
		reservation("near", &near),
		reservation("past", &past),
		reservation("boundary", &boundary),
		reservation("nostart", nil),
	)
	pc := &fakePodCreator{}
	sp := newTestPromoter(st, pc, now)

	sp.tick(context.Background())

	want := map[string]model.MonitorStatus{
		"far": model.StatusScheduled, "near": model.StatusInitializing, "past": model.StatusInitializing,
		"boundary": model.StatusInitializing, "nostart": model.StatusScheduled,
	}
	for id, w := range want {
		if st.phases[id] != w {
			t.Errorf("phase[%s] = %s, want %s", id, st.phases[id], w)
		}
	}
	if len(pc.created) != 3 {
		t.Errorf("pods created = %v, want 3 (near, past, boundary)", pc.created)
	}
}

func TestTickPromotesExactlyOnce(t *testing.T) {
	now := time.Now()
	near := now.Add(time.Minute)
	st := newFakeScheduleStore(reservation("m1", &near))
	pc := &fakePodCreator{}
	sp := newTestPromoter(st, pc, now)

	sp.tick(context.Background())
	sp.tick(context.Background())

	if len(pc.created) != 1 {
		t.Fatalf("pods created = %v, want exactly 1", pc.created)
	}
}

func TestTickLostRaceCreatesNoPod(t *testing.T) {
	now := time.Now()
	near := now.Add(time.Minute)
	m := reservation("m1", &near)
	st := newFakeScheduleStore(m)
	// ListScheduled sees it as scheduled, but another replica promotes it first.
	racy := &racyStore{fakeScheduleStore: st}
	pc := &fakePodCreator{}
	newTestPromoter(racy, pc, now).tick(context.Background())

	if len(pc.created) != 0 {
		t.Fatalf("pods created = %v, want none when the transition was lost", pc.created)
	}
}

type racyStore struct{ *fakeScheduleStore }

func (r *racyStore) UpdateStatusWithCondition(ctx context.Context, id string, cur, next model.MonitorStatus) (bool, error) {
	r.fakeScheduleStore.mu.Lock()
	r.fakeScheduleStore.phases[id] = model.StatusInitializing
	r.fakeScheduleStore.mu.Unlock()
	return r.fakeScheduleStore.UpdateStatusWithCondition(ctx, id, cur, next)
}

func TestTickPodCreationFailureRevertsAndRetries(t *testing.T) {
	now := time.Now()
	near := now.Add(time.Minute)
	st := newFakeScheduleStore(reservation("a", &near), reservation("b", &near))
	pc := &fakePodCreator{err: errors.New("boom")}
	sp := newTestPromoter(st, pc, now)
	sp.tick(context.Background())

	if len(pc.created) != 2 {
		t.Fatalf("pod creation attempts = %v, want 2 (one failure must not stop the other)", pc.created)
	}
	for _, id := range []string{"a", "b"} {
		if st.phases[id] != model.StatusScheduled {
			t.Fatalf("phase[%s] = %s, want scheduled after failed pod creation", id, st.phases[id])
		}
	}

	// Failure clears: the next tick promotes both.
	pc.err = nil
	pc.created = nil
	sp.tick(context.Background())
	if len(pc.created) != 2 {
		t.Fatalf("pods created on retry = %v, want 2", pc.created)
	}
	for _, id := range []string{"a", "b"} {
		if st.phases[id] != model.StatusInitializing {
			t.Fatalf("phase[%s] = %s, want initializing after retry", id, st.phases[id])
		}
	}
}

func TestTickUsesLiveSpecAndRechecksEligibility(t *testing.T) {
	now := time.Now()
	near := now.Add(time.Minute)
	postponed := now.Add(2 * time.Hour)
	st := newFakeScheduleStore(reservation("m1", &near))
	// The API postponed the reservation after the cache snapshot.
	st.live["m1"] = reservation("m1", &postponed)
	pc := &fakePodCreator{}
	newTestPromoter(st, pc, now).tick(context.Background())

	if len(pc.created) != 0 {
		t.Fatalf("pods created = %v, want none for a postponed reservation", pc.created)
	}
	if st.phases["m1"] != model.StatusScheduled {
		t.Fatalf("phase = %s, want scheduled after revert", st.phases["m1"])
	}
}

func (r *racyStore) TransitionStatus(ctx context.Context, id string, cur, next model.MonitorStatus) (*model.Monitor, bool, error) {
	r.fakeScheduleStore.mu.Lock()
	r.fakeScheduleStore.phases[id] = model.StatusInitializing
	r.fakeScheduleStore.mu.Unlock()
	return r.fakeScheduleStore.TransitionStatus(ctx, id, cur, next)
}

// markingStore asserts the monitor is marked as promoting while the phase
// changes, and the mark is cleared after the tick.
type markingStore struct {
	*fakeScheduleStore
	r *Reconciler
	t *testing.T
}

func (m *markingStore) TransitionStatus(ctx context.Context, id string, cur, next model.MonitorStatus) (*model.Monitor, bool, error) {
	if _, ok := m.r.promoting.Load(id); !ok {
		m.t.Errorf("monitor %s not marked as promoting during phase transition", id)
	}
	return m.fakeScheduleStore.TransitionStatus(ctx, id, cur, next)
}

func TestTickMarksPromotingAroundTransition(t *testing.T) {
	now := time.Now()
	near := now.Add(time.Minute)
	r := &Reconciler{}
	st := &markingStore{fakeScheduleStore: newFakeScheduleStore(reservation("m1", &near)), r: r, t: t}
	pc := &reconcilerPodCreator{Reconciler: r}
	newTestPromoter(st, pc, now).tick(context.Background())

	if _, ok := r.promoting.Load("m1"); ok {
		t.Fatal("promoting mark not cleared after tick")
	}
	if len(pc.created) != 1 {
		t.Fatalf("pods created = %v, want 1", pc.created)
	}
}

// reconcilerPodCreator uses the real Reconciler.MarkPromoting but fakes Pod creation.
type reconcilerPodCreator struct {
	*Reconciler
	created []string
}

func (p *reconcilerPodCreator) CreateMonitorPod(_ context.Context, m *model.Monitor, _, _, _, _, _ string) error {
	if _, ok := p.promoting.Load(m.ID); !ok {
		panic("mark cleared before Pod creation finished")
	}
	p.created = append(p.created, m.ID)
	return nil
}
