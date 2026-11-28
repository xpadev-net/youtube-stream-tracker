package worker

import (
	"context"
	"fmt"
	"time"

	"github.com/xpadev-net/youtube-stream-tracker/internal/ytdlp"
	"go.uber.org/zap"

	"github.com/xpadev-net/youtube-stream-tracker/internal/log"
)

// Continuous-failure policy for yt-dlp lookups (waiting mode and the initial
// manifest fetch): retry with exponential backoff, and end the monitor in the
// error state if failures are permanent or never stop.
const (
	defaultFailureWindow     = 30 * time.Minute
	defaultFailureBackoff    = 5 * time.Second
	defaultFailureBackoffMax = 2 * time.Minute

	// invalidURLFailureThreshold is how many consecutive "invalid URL" errors
	// are required before giving up, to tolerate a one-off misclassification.
	invalidURLFailureThreshold = 3

	// defaultPermanentWindow is how long permanent-looking errors
	// (private/unavailable video) are tolerated when no reservation applies.
	// A reserved stream is often private until it goes live, so with a
	// scheduled start the window extends to start + tolerance instead.
	defaultPermanentWindow = 5 * time.Minute

	// segmentErrorRecheckInterval is how often liveness is re-checked while
	// segment errors persist after the alert was sent.
	segmentErrorRecheckInterval = 5 * time.Minute

	// segmentAlertRetryInterval is how soon a failed liveness check is retried
	// while the segment-error alert has not been sent yet.
	segmentAlertRetryInterval = 30 * time.Second
)

// failureTracker counts consecutive failures of one operation.
type failureTracker struct {
	count          int
	invalidURL     int
	transientSince time.Time // start of the current run of non-permanent failures
	permanentSince time.Time
}

func (f *failureTracker) reset() { *f = failureTracker{} }

// record notes a failure and returns how long to wait before retrying, or a
// non-nil error when the monitor should give up.
//
// Invalid-URL errors give up after invalidURLFailureThreshold consecutive hits.
// Other permanent errors (private/unavailable) give up only once permanentUntil
// (given the time of the first consecutive permanent error) has passed; they
// are exempt from the generic failure window so reserved monitors survive
// until their scheduled start.
func (f *failureTracker) record(err error, window, base, maxWait time.Duration, permanentUntil func(since time.Time) time.Time) (time.Duration, error) {
	now := time.Now()
	f.count++
	permanent := ytdlp.IsPermanentError(err)
	if ytdlp.IsInvalidURLError(err) {
		f.invalidURL++
		if f.invalidURL >= invalidURLFailureThreshold {
			return 0, fmt.Errorf("stream url is invalid: %w", err)
		}
	} else {
		f.invalidURL = 0
	}
	if permanent {
		// The exempt private/unavailable wait must not age the generic window.
		f.transientSince = time.Time{}
		if f.permanentSince.IsZero() {
			f.permanentSince = now
		}
		if !now.Before(permanentUntil(f.permanentSince)) {
			return 0, fmt.Errorf("stream is unavailable: %w", err)
		}
	} else {
		f.permanentSince = time.Time{}
		if f.transientSince.IsZero() {
			f.transientSince = now
		}
	}
	if !permanent && time.Since(f.transientSince) >= window {
		return 0, fmt.Errorf("giving up after %d consecutive failures over %s: %w",
			f.count, time.Since(f.transientSince).Round(time.Second), err)
	}
	wait := base
	for i := 1; i < f.count && wait < maxWait; i++ {
		wait *= 2
	}
	if wait > maxWait {
		wait = maxWait
	}
	return wait, nil
}

// permanentGiveUpAt returns when permanent (private/unavailable) errors that
// started at since should end the monitor: the later of since+permanentWindow
// and, for a reservation, scheduled start + tolerance.
func (w *Worker) permanentGiveUpAt(since time.Time) time.Time {
	at := since.Add(w.permanentWindow)
	if w.cfg.ScheduledStartTime != nil {
		if d := w.cfg.ScheduledStartTime.Add(w.cfg.DelayThreshold); d.After(at) {
			at = d
		}
	}
	return at
}

// getInitialManifestURL fetches the manifest URL, retrying transient failures
// with backoff. It returns "" with a nil error if shutdown was requested.
func (w *Worker) getInitialManifestURL(ctx context.Context) (string, error) {
	var failures failureTracker
	for {
		url, err := w.ytdlpClient.GetManifestURL(ctx, w.cfg.StreamURL)
		if err == nil {
			return url, nil
		}
		if ctx.Err() != nil || w.isShutdownRequested() {
			return "", nil
		}
		wait, fatal := failures.record(err, w.failureWindow, w.failureBackoff, w.failureBackoffMx, w.permanentGiveUpAt)
		if fatal != nil {
			return "", fatal
		}
		log.Warn("failed to get manifest URL, retrying",
			zap.Int("consecutive_failures", failures.count),
			zap.Duration("retry_in", wait),
			zap.Error(err),
		)
		timer := time.NewTimer(wait)
		select {
		case <-w.shutdownCh:
			timer.Stop()
			return "", nil
		case <-ctx.Done():
			timer.Stop()
			return "", nil
		case <-timer.C:
		}
	}
}
