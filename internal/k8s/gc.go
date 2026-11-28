package k8s

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/xpadev-net/youtube-stream-tracker/internal/log"
	"github.com/xpadev-net/youtube-stream-tracker/internal/model"
)

// gcStore is the subset of *store.Store the TerminalCollector needs.
type gcStore interface {
	ListTerminalOlderThan(ctx context.Context, cutoff time.Time) ([]*model.Monitor, error)
	StampMissingTerminalTransitionTimes(ctx context.Context, now time.Time) (int, error)
	DeleteTerminalIfOlderThan(ctx context.Context, id string, cutoff time.Time) (bool, error)
}

// gcAttemptTimeout bounds the Kubernetes calls made for one monitor.
const gcAttemptTimeout = 30 * time.Second

// gcMaxInterval caps the time between GC passes.
const gcMaxInterval = 10 * time.Minute

// TerminalCollector deletes StreamMonitor objects that have been in a
// terminal phase (completed/stopped/error) for longer than the retention
// period, so the informer cache and List do not grow without bound. Terminal
// monitors with no status.phaseTransitionTime (written by an older gateway)
// are stamped with the current time on first sighting and collected once
// retention has elapsed from then.
type TerminalCollector struct {
	store     gcStore
	retention time.Duration
	now       func() time.Time
}

// NewTerminalCollector creates a collector. retention must be > 0.
func NewTerminalCollector(s gcStore, retention time.Duration) *TerminalCollector {
	return &TerminalCollector{store: s, retention: retention, now: time.Now}
}

// GCInterval returns the pass interval for a retention period: half the
// retention, capped at 10 minutes and floored at one second.
func GCInterval(retention time.Duration) time.Duration {
	iv := retention / 2
	if iv > gcMaxInterval {
		iv = gcMaxInterval
	}
	if iv < time.Second {
		iv = time.Second
	}
	return iv
}

// RunPeriodic runs one pass immediately and then on a ticker until ctx is
// cancelled.
func (c *TerminalCollector) RunPeriodic(ctx context.Context, interval time.Duration) {
	log.Info("starting terminal monitor GC",
		zap.Duration("interval", interval), zap.Duration("retention", c.retention))
	c.tick(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Info("terminal monitor GC stopped")
			return
		case <-ticker.C:
			c.tick(ctx)
		}
	}
}

// tick deletes every expired terminal monitor. Each delete re-checks phase and
// age on a live read and carries UID/resourceVersion preconditions.
func (c *TerminalCollector) tick(ctx context.Context) {
	now := c.now()
	if n, err := c.store.StampMissingTerminalTransitionTimes(ctx, now); err != nil {
		log.Error("terminal GC: failed to stamp legacy monitors", zap.Error(err))
	} else if n > 0 {
		log.Info("terminal GC: stamped legacy terminal monitors", zap.Int("count", n))
	}
	cutoff := now.Add(-c.retention)
	expired, err := c.store.ListTerminalOlderThan(ctx, cutoff)
	if err != nil {
		log.Error("terminal GC: failed to list monitors", zap.Error(err))
		return
	}
	deleted := 0
	for _, m := range expired {
		if ctx.Err() != nil {
			break
		}
		attemptCtx, cancel := context.WithTimeout(ctx, gcAttemptTimeout)
		ok, err := c.store.DeleteTerminalIfOlderThan(attemptCtx, m.ID, cutoff)
		cancel()
		if err != nil {
			log.Error("terminal GC: failed to delete monitor",
				zap.String("monitor_id", m.ID), zap.Error(err))
			continue
		}
		if ok {
			deleted++
		}
	}
	if deleted > 0 {
		log.Info("terminal GC: deleted expired monitors", zap.Int("count", deleted))
	}
}
