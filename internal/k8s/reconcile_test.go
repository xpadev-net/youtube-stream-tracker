package k8s

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/xpadev-net/youtube-stream-tracker/internal/model"
)

// fakeTransitioner simulates the live phase of each monitor, independent of
// the (possibly stale) phase carried by the cached *model.Monitor.
type fakeTransitioner struct {
	mu    sync.Mutex
	live  map[string]model.MonitorStatus
	calls []string
}

func (f *fakeTransitioner) UpdateStatusWithCondition(_ context.Context, id string, current, next model.MonitorStatus) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, id)
	if f.live[id] != current {
		return false, nil
	}
	f.live[id] = next
	return true, nil
}

type fakePodDeleter struct {
	deleted []string
}

func (f *fakePodDeleter) DeleteWorkerPod(_ context.Context, id string) error {
	f.deleted = append(f.deleted, id)
	return nil
}

func reservation(id string, status model.MonitorStatus, end *time.Time) *model.Monitor {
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
		{"scheduled past end", reservation("a", model.StatusScheduled, &pastBeyondTolerance), model.StatusScheduled, true},
		{"initializing past end", reservation("a", model.StatusInitializing, &pastBeyondTolerance), model.StatusInitializing, true},
		{"waiting past end", reservation("a", model.StatusWaiting, &pastBeyondTolerance), model.StatusWaiting, true},
		{"within tolerance", reservation("a", model.StatusScheduled, &pastWithinTolerance), model.StatusScheduled, false},
		{"end in future", reservation("a", model.StatusScheduled, &future), model.StatusScheduled, false},
		{"no end time", reservation("a", model.StatusWaiting, nil), model.StatusWaiting, false},
		{"monitoring is skipped", reservation("a", model.StatusMonitoring, &pastBeyondTolerance), model.StatusMonitoring, false},
		{"cached waiting but live monitoring", reservation("a", model.StatusWaiting, &pastBeyondTolerance), model.StatusMonitoring, false},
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

	r.stopAbandonedReservations(context.Background(), []*model.Monitor{reservation("a", model.StatusMonitoring, &past)}, tr, &fakePodDeleter{}, now, &ReconcileResult{})

	if len(tr.calls) != 0 {
		t.Errorf("monitoring monitor must not even attempt a transition, got calls %v", tr.calls)
	}
}
