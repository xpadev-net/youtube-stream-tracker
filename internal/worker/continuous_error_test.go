package worker

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/xpadev-net/youtube-stream-tracker/internal/config"
	"github.com/xpadev-net/youtube-stream-tracker/internal/webhook"
	"github.com/xpadev-net/youtube-stream-tracker/internal/ytdlp"
)

func continuousTestConfig() *config.WorkerConfig {
	return &config.WorkerConfig{
		MonitorID:                  "mon-test",
		StreamURL:                  "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		CallbackURL:                "http://example.com",
		WebhookURL:                 "http://example.com",
		WaitingModeInitialInterval: time.Millisecond,
		WaitingModeDelayedInterval: time.Millisecond,
		ManifestRefreshInterval:    time.Second,
		AnalysisInterval:           time.Second,
	}
}

// flakyWebhookSender fails the first failFirst calls, then succeeds.
type flakyWebhookSender struct {
	mu        sync.Mutex
	failFirst int
	calls     int
	delivered []webhook.EventType
}

func (f *flakyWebhookSender) Send(ctx context.Context, url string, p *webhook.Payload) *webhook.SendResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.calls <= f.failFirst {
		return &webhook.SendResult{Attempts: 4, Error: "HTTP 503"}
	}
	f.delivered = append(f.delivered, p.EventType)
	return &webhook.SendResult{Success: true, Attempts: 1}
}

func (f *flakyWebhookSender) events() []webhook.EventType {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]webhook.EventType(nil), f.delivered...)
}

func newFastRetryWorker(sender WebhookSender, cb CallbackReporter, yt YtDlpClient) *Worker {
	w := NewWorkerWithDeps(continuousTestConfig(), yt, nil, nil, sender, cb)
	w.webhookRetryBase = time.Millisecond
	w.webhookRetryMax = 2 * time.Millisecond
	w.failureBackoff = time.Millisecond
	w.failureBackoffMx = 2 * time.Millisecond
	return w
}

func TestWebhookFailureKeepsMonitoringAndRetriesInOrder(t *testing.T) {
	sender := &flakyWebhookSender{failFirst: 3}
	cb := &spyCallbackClient{}
	w := newFastRetryWorker(sender, cb, &stubYtDlpClient{})

	w.sendWebhook(context.Background(), webhook.EventStreamStarted, nil)
	// Queued behind the still-pending first event.
	w.sendWebhook(context.Background(), webhook.EventAlertBlackout, nil)

	if cb.terminateCalled {
		t.Fatalf("monitor must not be terminated on webhook failure")
	}
	if w.getState() == StateError {
		t.Fatalf("state must not become error on webhook failure")
	}

	deadline := time.Now().Add(5 * time.Second)
	for len(sender.events()) < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	got := sender.events()
	want := []webhook.EventType{webhook.EventStreamStarted, webhook.EventAlertBlackout}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("delivered = %v, want %v", got, want)
	}
}

func TestWebhookOutboxGivesUpAfterMaxAgeWithoutTerminating(t *testing.T) {
	sender := &flakyWebhookSender{failFirst: 1 << 30}
	cb := &spyCallbackClient{}
	w := newFastRetryWorker(sender, cb, &stubYtDlpClient{})
	w.webhookRetryMaxAge = 20 * time.Millisecond

	w.sendWebhook(context.Background(), webhook.EventStreamStarted, nil)
	w.drainWebhooks(5 * time.Second)

	w.outboxMu.Lock()
	dropped := w.webhookDropped
	w.outboxMu.Unlock()
	if dropped != 1 {
		t.Fatalf("dropped = %d, want 1", dropped)
	}
	if cb.terminateCalled || w.getState() == StateError {
		t.Fatalf("webhook failure must not end the monitor")
	}
}

func TestWebhookOutboxFlushAtShutdownDoesNotBlock(t *testing.T) {
	sender := &flakyWebhookSender{failFirst: 1 << 30}
	w := newFastRetryWorker(sender, &spyCallbackClient{}, &stubYtDlpClient{})
	w.webhookRetryBase = time.Hour // would block forever without flush

	w.sendWebhook(context.Background(), webhook.EventStreamStarted, nil)
	start := time.Now()
	w.drainWebhooks(5 * time.Second)
	if time.Since(start) > 2*time.Second {
		t.Fatalf("drain took too long: %v", time.Since(start))
	}
}

type scriptedYtDlp struct {
	mu          sync.Mutex
	liveErrs    []error // returned in order; after exhaustion IsStreamLive reports live
	manifestErr []error
	liveCalls   int
}

func (s *scriptedYtDlp) IsStreamLive(ctx context.Context, u string) (bool, *ytdlp.StreamInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.liveCalls++
	if len(s.liveErrs) > 0 {
		err := s.liveErrs[0]
		if len(s.liveErrs) > 1 {
			s.liveErrs = s.liveErrs[1:]
		}
		if err != nil {
			return false, nil, err
		}
	}
	return true, &ytdlp.StreamInfo{Title: "t"}, nil
}

func (s *scriptedYtDlp) GetManifestURL(ctx context.Context, u string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.manifestErr) > 0 {
		err := s.manifestErr[0]
		s.manifestErr = s.manifestErr[1:]
		return "", err
	}
	return "https://example.com/m.m3u8", nil
}

var errPermanent = fmt.Errorf("yt-dlp failed: %w: Video unavailable", ytdlp.ErrPermanent)

var errInvalidURL = fmt.Errorf("yt-dlp failed: %w: %w: unsupported url", ytdlp.ErrInvalidURL, ytdlp.ErrPermanent)

// Private/unavailable errors end the monitor only after the permanent window.
func TestWaitingModePermanentErrorEndsInErrorAfterWindow(t *testing.T) {
	yt := &scriptedYtDlp{liveErrs: []error{errPermanent}}
	w := newFastRetryWorker(&captureWebhookSender{}, &spyCallbackClient{}, yt)
	w.permanentWindow = 40 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	err := w.waitingMode(ctx)
	if err == nil || !errors.Is(err, ytdlp.ErrPermanent) {
		t.Fatalf("err = %v, want permanent error", err)
	}
	if time.Since(start) < 40*time.Millisecond {
		t.Fatalf("gave up after %v, before the permanent window", time.Since(start))
	}
	if yt.liveCalls <= invalidURLFailureThreshold {
		t.Fatalf("calls = %d, want more than the count threshold", yt.liveCalls)
	}
}

// A reserved stream that stays private until its start must not error early,
// even beyond the generic failure window, and recovers once it is public.
func TestWaitingModeReservedPrivateSurvivesUntilStart(t *testing.T) {
	// 25 consecutive private errors, then live.
	errs := make([]error, 0, 26)
	for i := 0; i < 25; i++ {
		errs = append(errs, errPermanent)
	}
	errs = append(errs, nil)
	yt := &scriptedYtDlp{liveErrs: errs}
	w := newFastRetryWorker(&captureWebhookSender{}, &spyCallbackClient{}, yt)
	start := time.Now().Add(10 * time.Minute)
	w.cfg.ScheduledStartTime = &start
	w.cfg.DelayThreshold = time.Minute
	w.permanentWindow = time.Millisecond
	w.failureWindow = time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := w.waitingMode(ctx); err != nil {
		t.Fatalf("waitingMode: %v", err)
	}
	if w.getState() != StateMonitoring {
		t.Fatalf("state = %v, want monitoring", w.getState())
	}
}

// A long private-video wait must not age the generic failure window: the first
// transient error afterwards must not end the monitor.
func TestFailureTrackerPermanentWaitDoesNotAgeTransientWindow(t *testing.T) {
	var f failureTracker
	until := func(time.Time) time.Time { return time.Now().Add(time.Hour) }
	window := 20 * time.Millisecond
	for i := 0; i < 3; i++ {
		if _, err := f.record(errPermanent, window, time.Millisecond, time.Millisecond, until); err != nil {
			t.Fatalf("permanent: %v", err)
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := f.record(errors.New("network timeout"), window, time.Millisecond, time.Millisecond, until); err != nil {
		t.Fatalf("first transient error after long permanent wait ended monitor: %v", err)
	}
}

// Alternating permanent and transient errors must still hit a bounded budget.
func TestFailureTrackerAlternatingErrorsAreBounded(t *testing.T) {
	var f failureTracker
	until := func(since time.Time) time.Time { return since.Add(30 * time.Millisecond) }
	deadline := time.Now().Add(2 * time.Second)
	for i := 0; time.Now().Before(deadline); i++ {
		err := errors.New("network timeout")
		if i%2 == 0 {
			err = errPermanent
		}
		if _, ferr := f.record(err, time.Hour, time.Millisecond, time.Millisecond, until); ferr != nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("alternating errors never gave up")
}

// Once start + tolerance has passed, a still-private stream ends in error.
func TestWaitingModeReservedPrivateErrorsAfterTolerance(t *testing.T) {
	yt := &scriptedYtDlp{liveErrs: []error{errPermanent}}
	w := newFastRetryWorker(&captureWebhookSender{}, &spyCallbackClient{}, yt)
	start := time.Now().Add(30 * time.Millisecond)
	w.cfg.ScheduledStartTime = &start
	w.cfg.DelayThreshold = 20 * time.Millisecond
	w.permanentWindow = time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := w.waitingMode(ctx); err == nil || !errors.Is(err, ytdlp.ErrPermanent) {
		t.Fatalf("err = %v, want permanent error", err)
	}
	if time.Now().Before(start.Add(20 * time.Millisecond)) {
		t.Fatalf("gave up before scheduled start + tolerance")
	}
}

// Invalid-URL errors keep the fast count-based give-up.
func TestWaitingModeInvalidURLEndsInErrorQuickly(t *testing.T) {
	yt := &scriptedYtDlp{liveErrs: []error{errInvalidURL}}
	w := newFastRetryWorker(&captureWebhookSender{}, &spyCallbackClient{}, yt)
	start := time.Now().Add(time.Hour)
	w.cfg.ScheduledStartTime = &start

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := w.waitingMode(ctx)
	if err == nil || !ytdlp.IsInvalidURLError(err) {
		t.Fatalf("err = %v, want invalid URL error", err)
	}
	if yt.liveCalls != invalidURLFailureThreshold {
		t.Fatalf("calls = %d, want %d", yt.liveCalls, invalidURLFailureThreshold)
	}
}

func TestWaitingModeTransientErrorsRecover(t *testing.T) {
	transient := errors.New("network timeout")
	yt := &scriptedYtDlp{liveErrs: []error{transient, transient, errPermanent, transient, nil}}
	w := newFastRetryWorker(&captureWebhookSender{}, &spyCallbackClient{}, yt)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := w.waitingMode(ctx); err != nil {
		t.Fatalf("waitingMode: %v", err)
	}
	if w.getState() != StateMonitoring {
		t.Fatalf("state = %v, want monitoring", w.getState())
	}
}

func TestWaitingModeGivesUpAfterFailureWindow(t *testing.T) {
	yt := &scriptedYtDlp{liveErrs: []error{errors.New("network down")}}
	w := newFastRetryWorker(&captureWebhookSender{}, &spyCallbackClient{}, yt)
	w.failureWindow = 30 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := w.waitingMode(ctx)
	if err == nil {
		t.Fatalf("expected error after failure window")
	}
}

func TestMonitoringModeRetriesManifestURL(t *testing.T) {
	yt := &scriptedYtDlp{manifestErr: []error{errors.New("x"), errors.New("y")}}
	w := newFastRetryWorker(&captureWebhookSender{}, &spyCallbackClient{}, yt)

	url, err := w.getInitialManifestURL(context.Background())
	if err != nil || url == "" {
		t.Fatalf("url=%q err=%v, want success after retries", url, err)
	}
}

func TestMonitoringModeManifestPermanentErrorFails(t *testing.T) {
	yt := &scriptedYtDlp{manifestErr: []error{errInvalidURL, errInvalidURL, errInvalidURL}}
	w := newFastRetryWorker(&captureWebhookSender{}, &spyCallbackClient{}, yt)

	if _, err := w.getInitialManifestURL(context.Background()); err == nil {
		t.Fatalf("expected error for permanent failures")
	}
}

func TestTransitionToErrorSendsMonitorError(t *testing.T) {
	sender := &captureWebhookSender{}
	w := newFastRetryWorker(sender, &spyCallbackClient{}, &stubYtDlpClient{})

	w.transitionToError(context.Background(), "video unavailable")

	if w.getState() != StateError {
		t.Fatalf("state = %v, want error", w.getState())
	}
	if len(sender.calls) != 1 || sender.calls[0].EventType != webhook.EventMonitorError {
		t.Fatalf("expected one monitor.error webhook, got %v", sender.calls)
	}
	if sender.calls[0].Data["reason"] != "video unavailable" {
		t.Fatalf("reason = %v", sender.calls[0].Data["reason"])
	}
}

func TestSegmentErrorRechecksLiveAfterAlert(t *testing.T) {
	sender := &captureWebhookSender{}
	yt := &stubYtDlpClient{isLive: true}
	w := newFastRetryWorker(sender, &spyCallbackClient{}, yt)
	past := time.Now().Add(-2 * time.Minute)
	w.segmentErrorStart = &past

	// First evaluation sends the alert and keeps going.
	if done := w.handleSegmentError(context.Background(), errors.New("boom")); done {
		t.Fatalf("should not finish while stream is live")
	}
	if len(sender.calls) != 1 || sender.calls[0].EventType != webhook.EventAlertSegmentError {
		t.Fatalf("expected one segment_error alert, got %v", sender.calls)
	}

	// Not yet due for re-check.
	if done := w.handleSegmentError(context.Background(), errors.New("boom")); done || len(sender.calls) != 1 {
		t.Fatalf("unexpected action before recheck interval")
	}

	// Stream ended while errors persisted: the re-check completes the monitor.
	yt.isLive = false
	w.mu.Lock()
	w.segmentErrorChecked = time.Now().Add(-segmentErrorRecheckInterval - time.Second)
	w.mu.Unlock()
	if done := w.handleSegmentError(context.Background(), errors.New("boom")); !done {
		t.Fatalf("expected completion once stream is no longer live")
	}
	if w.getState() != StateCompleted {
		t.Fatalf("state = %v, want completed", w.getState())
	}
}

func TestSegmentErrorPermanentLookupEndsInError(t *testing.T) {
	yt := &stubYtDlpClient{err: errPermanent}
	w := newFastRetryWorker(&captureWebhookSender{}, &spyCallbackClient{}, yt)
	past := time.Now().Add(-2 * time.Minute)
	w.segmentErrorStart = &past

	if done := w.handleSegmentError(context.Background(), errors.New("boom")); !done {
		t.Fatalf("expected handler to end the monitor")
	}
	if w.getState() != StateError || w.takeFatalErr() == nil {
		t.Fatalf("expected error state with fatal error")
	}
}

// A failed liveness check before the first alert must not swallow the alert.
func TestSegmentErrorAlertSurvivesFailedLivenessCheck(t *testing.T) {
	sender := &captureWebhookSender{}
	yt := &stubYtDlpClient{err: errors.New("network")}
	w := newFastRetryWorker(sender, &spyCallbackClient{}, yt)
	past := time.Now().Add(-2 * time.Minute)
	w.segmentErrorStart = &past

	if done := w.handleSegmentError(context.Background(), errors.New("boom")); done {
		t.Fatalf("must not finish on a failed liveness check")
	}
	if len(sender.calls) != 0 {
		t.Fatalf("no alert expected yet")
	}

	yt.err = nil
	yt.isLive = true
	w.mu.Lock()
	w.segmentErrorChecked = time.Now().Add(-segmentAlertRetryInterval - time.Second)
	w.mu.Unlock()
	w.handleSegmentError(context.Background(), errors.New("boom"))
	if len(sender.calls) != 1 || sender.calls[0].EventType != webhook.EventAlertSegmentError {
		t.Fatalf("expected segment_error alert after liveness recovered, got %v", sender.calls)
	}
}

func TestWebhookOutboxDropsExpiredEventsWithoutSending(t *testing.T) {
	sender := &flakyWebhookSender{failFirst: 1}
	w := newFastRetryWorker(sender, &spyCallbackClient{}, &stubYtDlpClient{})
	w.webhookRetryMaxAge = time.Millisecond

	w.sendWebhook(context.Background(), webhook.EventStreamStarted, nil) // fails, queued
	time.Sleep(5 * time.Millisecond)
	w.drainWebhooks(5 * time.Second)

	if got := sender.events(); len(got) != 0 {
		t.Fatalf("expired event must not be delivered, got %v", got)
	}
}
