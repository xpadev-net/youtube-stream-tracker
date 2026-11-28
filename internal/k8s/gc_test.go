package k8s

import (
	"context"
	"testing"
	"time"

	"github.com/xpadev-net/youtube-stream-tracker/internal/model"
)

type fakeGCStore struct {
	mons    []*model.Monitor
	deleted []string
	stamps  int
}

func (f *fakeGCStore) StampMissingTerminalTransitionTimes(_ context.Context, _ time.Time) (int, error) {
	f.stamps++
	return 0, nil
}

func (f *fakeGCStore) ListTerminalOlderThan(_ context.Context, cutoff time.Time) ([]*model.Monitor, error) {
	var out []*model.Monitor
	for _, m := range f.mons {
		if m.PhaseChangedAt != nil && m.PhaseChangedAt.Before(cutoff) {
			out = append(out, m)
		}
	}
	return out, nil
}

func (f *fakeGCStore) DeleteTerminalIfOlderThan(_ context.Context, id string, _ time.Time) (bool, error) {
	f.deleted = append(f.deleted, id)
	return true, nil
}

func TestTerminalCollectorTick(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	ret := 24 * time.Hour
	at := func(d time.Duration) *time.Time { v := now.Add(-d); return &v }
	f := &fakeGCStore{mons: []*model.Monitor{
		{ID: "old", PhaseChangedAt: at(25 * time.Hour)},
		{ID: "boundary", PhaseChangedAt: at(24 * time.Hour)}, // exactly at cutoff: kept
		{ID: "young", PhaseChangedAt: at(time.Hour)},
		{ID: "unknown", PhaseChangedAt: nil}, // missing timestamp: kept
	}}
	c := NewTerminalCollector(f, ret)
	c.now = func() time.Time { return now }
	c.tick(context.Background())
	if len(f.deleted) != 1 || f.deleted[0] != "old" {
		t.Fatalf("deleted = %v, want [old]", f.deleted)
	}
	if f.stamps != 1 {
		t.Fatalf("stamps = %d, want 1 (stamp runs before listing)", f.stamps)
	}
}

func TestGCInterval(t *testing.T) {
	if got := GCInterval(168 * time.Hour); got != 10*time.Minute {
		t.Fatalf("got %v", got)
	}
	if got := GCInterval(time.Minute); got != 30*time.Second {
		t.Fatalf("got %v", got)
	}
	if got := GCInterval(time.Millisecond); got != time.Second {
		t.Fatalf("got %v", got)
	}
}
