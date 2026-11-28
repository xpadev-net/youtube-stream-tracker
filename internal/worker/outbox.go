package worker

import (
	"time"

	"go.uber.org/zap"

	"github.com/xpadev-net/youtube-stream-tracker/internal/log"
	"github.com/xpadev-net/youtube-stream-tracker/internal/webhook"
)

// Webhook delivery policy.
//
// The first delivery of an event is synchronous (Sender.Send retries a few
// times over several seconds). If that fails the event is handed to a
// background outbox that keeps retrying with exponential backoff, in order,
// while monitoring continues. A receiver outage therefore never deletes the
// monitor; an event is only given up on after webhookRetryMaxAge.
const (
	defaultWebhookRetryBase   = 30 * time.Second
	defaultWebhookRetryMax    = 5 * time.Minute
	defaultWebhookRetryMaxAge = time.Hour
	webhookOutboxCapacity     = 200
	// webhookDrainTimeout bounds the last flush at SIGTERM. It must fit in the
	// Pod's terminationGracePeriodSeconds (60s) together with
	// shutdownAnalysisGrace and the stopped report.
	webhookDrainTimeout = 20 * time.Second
	// defaultTerminalDrainTimeout is how long a worker that reached a terminal
	// state (completed/error) keeps retrying queued events before giving up,
	// so a receiver outage shorter than this still gets stream.ended.
	defaultTerminalDrainTimeout = 10 * time.Minute
)

type outboxJob struct {
	eventType webhook.EventType
	payload   *webhook.Payload
	enqueued  time.Time
}

// enqueueWebhook adds a failed event to the outbox. It reports false when the
// outbox is full and the event was dropped.
func (w *Worker) enqueueWebhook(job *outboxJob) bool {
	w.outboxMu.Lock()
	defer w.outboxMu.Unlock()
	if len(w.outbox) >= webhookOutboxCapacity {
		w.webhookDropped++
		return false
	}
	w.outbox = append(w.outbox, job)
	if !w.outboxRunning {
		w.outboxRunning = true
		w.outboxDone = make(chan struct{})
		go w.runOutbox(w.outboxDone)
	}
	return true
}

// outboxPending reports whether earlier events are still awaiting delivery,
// in which case new events must queue behind them to keep ordering.
func (w *Worker) outboxPending() bool {
	w.outboxMu.Lock()
	defer w.outboxMu.Unlock()
	return w.outboxRunning
}

func (w *Worker) runOutbox(done chan struct{}) {
	defer close(done)
	for {
		w.outboxMu.Lock()
		if len(w.outbox) == 0 {
			w.outboxRunning = false
			w.outboxMu.Unlock()
			return
		}
		job := w.outbox[0]
		w.outboxMu.Unlock()

		ok, _ := w.deliverFromOutbox(job)

		w.outboxMu.Lock()
		w.outbox = w.outbox[1:]
		if !ok {
			w.webhookDropped++
		}
		w.outboxMu.Unlock()
	}
}

// deliverFromOutbox retries one event until it succeeds, is too old, or the
// worker is flushing at shutdown.
func (w *Worker) deliverFromOutbox(job *outboxJob) (bool, bool) {
	delay := w.webhookRetryBase
	for attempt := 1; ; attempt++ {
		flushing := false
		timer := time.NewTimer(delay)
		select {
		case <-w.outboxCtx.Done():
			timer.Stop()
			return false, false
		case <-w.outboxFlush:
			timer.Stop()
			flushing = true
		case <-timer.C:
		}

		if time.Since(job.enqueued) >= w.webhookRetryMaxAge {
			log.Error("webhook event expired before delivery; dropping",
				zap.String("event_type", string(job.eventType)),
				zap.Duration("age", time.Since(job.enqueued)),
			)
			return false, false
		}
		result := w.webhookSender.Send(w.outboxCtx, w.cfg.WebhookURL, job.payload)
		if result.Success {
			log.Info("webhook delivered after retry",
				zap.String("event_type", string(job.eventType)),
				zap.Int("outbox_attempt", attempt),
			)
			return true, false
		}
		if result.Permanent {
			log.Error("webhook rejected with non-retryable status; dropping event so later events are not blocked",
				zap.String("event_type", string(job.eventType)),
				zap.Int("status_code", result.StatusCode),
				zap.String("error", result.Error),
			)
			return false, true
		}
		if flushing || time.Since(job.enqueued) >= w.webhookRetryMaxAge {
			log.Error("giving up on webhook delivery; monitoring continues",
				zap.String("event_type", string(job.eventType)),
				zap.Int("outbox_attempts", attempt),
				zap.Duration("age", time.Since(job.enqueued)),
				zap.String("error", result.Error),
			)
			return false, false
		}
		log.Warn("webhook retry failed, will retry later",
			zap.String("event_type", string(job.eventType)),
			zap.Int("outbox_attempt", attempt),
			zap.Duration("next_delay", delay*2),
			zap.String("error", result.Error),
		)
		delay *= 2
		if delay > w.webhookRetryMax {
			delay = w.webhookRetryMax
		}
	}
}

// drainWebhooks gives queued events one last immediate delivery attempt at
// worker exit, bounded by timeout.
func (w *Worker) drainWebhooks(timeout time.Duration) {
	w.outboxMu.Lock()
	running := w.outboxRunning
	done := w.outboxDone
	w.outboxMu.Unlock()
	if !running {
		return
	}
	w.flushOnce.Do(func() { close(w.outboxFlush) })
	select {
	case <-done:
	case <-time.After(timeout):
		log.Warn("timed out flushing webhook outbox")
		w.outboxCancel()
		<-done
	}
}

// drainTerminal is called once the worker has reached a terminal state. It
// keeps the process (and the monitor's phase) alive until every queued event
// has been delivered or terminalDrainTimeout elapses, because once the
// monitor is reported completed its Pod is reclaimed. A shutdown request cuts
// the wait short and falls back to the bounded final flush.
func (w *Worker) drainTerminal() {
	w.outboxMu.Lock()
	running := w.outboxRunning
	done := w.outboxDone
	w.outboxMu.Unlock()
	if !running {
		return
	}
	log.Info("waiting for queued webhooks before finishing",
		zap.Duration("timeout", w.terminalDrainTimeout))
	timer := time.NewTimer(w.terminalDrainTimeout)
	defer timer.Stop()
	select {
	case <-done:
		return
	case <-w.shutdownCh:
		log.Warn("shutdown requested while draining webhooks")
	case <-timer.C:
		log.Error("gave up delivering queued webhooks before finishing")
	}
	w.drainWebhooks(webhookDrainTimeout)
}
