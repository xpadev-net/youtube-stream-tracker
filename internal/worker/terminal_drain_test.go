package worker

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/xpadev-net/youtube-stream-tracker/internal/ffmpeg"
	"github.com/xpadev-net/youtube-stream-tracker/internal/manifest"
	"github.com/xpadev-net/youtube-stream-tracker/internal/model"
	"github.com/xpadev-net/youtube-stream-tracker/internal/webhook"
)

// A receiver outage that ends before the drain limit must not lose
// stream.ended: the worker waits for the outbox before finishing.
func TestTerminalDrainDeliversEndedAfterReceiverRecovers(t *testing.T) {
	sender := &flakyWebhookSender{failFirst: 3}
	w := newFastRetryWorker(sender, &spyCallbackClient{}, &stubYtDlpClient{})

	w.sendWebhook(context.Background(), webhook.EventStreamEnded, map[string]interface{}{"reason": "stream_no_longer_live"})
	w.setState(StateCompleted)
	w.drainTerminal()

	got := sender.events()
	if len(got) != 1 || got[0] != webhook.EventStreamEnded {
		t.Fatalf("delivered = %v, want [stream.ended]", got)
	}
}

func TestTerminalDrainGivesUpAfterTimeout(t *testing.T) {
	sender := &flakyWebhookSender{failFirst: 1 << 30}
	w := newFastRetryWorker(sender, &spyCallbackClient{}, &stubYtDlpClient{})
	w.webhookRetryBase = 5 * time.Millisecond
	w.terminalDrainTimeout = 50 * time.Millisecond

	w.sendWebhook(context.Background(), webhook.EventStreamEnded, nil)
	start := time.Now()
	w.drainTerminal()
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("drainTerminal took %v", d)
	}
	if len(sender.events()) != 0 {
		t.Fatalf("nothing should have been delivered")
	}
}

func TestTerminalDrainStopsOnShutdown(t *testing.T) {
	sender := &flakyWebhookSender{failFirst: 1 << 30}
	w := newFastRetryWorker(sender, &spyCallbackClient{}, &stubYtDlpClient{})
	w.webhookRetryBase = time.Hour
	w.terminalDrainTimeout = time.Hour

	w.sendWebhook(context.Background(), webhook.EventStreamEnded, nil)
	go func() {
		time.Sleep(20 * time.Millisecond)
		w.requestShutdown()
	}()
	start := time.Now()
	w.drainTerminal()
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("drainTerminal ignored shutdown: %v", d)
	}
}

// permanentHeadSender rejects the first event permanently from the outbox.
type permanentHeadSender struct {
	mu        sync.Mutex
	delivered []webhook.EventType
	calls     map[webhook.EventType]int
}

func (s *permanentHeadSender) Send(ctx context.Context, url string, p *webhook.Payload) *webhook.SendResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.calls == nil {
		s.calls = map[webhook.EventType]int{}
	}
	s.calls[p.EventType]++
	if p.EventType == webhook.EventStreamStarted {
		if s.calls[p.EventType] == 1 {
			return &webhook.SendResult{Attempts: 4, Error: "HTTP 503", StatusCode: 503}
		}
		return &webhook.SendResult{Attempts: 1, Error: "HTTP 410", StatusCode: 410, Permanent: true}
	}
	s.delivered = append(s.delivered, p.EventType)
	return &webhook.SendResult{Success: true, Attempts: 1}
}

func TestOutboxDropsPermanentRejectionWithoutBlockingLaterEvents(t *testing.T) {
	sender := &permanentHeadSender{}
	w := newFastRetryWorker(sender, &spyCallbackClient{}, &stubYtDlpClient{})
	w.webhookRetryMaxAge = time.Hour

	w.sendWebhook(context.Background(), webhook.EventStreamStarted, nil) // queued (503)
	w.sendWebhook(context.Background(), webhook.EventStreamEnded, nil)   // queued behind
	w.terminalDrainTimeout = 5 * time.Second
	w.drainTerminal()

	sender.mu.Lock()
	defer sender.mu.Unlock()
	if len(sender.delivered) != 1 || sender.delivered[0] != webhook.EventStreamEnded {
		t.Fatalf("delivered = %v, want [stream.ended]", sender.delivered)
	}
	if sender.calls[webhook.EventStreamStarted] != 2 {
		t.Fatalf("permanent head retried %d times, want exactly 1 outbox attempt", sender.calls[webhook.EventStreamStarted]-1)
	}
}

// Events raised while shutting down (ctx cancelled) must reach the outbox and
// be flushed instead of being lost.
func TestWebhookDuringShutdownIsQueuedAndFlushed(t *testing.T) {
	sender := &flakyWebhookSender{}
	w := newFastRetryWorker(sender, &spyCallbackClient{}, &stubYtDlpClient{})
	w.webhookRetryBase = time.Hour

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w.sendWebhook(ctx, webhook.EventAlertBlackout, nil)
	w.drainWebhooks(5 * time.Second)

	got := sender.events()
	if len(got) != 1 || got[0] != webhook.EventAlertBlackout {
		t.Fatalf("delivered = %v, want [alert.blackout]", got)
	}
}

type hangingAnalyzer struct{ stubAnalyzer }

func (hangingAnalyzer) AnalyzeSegment(ctx context.Context, p string) (*ffmpeg.AnalysisResult, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// SIGTERM during analysis must not wait for the full analysis timeout.
func TestShutdownCancelsInFlightAnalysisAfterGrace(t *testing.T) {
	w := NewWorkerWithDeps(continuousTestConfig(), &stubYtDlpClient{}, &stubManifestParser{}, &hangingAnalyzer{}, &flakyWebhookSender{}, &spyCallbackClient{})
	w.analysisGrace = 50 * time.Millisecond

	done := make(chan error, 1)
	go func() {
		done <- w.analyzeSegment(context.Background(), &manifest.Segment{URL: "http://example.com/s.ts", Duration: 1, Sequence: 1, MediaType: "hls"}, false)
	}()
	time.Sleep(20 * time.Millisecond)
	w.requestShutdown()
	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("expected analysis to be cancelled")
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("analysis not cancelled after shutdown grace")
	}
}

type ctxRecordingCallback struct {
	spyCallbackClient
	mu       sync.Mutex
	statuses []model.MonitorStatus
	ctxErrs  []error
}

func (c *ctxRecordingCallback) ReportStatus(ctx context.Context, id string, st model.MonitorStatus, u *StatusUpdate) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.statuses = append(c.statuses, st)
	c.ctxErrs = append(c.ctxErrs, ctx.Err())
	return nil
}

// A shutdown that cancels the worker context during the terminal drain must
// not prevent the final phase from being reported.
func TestFinalStatusReportedWithFreshContextAfterShutdown(t *testing.T) {
	cb := &ctxRecordingCallback{}
	w := newFastRetryWorker(&flakyWebhookSender{}, cb, &stubYtDlpClient{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w.transitionToError(ctx, "boom")

	cb.mu.Lock()
	defer cb.mu.Unlock()
	n := len(cb.statuses)
	if n == 0 || cb.statuses[n-1] != model.StatusError {
		t.Fatalf("statuses=%v, want the last report to be error", cb.statuses)
	}
	for i, err := range cb.ctxErrs {
		if err != nil {
			t.Fatalf("report %d (%v) used a cancelled ctx: %v", i, cb.statuses[i], err)
		}
	}
}

type phaseRecorder struct {
	mu     sync.Mutex
	phases []model.MonitorStatus
}

func (p *phaseRecorder) ReportStatus(ctx context.Context, monitorID string, status model.MonitorStatus, update *StatusUpdate) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.phases = append(p.phases, status)
	return nil
}

func (p *phaseRecorder) got() []model.MonitorStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]model.MonitorStatus(nil), p.phases...)
}

func assertPhases(t *testing.T, got []model.MonitorStatus, want ...model.MonitorStatus) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("phases = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("phases = %v, want %v", got, want)
		}
	}
}

// While events are pending, a waiting monitor must leave the waiting phase
// before draining so the abandoned-reservation stop cannot race the drain.
func TestFinishTerminalLeavesWaitingBeforeDrain(t *testing.T) {
	for _, final := range []model.MonitorStatus{model.StatusCompleted, model.StatusError} {
		sender := &flakyWebhookSender{failFirst: 1 << 30}
		rec := &phaseRecorder{}
		w := newFastRetryWorker(sender, rec, &stubYtDlpClient{})
		w.webhookRetryBase = 5 * time.Millisecond
		w.terminalDrainTimeout = 50 * time.Millisecond

		w.sendWebhook(context.Background(), webhook.EventMonitorError, nil)
		w.finishTerminal(final)
		w.finishTerminal(final) // idempotent
		assertPhases(t, rec.got(), model.StatusMonitoring, final)
	}
}

func TestFinishTerminalNoExtraPhaseWhenAlreadyMonitoring(t *testing.T) {
	sender := &flakyWebhookSender{failFirst: 1 << 30}
	rec := &phaseRecorder{}
	w := newFastRetryWorker(sender, rec, &stubYtDlpClient{})
	w.webhookRetryBase = 5 * time.Millisecond
	w.terminalDrainTimeout = 50 * time.Millisecond

	w.reportStatus(context.Background(), model.StatusMonitoring, nil)
	w.sendWebhook(context.Background(), webhook.EventStreamEnded, nil)
	w.finishTerminal(model.StatusCompleted)
	assertPhases(t, rec.got(), model.StatusMonitoring, model.StatusCompleted)
}

func TestFinishTerminalNoPendingEventsReportsOnlyFinal(t *testing.T) {
	rec := &phaseRecorder{}
	w := newFastRetryWorker(&flakyWebhookSender{}, rec, &stubYtDlpClient{})
	w.finishTerminal(model.StatusCompleted)
	assertPhases(t, rec.got(), model.StatusCompleted)
}

type flakyPhaseRecorder struct {
	phaseRecorder
	failMonitoring int
}

func (p *flakyPhaseRecorder) ReportStatus(ctx context.Context, id string, st model.MonitorStatus, u *StatusUpdate) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.phases = append(p.phases, st)
	if st == model.StatusMonitoring && p.failMonitoring > 0 {
		p.failMonitoring--
		return context.DeadlineExceeded
	}
	return nil
}

func TestFinishTerminalRetriesLeavingWaiting(t *testing.T) {
	rec := &flakyPhaseRecorder{failMonitoring: 2}
	w := newFastRetryWorker(&flakyWebhookSender{failFirst: 1 << 30}, rec, &stubYtDlpClient{})
	w.webhookRetryBase = 5 * time.Millisecond
	w.terminalDrainTimeout = 50 * time.Millisecond
	w.sendWebhook(context.Background(), webhook.EventStreamEnded, nil)
	w.finishTerminal(model.StatusCompleted)
	assertPhases(t, rec.got(), model.StatusMonitoring, model.StatusMonitoring, model.StatusMonitoring, model.StatusCompleted)
}
