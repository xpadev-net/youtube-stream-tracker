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

	// permanentFailureThreshold is how many consecutive permanent-looking
	// errors (deleted/private video) are required before giving up, to
	// tolerate a one-off misclassification.
	permanentFailureThreshold = 3

	// segmentErrorRecheckInterval is how often liveness is re-checked while
	// segment errors persist after the alert was sent.
	segmentErrorRecheckInterval = 5 * time.Minute

	// segmentAlertRetryInterval is how soon a failed liveness check is retried
	// while the segment-error alert has not been sent yet.
	segmentAlertRetryInterval = 30 * time.Second
)

// failureTracker counts consecutive failures of one operation.
type failureTracker struct {
	count     int
	permanent int
	since     time.Time
}

func (f *failureTracker) reset() { *f = failureTracker{} }

// record notes a failure and returns how long to wait before retrying, or a
// non-nil error when the monitor should give up.
func (f *failureTracker) record(err error, window, base, maxWait time.Duration) (time.Duration, error) {
	if f.count == 0 {
		f.since = time.Now()
	}
	f.count++
	if ytdlp.IsPermanentError(err) {
		f.permanent++
		if f.permanent >= permanentFailureThreshold {
			return 0, fmt.Errorf("stream is unavailable: %w", err)
		}
	} else {
		f.permanent = 0
	}
	if time.Since(f.since) >= window {
		return 0, fmt.Errorf("giving up after %d consecutive failures over %s: %w",
			f.count, time.Since(f.since).Round(time.Second), err)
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
		wait, fatal := failures.record(err, w.failureWindow, w.failureBackoff, w.failureBackoffMx)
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
