package worker

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/xpadev-net/youtube-stream-tracker/internal/config"
	"github.com/xpadev-net/youtube-stream-tracker/internal/ffmpeg"
	"github.com/xpadev-net/youtube-stream-tracker/internal/manifest"
	"github.com/xpadev-net/youtube-stream-tracker/internal/model"
	"github.com/xpadev-net/youtube-stream-tracker/internal/webhook"
	"github.com/xpadev-net/youtube-stream-tracker/internal/ytdlp"
)

type stubYtDlpClient struct {
	isLive bool
	info   *ytdlp.StreamInfo
	err    error
}

func (s *stubYtDlpClient) IsStreamLive(ctx context.Context, streamURL string) (bool, *ytdlp.StreamInfo, error) {
	return s.isLive, s.info, s.err
}

func (s *stubYtDlpClient) GetManifestURL(ctx context.Context, streamURL string) (string, error) {
	return "https://example.com/manifest.m3u8", nil
}

type captureWebhookSender struct {
	calls []*webhook.Payload
	urls  []string
}

func (c *captureWebhookSender) Send(ctx context.Context, url string, payload *webhook.Payload) *webhook.SendResult {
	c.calls = append(c.calls, payload)
	c.urls = append(c.urls, url)
	return &webhook.SendResult{Success: true, Attempts: 1}
}

type failingWebhookSender struct{}

func (f *failingWebhookSender) Send(ctx context.Context, url string, payload *webhook.Payload) *webhook.SendResult {
	return &webhook.SendResult{Success: false, Attempts: 4, Error: "failed"}
}

type spyCallbackClient struct {
	terminateCalled bool
	terminateReason string
}

func (s *spyCallbackClient) ReportStatus(ctx context.Context, monitorID string, status model.MonitorStatus, update *StatusUpdate) error {
	return nil
}

func (s *spyCallbackClient) TerminateMonitor(ctx context.Context, monitorID string, reason string) error {
	s.terminateCalled = true
	s.terminateReason = reason
	return nil
}

func TestWaitingModeImmediateFirstCheck(t *testing.T) {
	cfg := &config.WorkerConfig{
		MonitorID:                  "mon-test",
		StreamURL:                  "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		CallbackURL:                "http://example.com",
		InternalAPIKey:             "internal-key",
		WebhookURL:                 "http://example.com",
		WebhookSigningKey:          "signing-key",
		WaitingModeInitialInterval: 10 * time.Second,
		WaitingModeDelayedInterval: 10 * time.Second,
		ManifestFetchTimeout:       1 * time.Second,
		ManifestRefreshInterval:    1 * time.Second,
		SegmentFetchTimeout:        1 * time.Second,
		SegmentMaxBytes:            1024,
		AnalysisInterval:           1 * time.Second,
		BlackoutThreshold:          1 * time.Second,
		SilenceThreshold:           1 * time.Second,
		SilenceDBThreshold:         -50,
		DelayThreshold:             1 * time.Second,
		FFmpegPath:                 "ffmpeg",
		FFprobePath:                "ffprobe",
		YtDlpPath:                  "yt-dlp",
		StreamlinkPath:             "streamlink",
	}

	ytdlpClient := &stubYtDlpClient{
		isLive: true,
		info:   &ytdlp.StreamInfo{Title: "Test Stream", LiveStatus: "is_live", IsLive: true},
	}
	sender := &captureWebhookSender{}
	worker := NewWorkerWithDeps(cfg, ytdlpClient, nil, nil, sender, &spyCallbackClient{})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	start := time.Now()
	err := worker.waitingMode(ctx)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("waitingMode returned error: %v", err)
	}
	if worker.getState() != StateMonitoring {
		t.Fatalf("state = %v, want %v", worker.getState(), StateMonitoring)
	}
	// The stub returns instantly, so the check should complete well under 500ms.
	// If it waited for the 10s ticker, this would fail.
	if elapsed > 500*time.Millisecond {
		t.Fatalf("waitingMode took %v, expected immediate first check", elapsed)
	}
	if len(sender.calls) != 1 {
		t.Fatalf("expected 1 webhook call, got %d", len(sender.calls))
	}
	if sender.calls[0].EventType != webhook.EventStreamStarted {
		t.Fatalf("event_type = %v, want %v", sender.calls[0].EventType, webhook.EventStreamStarted)
	}
}

func TestWaitingModeSendsStreamEnded(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	cfg := &config.WorkerConfig{
		MonitorID:                  "mon-test",
		StreamURL:                  "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		CallbackURL:                server.URL,
		InternalAPIKey:             "internal-key",
		WebhookURL:                 "http://example.com",
		WebhookSigningKey:          "signing-key",
		WaitingModeInitialInterval: 1 * time.Millisecond,
		WaitingModeDelayedInterval: 1 * time.Millisecond,
		ManifestFetchTimeout:       1 * time.Second,
		ManifestRefreshInterval:    1 * time.Second,
		SegmentFetchTimeout:        1 * time.Second,
		SegmentMaxBytes:            1024,
		AnalysisInterval:           1 * time.Second,
		BlackoutThreshold:          1 * time.Second,
		SilenceThreshold:           1 * time.Second,
		SilenceDBThreshold:         -50,
		DelayThreshold:             1 * time.Second,
		FFmpegPath:                 "ffmpeg",
		FFprobePath:                "ffprobe",
		YtDlpPath:                  "yt-dlp",
		StreamlinkPath:             "streamlink",
	}

	ytdlpClient := &stubYtDlpClient{
		isLive: false,
		info: &ytdlp.StreamInfo{
			LiveStatus: "was_live",
		},
	}
	sender := &captureWebhookSender{}
	callbackClient := NewCallbackClient(server.URL, cfg.InternalAPIKey)
	worker := NewWorkerWithDeps(cfg, ytdlpClient, nil, nil, sender, callbackClient)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	if err := worker.waitingMode(ctx); err != nil {
		t.Fatalf("waitingMode returned error: %v", err)
	}

	if len(sender.calls) != 1 {
		t.Fatalf("expected 1 webhook call, got %d", len(sender.calls))
	}

	payload := sender.calls[0]
	if payload.EventType != webhook.EventStreamEnded {
		t.Fatalf("event_type = %v, want %v", payload.EventType, webhook.EventStreamEnded)
	}

	reason, ok := payload.Data["reason"]
	if !ok {
		t.Fatalf("expected reason in payload data")
	}
	if reason != "was_live" {
		t.Fatalf("reason = %v, want was_live", reason)
	}
}

func TestWebhookFailureDeletesJob(t *testing.T) {
	cfg := &config.WorkerConfig{
		MonitorID:                  "mon-test",
		StreamURL:                  "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		CallbackURL:                "http://example.com",
		InternalAPIKey:             "internal-key",
		WebhookURL:                 "http://example.com",
		WebhookSigningKey:          "signing-key",
		WaitingModeInitialInterval: 1 * time.Millisecond,
		WaitingModeDelayedInterval: 1 * time.Millisecond,
		ManifestFetchTimeout:       1 * time.Second,
		ManifestRefreshInterval:    1 * time.Second,
		SegmentFetchTimeout:        1 * time.Second,
		SegmentMaxBytes:            1024,
		AnalysisInterval:           1 * time.Second,
		BlackoutThreshold:          1 * time.Second,
		SilenceThreshold:           1 * time.Second,
		SilenceDBThreshold:         -50,
		DelayThreshold:             1 * time.Second,
		FFmpegPath:                 "ffmpeg",
		FFprobePath:                "ffprobe",
		YtDlpPath:                  "yt-dlp",
		StreamlinkPath:             "streamlink",
	}

	spyCallback := &spyCallbackClient{}
	worker := NewWorkerWithDeps(cfg, &stubYtDlpClient{}, nil, nil, &failingWebhookSender{}, spyCallback)

	worker.sendWebhook(context.Background(), webhook.EventStreamStarted, nil)

	if !spyCallback.terminateCalled {
		t.Fatalf("expected terminate to be called")
	}
	if spyCallback.terminateReason != "webhook_delivery_failed" {
		t.Fatalf("terminate reason = %s, want webhook_delivery_failed", spyCallback.terminateReason)
	}
}

type configurableManifestParser struct {
	sequence uint64
}

func (c *configurableManifestParser) GetNewSegments(ctx context.Context, manifestURL string, after *manifest.Segment, max int) (*manifest.SegmentBatch, error) {
	return latestAsBatch(&manifest.Segment{
		URL:       "http://example.com/segment.ts",
		Duration:  1.0,
		Sequence:  c.sequence,
		MediaType: "hls",
	}, after), nil
}

// latestAsBatch mimics a playlist whose newest segment is seg: it returns seg
// unless the caller already analyzed it.
func latestAsBatch(seg *manifest.Segment, after *manifest.Segment) *manifest.SegmentBatch {
	if after != nil && after.Sequence == seg.Sequence && after.URL == seg.URL {
		return &manifest.SegmentBatch{}
	}
	if after != nil && seg.Sequence < after.Sequence {
		return &manifest.SegmentBatch{}
	}
	return &manifest.SegmentBatch{Segments: []*manifest.Segment{seg}}
}

func (c *configurableManifestParser) IsEndList(ctx context.Context, manifestURL string) (bool, error) {
	return false, nil
}

func (c *configurableManifestParser) FetchSegment(ctx context.Context, segmentURL string) ([]byte, error) {
	return []byte("data"), nil
}

type sequenceManifestParser struct {
	mu       sync.Mutex
	segments []*manifest.Segment
	callIdx  int
}

func (s *sequenceManifestParser) GetNewSegments(ctx context.Context, manifestURL string, after *manifest.Segment, max int) (*manifest.SegmentBatch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.callIdx >= len(s.segments) {
		return latestAsBatch(s.segments[len(s.segments)-1], after), nil
	}
	seg := s.segments[s.callIdx]
	s.callIdx++
	return latestAsBatch(seg, after), nil
}

func (s *sequenceManifestParser) IsEndList(ctx context.Context, manifestURL string) (bool, error) {
	return false, nil
}

func (s *sequenceManifestParser) FetchSegment(ctx context.Context, segmentURL string) ([]byte, error) {
	return []byte("data"), nil
}

type stubManifestParser struct{}

func (s *stubManifestParser) GetNewSegments(ctx context.Context, manifestURL string, after *manifest.Segment, max int) (*manifest.SegmentBatch, error) {
	return latestAsBatch(&manifest.Segment{
		URL:       "http://example.com/segment.ts",
		Duration:  1.0,
		Sequence:  1,
		MediaType: "hls",
	}, after), nil
}

func (s *stubManifestParser) IsEndList(ctx context.Context, manifestURL string) (bool, error) {
	return false, nil
}

func (s *stubManifestParser) FetchSegment(ctx context.Context, segmentURL string) ([]byte, error) {
	return []byte("data"), nil
}

type stubAnalyzer struct{}

func (s *stubAnalyzer) EnsureTmpDir() error {
	return nil
}

func (s *stubAnalyzer) CleanupMonitor(monitorID string) error {
	return nil
}

func (s *stubAnalyzer) SaveSegment(monitorID string, data []byte) (string, error) {
	return "/tmp/segment.ts", nil
}

func (s *stubAnalyzer) CleanupSegment(segmentPath string) error {
	return nil
}

func (s *stubAnalyzer) AnalyzeSegment(ctx context.Context, segmentPath string) (*ffmpeg.AnalysisResult, error) {
	return &ffmpeg.AnalysisResult{
		Black:   &ffmpeg.BlackDetectResult{},
		Silence: &ffmpeg.SilenceDetectResult{},
	}, nil
}

type delayedAnalyzer struct {
	delay    time.Duration
	done     chan struct{}
	doneOnce sync.Once
}

func (d *delayedAnalyzer) EnsureTmpDir() error {
	return nil
}

func (d *delayedAnalyzer) CleanupMonitor(monitorID string) error {
	return nil
}

func (d *delayedAnalyzer) SaveSegment(monitorID string, data []byte) (string, error) {
	return "/tmp/segment.ts", nil
}

func (d *delayedAnalyzer) CleanupSegment(segmentPath string) error {
	return nil
}

func (d *delayedAnalyzer) AnalyzeSegment(ctx context.Context, segmentPath string) (*ffmpeg.AnalysisResult, error) {
	time.Sleep(d.delay)
	d.doneOnce.Do(func() {
		if d.done != nil {
			close(d.done)
		}
	})
	return &ffmpeg.AnalysisResult{
		Black:   &ffmpeg.BlackDetectResult{},
		Silence: &ffmpeg.SilenceDetectResult{},
	}, nil
}

func TestGracefulShutdownCompletesAnalysis(t *testing.T) {
	cfg := &config.WorkerConfig{
		MonitorID:                  "mon-test",
		StreamURL:                  "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		CallbackURL:                "http://example.com",
		InternalAPIKey:             "internal-key",
		WebhookURL:                 "http://example.com",
		WebhookSigningKey:          "signing-key",
		WaitingModeInitialInterval: 1 * time.Millisecond,
		WaitingModeDelayedInterval: 1 * time.Millisecond,
		ManifestFetchTimeout:       1 * time.Second,
		ManifestRefreshInterval:    1 * time.Second,
		SegmentFetchTimeout:        1 * time.Second,
		SegmentMaxBytes:            1024,
		AnalysisInterval:           1 * time.Millisecond,
		BlackoutThreshold:          1 * time.Second,
		SilenceThreshold:           1 * time.Second,
		SilenceDBThreshold:         -50,
		DelayThreshold:             1 * time.Second,
		FFmpegPath:                 "ffmpeg",
		FFprobePath:                "ffprobe",
		YtDlpPath:                  "yt-dlp",
		StreamlinkPath:             "streamlink",
	}

	parser := &stubManifestParser{}
	done := make(chan struct{})
	analyzer := &delayedAnalyzer{delay: 20 * time.Millisecond, done: done}
	spyCallback := &spyCallbackClient{}
	worker := NewWorkerWithDeps(cfg, &stubYtDlpClient{}, parser, analyzer, &captureWebhookSender{}, spyCallback)
	worker.setState(StateMonitoring)
	worker.lastLiveCheck = time.Now()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		time.Sleep(5 * time.Millisecond)
		cancel()
	}()

	if err := worker.Run(ctx); err != nil {
		t.Fatalf("worker run error: %v", err)
	}

	select {
	case <-done:
	case <-time.After(200 * time.Millisecond):
		t.Fatalf("analysis did not complete before shutdown")
	}
}

func newTestWorkerConfig() *config.WorkerConfig {
	return &config.WorkerConfig{
		MonitorID:                  "mon-test",
		StreamURL:                  "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		CallbackURL:                "http://example.com",
		InternalAPIKey:             "internal-key",
		WebhookURL:                 "http://example.com",
		WebhookSigningKey:          "signing-key",
		WaitingModeInitialInterval: 1 * time.Millisecond,
		WaitingModeDelayedInterval: 1 * time.Millisecond,
		ManifestFetchTimeout:       1 * time.Second,
		ManifestRefreshInterval:    1 * time.Second,
		SegmentFetchTimeout:        1 * time.Second,
		SegmentMaxBytes:            1024,
		AnalysisInterval:           1 * time.Second,
		BlackoutThreshold:          1 * time.Second,
		SilenceThreshold:           1 * time.Second,
		SilenceDBThreshold:         -50,
		DelayThreshold:             1 * time.Second,
		FFmpegPath:                 "ffmpeg",
		FFprobePath:                "ffprobe",
		YtDlpPath:                  "yt-dlp",
		StreamlinkPath:             "streamlink",
	}
}

func newTestWorkerForDetection(sender *captureWebhookSender) *Worker {
	cfg := &config.WorkerConfig{
		MonitorID:                  "mon-test",
		StreamURL:                  "https://www.youtube.com/watch?v=test",
		CallbackURL:                "http://example.com",
		InternalAPIKey:             "internal-key",
		WebhookURL:                 "http://example.com",
		WebhookSigningKey:          "signing-key",
		WaitingModeInitialInterval: 1 * time.Millisecond,
		WaitingModeDelayedInterval: 1 * time.Millisecond,
		ManifestFetchTimeout:       1 * time.Second,
		ManifestRefreshInterval:    1 * time.Second,
		SegmentFetchTimeout:        1 * time.Second,
		SegmentMaxBytes:            1024,
		AnalysisInterval:           1 * time.Second,
		BlackoutThreshold:          30 * time.Second,
		SilenceThreshold:           30 * time.Second,
		SilenceDBThreshold:         -50,
		DelayThreshold:             1 * time.Second,
		FFmpegPath:                 "ffmpeg",
		FFprobePath:                "ffprobe",
		YtDlpPath:                  "yt-dlp",
		StreamlinkPath:             "streamlink",
	}
	return NewWorkerWithDeps(cfg, &stubYtDlpClient{}, nil, nil, sender, &spyCallbackClient{})
}

func TestStreamSuspensionAlert(t *testing.T) {
	cfg := newTestWorkerConfig()
	parser := &configurableManifestParser{sequence: 5}
	sender := &captureWebhookSender{}
	w := NewWorkerWithDeps(cfg, &stubYtDlpClient{}, parser, &stubAnalyzer{}, sender, &spyCallbackClient{})

	// Simulate that sequence 5 was already processed 11 seconds ago.
	w.lastSegmentSequence = 5
	w.lastSegmentURL = "http://example.com/segment.ts"
	w.currentManifestURL = "https://example.com/manifest.m3u8"
	w.lastNewSegmentTime = time.Now().Add(-11 * time.Second)

	ctx := context.Background()
	if err := w.analyzeNewSegments(ctx); err != nil {
		t.Fatalf("analyzeNewSegments returned error: %v", err)
	}

	if len(sender.calls) != 1 {
		t.Fatalf("expected 1 webhook call, got %d", len(sender.calls))
	}
	if sender.calls[0].EventType != webhook.EventStreamSuspended {
		t.Fatalf("event_type = %v, want %v", sender.calls[0].EventType, webhook.EventStreamSuspended)
	}

	// Second call should not send again.
	if err := w.analyzeNewSegments(ctx); err != nil {
		t.Fatalf("analyzeNewSegments returned error: %v", err)
	}
	if len(sender.calls) != 1 {
		t.Fatalf("expected still 1 webhook call after duplicate, got %d", len(sender.calls))
	}
}

func TestStreamResumedAlert(t *testing.T) {
	cfg := newTestWorkerConfig()
	parser := &configurableManifestParser{sequence: 6}
	sender := &captureWebhookSender{}
	w := NewWorkerWithDeps(cfg, &stubYtDlpClient{}, parser, &stubAnalyzer{}, sender, &spyCallbackClient{})

	// Simulate suspended state: sequence 5 was processed, suspension alert was sent.
	w.lastSegmentSequence = 5
	w.currentManifestURL = "https://example.com/manifest.m3u8"
	w.lastNewSegmentTime = time.Now().Add(-20 * time.Second)
	w.suspendedAlertSent = true

	ctx := context.Background()
	if err := w.analyzeNewSegments(ctx); err != nil {
		t.Fatalf("analyzeNewSegments returned error: %v", err)
	}

	// Should have received stream.resumed webhook.
	var found bool
	for _, call := range sender.calls {
		if call.EventType == webhook.EventStreamResumed {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected stream.resumed webhook, got events: %v", sender.calls)
	}

	// suspendedAlertSent should be cleared.
	if w.suspendedAlertSent {
		t.Fatalf("expected suspendedAlertSent to be false after recovery")
	}
}

func TestNoFalsePositiveSuspension(t *testing.T) {
	cfg := newTestWorkerConfig()
	parser := &configurableManifestParser{sequence: 5}
	sender := &captureWebhookSender{}
	w := NewWorkerWithDeps(cfg, &stubYtDlpClient{}, parser, &stubAnalyzer{}, sender, &spyCallbackClient{})

	// Same segment but only 5 seconds have passed — should NOT trigger.
	w.lastSegmentSequence = 5
	w.lastSegmentURL = "http://example.com/segment.ts"
	w.currentManifestURL = "https://example.com/manifest.m3u8"
	w.lastNewSegmentTime = time.Now().Add(-5 * time.Second)

	ctx := context.Background()
	if err := w.analyzeNewSegments(ctx); err != nil {
		t.Fatalf("analyzeNewSegments returned error: %v", err)
	}

	if len(sender.calls) != 0 {
		t.Fatalf("expected 0 webhook calls, got %d", len(sender.calls))
	}
}

func TestNoFalseResumeOnManifestURLChange(t *testing.T) {
	cfg := newTestWorkerConfig()
	// Parser returns sequence 6 with a different URL than what was tracked.
	parser := &configurableManifestParser{sequence: 6}
	sender := &captureWebhookSender{}
	w := NewWorkerWithDeps(cfg, &stubYtDlpClient{}, parser, &stubAnalyzer{}, sender, &spyCallbackClient{})

	// Simulate suspended state: sequence 5 was processed, suspension alert was sent.
	w.lastSegmentSequence = 5
	w.lastSegmentURL = "http://old-cdn.example.com/segment.ts"
	w.currentManifestURL = "https://example.com/manifest.m3u8"
	w.lastNewSegmentTime = time.Now().Add(-20 * time.Second)
	w.suspendedAlertSent = true
	// Simulate that the manifest URL just changed (e.g. yt-dlp refreshed it).
	w.manifestURLChanged = true

	ctx := context.Background()
	if err := w.analyzeNewSegments(ctx); err != nil {
		t.Fatalf("analyzeNewSegments returned error: %v", err)
	}

	// stream.resumed should NOT have been sent because this was a manifest URL re-baseline.
	for _, call := range sender.calls {
		if call.EventType == webhook.EventStreamResumed {
			t.Fatalf("unexpected stream.resumed webhook during manifest URL re-baseline")
		}
	}

	// suspendedAlertSent should still be true (not cleared).
	if !w.suspendedAlertSent {
		t.Fatalf("expected suspendedAlertSent to remain true after manifest URL re-baseline")
	}

	// Segment tracking should have been updated to the new URL.
	if w.lastSegmentSequence != 6 {
		t.Fatalf("lastSegmentSequence = %d, want 6", w.lastSegmentSequence)
	}
}

func TestGenuineResumeAfterManifestURLChange(t *testing.T) {
	cfg := newTestWorkerConfig()
	parser := &configurableManifestParser{sequence: 6}
	sender := &captureWebhookSender{}
	w := NewWorkerWithDeps(cfg, &stubYtDlpClient{}, parser, &stubAnalyzer{}, sender, &spyCallbackClient{})

	// Simulate suspended state after a manifest URL re-baseline already happened.
	w.lastSegmentSequence = 5
	w.lastSegmentURL = "http://example.com/segment.ts"
	w.currentManifestURL = "https://example.com/manifest.m3u8"
	w.lastNewSegmentTime = time.Now().Add(-20 * time.Second)
	w.suspendedAlertSent = true
	w.manifestURLChanged = false // re-baseline already cleared

	ctx := context.Background()
	if err := w.analyzeNewSegments(ctx); err != nil {
		t.Fatalf("analyzeNewSegments returned error: %v", err)
	}

	// This time stream.resumed SHOULD have been sent (genuine new segment).
	var found bool
	for _, call := range sender.calls {
		if call.EventType == webhook.EventStreamResumed {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected stream.resumed webhook for genuine resumption, got events: %v", sender.calls)
	}

	// suspendedAlertSent should be cleared.
	if w.suspendedAlertSent {
		t.Fatalf("expected suspendedAlertSent to be false after genuine resumption")
	}
}

func TestProcessBlackDetection_AlertAfterThreshold(t *testing.T) {
	sender := &captureWebhookSender{}
	worker := newTestWorkerForDetection(sender)
	worker.cfg.BlackoutThreshold = 1 * time.Second

	result := &ffmpeg.BlackDetectResult{FullyBlack: true, BlackRatio: 1.0}
	worker.processBlackDetection(context.Background(), result, 2.0)

	if len(sender.calls) != 1 {
		t.Fatalf("expected 1 webhook call, got %d", len(sender.calls))
	}
	if sender.calls[0].EventType != webhook.EventAlertBlackout {
		t.Fatalf("event_type = %v, want %v", sender.calls[0].EventType, webhook.EventAlertBlackout)
	}
	if dur, ok := sender.calls[0].Data["duration_sec"].(float64); !ok || dur != 2.0 {
		t.Fatalf("duration_sec = %v, want 2.0", sender.calls[0].Data["duration_sec"])
	}
	if thr, ok := sender.calls[0].Data["threshold_sec"].(int); !ok || thr != 1 {
		t.Fatalf("threshold_sec = %v, want 1", sender.calls[0].Data["threshold_sec"])
	}
	if !worker.blackoutAlertSent {
		t.Fatalf("expected blackoutAlertSent to be true")
	}
	if worker.blackoutEvents != 1 {
		t.Fatalf("blackoutEvents = %d, want 1", worker.blackoutEvents)
	}
}

func TestProcessBlackDetection_NoAlertBelowThreshold(t *testing.T) {
	sender := &captureWebhookSender{}
	worker := newTestWorkerForDetection(sender)
	worker.cfg.BlackoutThreshold = 5 * time.Second // segment is 2s, must stay below threshold

	result := &ffmpeg.BlackDetectResult{FullyBlack: true, BlackRatio: 1.0}
	worker.processBlackDetection(context.Background(), result, 2.0)

	if len(sender.calls) != 0 {
		t.Fatalf("expected 0 webhook calls below threshold, got %d", len(sender.calls))
	}
	if worker.blackoutAlertSent {
		t.Fatalf("expected blackoutAlertSent to be false below threshold")
	}
	if worker.consecutiveBlack != 2.0 {
		t.Fatalf("consecutiveBlack = %f, want 2.0", worker.consecutiveBlack)
	}

	// Verify recovery resets state without firing an alert
	clearResult := &ffmpeg.BlackDetectResult{FullyBlack: false}
	worker.processBlackDetection(context.Background(), clearResult, 2.0)

	if len(sender.calls) != 0 {
		t.Fatalf("expected 0 webhook calls after sub-threshold recovery, got %d", len(sender.calls))
	}
	if worker.consecutiveBlack != 0 {
		t.Fatalf("consecutiveBlack = %f, want 0 after recovery", worker.consecutiveBlack)
	}
	if worker.blackoutStart != nil {
		t.Fatalf("expected blackoutStart to be nil after recovery")
	}
}

func TestProcessBlackDetection_NoDuplicateAlert(t *testing.T) {
	sender := &captureWebhookSender{}
	worker := newTestWorkerForDetection(sender)
	worker.cfg.BlackoutThreshold = 1 * time.Second

	result := &ffmpeg.BlackDetectResult{FullyBlack: true, BlackRatio: 1.0}
	worker.processBlackDetection(context.Background(), result, 2.0)
	worker.processBlackDetection(context.Background(), result, 2.0)

	if len(sender.calls) != 1 {
		t.Fatalf("expected 1 webhook call (no duplicate), got %d", len(sender.calls))
	}
	if worker.consecutiveBlack != 4.0 {
		t.Fatalf("consecutiveBlack = %f, want 4.0", worker.consecutiveBlack)
	}
}

func TestProcessSilenceDetection_AlertAfterThreshold(t *testing.T) {
	sender := &captureWebhookSender{}
	worker := newTestWorkerForDetection(sender)
	worker.cfg.SilenceThreshold = 1 * time.Second

	result := &ffmpeg.SilenceDetectResult{FullySilent: true, SilenceRatio: 1.0}
	worker.processSilenceDetection(context.Background(), result, 2.0)

	if len(sender.calls) != 1 {
		t.Fatalf("expected 1 webhook call, got %d", len(sender.calls))
	}
	if sender.calls[0].EventType != webhook.EventAlertSilence {
		t.Fatalf("event_type = %v, want %v", sender.calls[0].EventType, webhook.EventAlertSilence)
	}
	if dur, ok := sender.calls[0].Data["duration_sec"].(float64); !ok || dur != 2.0 {
		t.Fatalf("duration_sec = %v, want 2.0", sender.calls[0].Data["duration_sec"])
	}
	if thr, ok := sender.calls[0].Data["threshold_sec"].(int); !ok || thr != 1 {
		t.Fatalf("threshold_sec = %v, want 1", sender.calls[0].Data["threshold_sec"])
	}
	if !worker.silenceAlertSent {
		t.Fatalf("expected silenceAlertSent to be true")
	}
	if worker.silenceEvents != 1 {
		t.Fatalf("silenceEvents = %d, want 1", worker.silenceEvents)
	}
}

func TestProcessSilenceDetection_NoAlertBelowThreshold(t *testing.T) {
	sender := &captureWebhookSender{}
	worker := newTestWorkerForDetection(sender)
	worker.cfg.SilenceThreshold = 5 * time.Second // segment is 2s, must stay below threshold

	result := &ffmpeg.SilenceDetectResult{FullySilent: true, SilenceRatio: 1.0}
	worker.processSilenceDetection(context.Background(), result, 2.0)

	if len(sender.calls) != 0 {
		t.Fatalf("expected 0 webhook calls below threshold, got %d", len(sender.calls))
	}
	if worker.silenceAlertSent {
		t.Fatalf("expected silenceAlertSent to be false below threshold")
	}
	if worker.consecutiveSilence != 2.0 {
		t.Fatalf("consecutiveSilence = %f, want 2.0", worker.consecutiveSilence)
	}

	// Verify recovery resets state without firing an alert
	clearResult := &ffmpeg.SilenceDetectResult{FullySilent: false}
	worker.processSilenceDetection(context.Background(), clearResult, 2.0)

	if len(sender.calls) != 0 {
		t.Fatalf("expected 0 webhook calls after sub-threshold recovery, got %d", len(sender.calls))
	}
	if worker.consecutiveSilence != 0 {
		t.Fatalf("consecutiveSilence = %f, want 0 after recovery", worker.consecutiveSilence)
	}
	if worker.silenceStart != nil {
		t.Fatalf("expected silenceStart to be nil after recovery")
	}
}

func TestProcessSilenceDetection_NoDuplicateAlert(t *testing.T) {
	sender := &captureWebhookSender{}
	worker := newTestWorkerForDetection(sender)
	worker.cfg.SilenceThreshold = 1 * time.Second

	result := &ffmpeg.SilenceDetectResult{FullySilent: true, SilenceRatio: 1.0}
	worker.processSilenceDetection(context.Background(), result, 2.0)
	worker.processSilenceDetection(context.Background(), result, 2.0)

	if len(sender.calls) != 1 {
		t.Fatalf("expected 1 webhook call (no duplicate), got %d", len(sender.calls))
	}
	if worker.consecutiveSilence != 4.0 {
		t.Fatalf("consecutiveSilence = %f, want 4.0", worker.consecutiveSilence)
	}
}

func TestProcessSilenceDetection_RecoveryUnchanged(t *testing.T) {
	sender := &captureWebhookSender{}
	worker := newTestWorkerForDetection(sender)
	worker.cfg.SilenceThreshold = 1 * time.Second

	// First: trigger silence alert (threshold=1s, segment=2s)
	silentResult := &ffmpeg.SilenceDetectResult{FullySilent: true, SilenceRatio: 1.0}
	worker.processSilenceDetection(context.Background(), silentResult, 2.0)

	// Then: recovery (non-silent segment)
	clearResult := &ffmpeg.SilenceDetectResult{FullySilent: false}
	worker.processSilenceDetection(context.Background(), clearResult, 2.0)

	if len(sender.calls) != 2 {
		t.Fatalf("expected 2 webhook calls, got %d", len(sender.calls))
	}
	if sender.calls[0].EventType != webhook.EventAlertSilence {
		t.Fatalf("first event_type = %v, want %v", sender.calls[0].EventType, webhook.EventAlertSilence)
	}
	if sender.calls[1].EventType != webhook.EventAlertSilenceRecovered {
		t.Fatalf("second event_type = %v, want %v", sender.calls[1].EventType, webhook.EventAlertSilenceRecovered)
	}
	if worker.silenceAlertSent {
		t.Fatalf("expected silenceAlertSent to be false after recovery")
	}
	if worker.consecutiveSilence != 0 {
		t.Fatalf("consecutiveSilence = %f, want 0", worker.consecutiveSilence)
	}
	if worker.silenceStart != nil {
		t.Fatalf("expected silenceStart to be nil after recovery")
	}
}

func TestProcessBlackDetection_RecoveryUnchanged(t *testing.T) {
	sender := &captureWebhookSender{}
	worker := newTestWorkerForDetection(sender)
	worker.cfg.BlackoutThreshold = 1 * time.Second

	// First: trigger blackout alert (threshold=1s, segment=2s)
	blackResult := &ffmpeg.BlackDetectResult{FullyBlack: true, BlackRatio: 1.0}
	worker.processBlackDetection(context.Background(), blackResult, 2.0)

	// Then: recovery (non-black segment)
	clearResult := &ffmpeg.BlackDetectResult{FullyBlack: false}
	worker.processBlackDetection(context.Background(), clearResult, 2.0)

	if len(sender.calls) != 2 {
		t.Fatalf("expected 2 webhook calls, got %d", len(sender.calls))
	}
	if sender.calls[0].EventType != webhook.EventAlertBlackout {
		t.Fatalf("first event_type = %v, want %v", sender.calls[0].EventType, webhook.EventAlertBlackout)
	}
	if sender.calls[1].EventType != webhook.EventAlertBlackoutRecovered {
		t.Fatalf("second event_type = %v, want %v", sender.calls[1].EventType, webhook.EventAlertBlackoutRecovered)
	}
	if worker.blackoutAlertSent {
		t.Fatalf("expected blackoutAlertSent to be false after recovery")
	}
	if worker.consecutiveBlack != 0 {
		t.Fatalf("consecutiveBlack = %f, want 0", worker.consecutiveBlack)
	}
	if worker.blackoutStart != nil {
		t.Fatalf("expected blackoutStart to be nil after recovery")
	}
}

func TestAnalyzeLatestSegment_SameSequenceDifferentURL(t *testing.T) {
	// When EXT-X-MEDIA-SEQUENCE is absent, successive polls may return
	// the same Sequence but a different URL (sliding window). The worker
	// should still process the new segment.
	parser := &sequenceManifestParser{
		segments: []*manifest.Segment{
			{URL: "http://example.com/segA.ts", Duration: 2.0, Sequence: 2, MediaType: "hls"},
			{URL: "http://example.com/segB.ts", Duration: 2.0, Sequence: 2, MediaType: "hls"},
		},
	}
	analyzer := &stubAnalyzer{}
	sender := &captureWebhookSender{}
	spyCallback := &spyCallbackClient{}
	cfg := &config.WorkerConfig{
		MonitorID:                  "mon-dedup",
		StreamURL:                  "https://www.youtube.com/watch?v=test",
		CallbackURL:                "http://example.com",
		InternalAPIKey:             "internal-key",
		WebhookURL:                 "http://example.com",
		WebhookSigningKey:          "signing-key",
		WaitingModeInitialInterval: 1 * time.Millisecond,
		WaitingModeDelayedInterval: 1 * time.Millisecond,
		ManifestFetchTimeout:       1 * time.Second,
		ManifestRefreshInterval:    1 * time.Second,
		SegmentFetchTimeout:        1 * time.Second,
		SegmentMaxBytes:            1024,
		AnalysisInterval:           1 * time.Second,
		BlackoutThreshold:          30 * time.Second,
		SilenceThreshold:           30 * time.Second,
		SilenceDBThreshold:         -50,
		DelayThreshold:             1 * time.Second,
		FFmpegPath:                 "ffmpeg",
		FFprobePath:                "ffprobe",
		YtDlpPath:                  "yt-dlp",
		StreamlinkPath:             "streamlink",
	}
	worker := NewWorkerWithDeps(cfg, &stubYtDlpClient{}, parser, analyzer, sender, spyCallback)
	worker.currentManifestURL = "http://example.com/playlist.m3u8"

	ctx := context.Background()

	// First call: processes segA (sequence=2)
	if err := worker.analyzeNewSegments(ctx); err != nil {
		t.Fatalf("first analyzeNewSegments error: %v", err)
	}
	if worker.totalSegments != 1 {
		t.Fatalf("totalSegments after first call = %d, want 1", worker.totalSegments)
	}
	if worker.lastSegmentURL != "http://example.com/segA.ts" {
		t.Fatalf("lastSegmentURL = %s, want segA.ts", worker.lastSegmentURL)
	}

	// Second call: same sequence=2, different URL → should still process
	if err := worker.analyzeNewSegments(ctx); err != nil {
		t.Fatalf("second analyzeNewSegments error: %v", err)
	}
	if worker.totalSegments != 2 {
		t.Fatalf("totalSegments after second call = %d, want 2", worker.totalSegments)
	}
	if worker.lastSegmentURL != "http://example.com/segB.ts" {
		t.Fatalf("lastSegmentURL = %s, want segB.ts", worker.lastSegmentURL)
	}
}

func TestAnalyzeLatestSegment_SameSequenceSameURL(t *testing.T) {
	// Same sequence and same URL should be skipped (normal dedup behavior).
	parser := &sequenceManifestParser{
		segments: []*manifest.Segment{
			{URL: "http://example.com/segA.ts", Duration: 2.0, Sequence: 2, MediaType: "hls"},
			{URL: "http://example.com/segA.ts", Duration: 2.0, Sequence: 2, MediaType: "hls"},
		},
	}
	analyzer := &stubAnalyzer{}
	sender := &captureWebhookSender{}
	spyCallback := &spyCallbackClient{}
	cfg := &config.WorkerConfig{
		MonitorID:                  "mon-dedup2",
		StreamURL:                  "https://www.youtube.com/watch?v=test",
		CallbackURL:                "http://example.com",
		InternalAPIKey:             "internal-key",
		WebhookURL:                 "http://example.com",
		WebhookSigningKey:          "signing-key",
		WaitingModeInitialInterval: 1 * time.Millisecond,
		WaitingModeDelayedInterval: 1 * time.Millisecond,
		ManifestFetchTimeout:       1 * time.Second,
		ManifestRefreshInterval:    1 * time.Second,
		SegmentFetchTimeout:        1 * time.Second,
		SegmentMaxBytes:            1024,
		AnalysisInterval:           1 * time.Second,
		BlackoutThreshold:          30 * time.Second,
		SilenceThreshold:           30 * time.Second,
		SilenceDBThreshold:         -50,
		DelayThreshold:             1 * time.Second,
		FFmpegPath:                 "ffmpeg",
		FFprobePath:                "ffprobe",
		YtDlpPath:                  "yt-dlp",
		StreamlinkPath:             "streamlink",
	}
	worker := NewWorkerWithDeps(cfg, &stubYtDlpClient{}, parser, analyzer, sender, spyCallback)
	worker.currentManifestURL = "http://example.com/playlist.m3u8"

	ctx := context.Background()

	// First call: processes segA
	if err := worker.analyzeNewSegments(ctx); err != nil {
		t.Fatalf("first analyzeNewSegments error: %v", err)
	}
	if worker.totalSegments != 1 {
		t.Fatalf("totalSegments after first call = %d, want 1", worker.totalSegments)
	}

	// Second call: same sequence, same URL → should be skipped
	if err := worker.analyzeNewSegments(ctx); err != nil {
		t.Fatalf("second analyzeNewSegments error: %v", err)
	}
	if worker.totalSegments != 1 {
		t.Fatalf("totalSegments after second call = %d, want 1 (should be skipped)", worker.totalSegments)
	}
}

// orderRecordingCallback records ReportStatus calls into a shared event log.
type orderRecordingCallback struct {
	spyCallbackClient
	log *[]string
}

func (o *orderRecordingCallback) ReportStatus(ctx context.Context, monitorID string, status model.MonitorStatus, update *StatusUpdate) error {
	*o.log = append(*o.log, "report:"+string(status))
	return nil
}

type orderRecordingSender struct {
	log *[]string
}

func (o *orderRecordingSender) Send(ctx context.Context, url string, payload *webhook.Payload) *webhook.SendResult {
	*o.log = append(*o.log, "webhook:"+string(payload.EventType))
	return &webhook.SendResult{Success: true, Attempts: 1}
}

// The monitoring phase must be published before stream.started is delivered,
// so the gateway's abandoned-reservation stop cannot hit a live stream.
func TestWaitingModeClaimsMonitoringBeforeStreamStarted(t *testing.T) {
	cfg := &config.WorkerConfig{
		MonitorID:                  "mon-test",
		StreamURL:                  "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		CallbackURL:                "http://example.com",
		InternalAPIKey:             "internal-key",
		WebhookURL:                 "http://example.com",
		WebhookSigningKey:          "signing-key",
		WaitingModeInitialInterval: 10 * time.Second,
		WaitingModeDelayedInterval: 10 * time.Second,
	}
	var events []string
	ytdlpClient := &stubYtDlpClient{
		isLive: true,
		info:   &ytdlp.StreamInfo{Title: "t", LiveStatus: "is_live", IsLive: true},
	}
	worker := NewWorkerWithDeps(cfg, ytdlpClient, nil, nil, &orderRecordingSender{log: &events}, &orderRecordingCallback{log: &events})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := worker.waitingMode(ctx); err != nil {
		t.Fatalf("waitingMode: %v", err)
	}

	want := []string{"report:waiting", "report:monitoring", "webhook:" + string(webhook.EventStreamStarted)}
	if len(events) != len(want) {
		t.Fatalf("events = %v, want %v", events, want)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("events = %v, want %v", events, want)
		}
	}
}

type rejectingCallback struct {
	spyCallbackClient
	calls int
	last  *StatusUpdate
}

func (r *rejectingCallback) ReportStatus(ctx context.Context, monitorID string, status model.MonitorStatus, update *StatusUpdate) error {
	r.calls++
	r.last = update
	return ErrPhaseRejected
}

// A 409 from the gateway means the monitor is already finished: the claim
// must not be retried and the worker must shut down.
func TestClaimMonitoringStopsOnPhaseRejected(t *testing.T) {
	cb := &rejectingCallback{}
	w := newTestWorkerForDetection(&captureWebhookSender{})
	w.callbackClient = cb
	w.shutdownCh = make(chan struct{})

	w.claimMonitoring(context.Background())

	if cb.calls != 1 {
		t.Errorf("ReportStatus calls = %d, want 1 (no retry after rejection)", cb.calls)
	}
	if !w.isShutdownRequested() {
		t.Error("worker did not shut down after rejection")
	}
	if cb.last == nil || cb.last.StreamStatus != string(model.StreamStatusLive) {
		t.Errorf("claim must carry stream_status=live, got %+v", cb.last)
	}
}

// windowManifestParser serves a sliding window of segments and honours the
// "after" reference like the real parser.
type windowManifestParser struct {
	mu       sync.Mutex
	segments []*manifest.Segment
	failURL  string
}

func (p *windowManifestParser) setWindow(segs ...*manifest.Segment) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.segments = segs
}

func (p *windowManifestParser) GetNewSegments(ctx context.Context, manifestURL string, after *manifest.Segment, max int) (*manifest.SegmentBatch, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	batch := &manifest.SegmentBatch{}
	for _, seg := range p.segments {
		if after == nil || seg.Sequence > after.Sequence {
			batch.Segments = append(batch.Segments, seg)
		}
	}
	if after == nil && len(batch.Segments) > 1 {
		batch.Segments = batch.Segments[len(batch.Segments)-1:]
	}
	if after != nil && len(batch.Segments) > 0 && batch.Segments[0].Sequence > after.Sequence+1 {
		batch.Skipped = batch.Segments[0].Sequence - after.Sequence - 1
	}
	return batch, nil
}

func (p *windowManifestParser) IsEndList(ctx context.Context, manifestURL string) (bool, error) {
	return false, nil
}

func (p *windowManifestParser) FetchSegment(ctx context.Context, segmentURL string) ([]byte, error) {
	if p.failURL != "" && segmentURL == p.failURL {
		return nil, fmt.Errorf("404")
	}
	return []byte("data"), nil
}

// blackAnalyzer reports every segment as fully black (and not silent).
type blackAnalyzer struct {
	stubAnalyzer
	calls int
}

func (b *blackAnalyzer) AnalyzeSegment(ctx context.Context, segmentPath string) (*ffmpeg.AnalysisResult, error) {
	b.calls++
	return &ffmpeg.AnalysisResult{
		Black:   &ffmpeg.BlackDetectResult{FullyBlack: true, BlackRatio: 1.0},
		Silence: &ffmpeg.SilenceDetectResult{},
	}, nil
}

func testSegment(seq uint64, dur float64) *manifest.Segment {
	return &manifest.Segment{
		URL:       fmt.Sprintf("http://example.com/seg%d.ts", seq),
		Duration:  dur,
		Sequence:  seq,
		MediaType: "hls",
	}
}

func TestAnalyzeNewSegments_AnalyzesAllNewSegmentsInOneCycle(t *testing.T) {
	cfg := newTestWorkerConfig()
	cfg.BlackoutThreshold = 6 * time.Second
	parser := &windowManifestParser{}
	analyzer := &blackAnalyzer{}
	sender := &captureWebhookSender{}
	w := NewWorkerWithDeps(cfg, &stubYtDlpClient{}, parser, analyzer, sender, &spyCallbackClient{})
	w.currentManifestURL = "https://example.com/manifest.m3u8"
	ctx := context.Background()

	// First cycle baselines on the latest segment only.
	parser.setWindow(testSegment(1, 2), testSegment(2, 2), testSegment(3, 2))
	if err := w.analyzeNewSegments(ctx); err != nil {
		t.Fatal(err)
	}
	if analyzer.calls != 1 || w.lastSegmentSequence != 3 {
		t.Fatalf("baseline: calls=%d lastSeq=%d, want 1 and 3", analyzer.calls, w.lastSegmentSequence)
	}

	// Three new 2s black segments appear within one interval: 2+2+2 >= 6 (+2 baseline).
	parser.setWindow(testSegment(3, 2), testSegment(4, 2), testSegment(5, 2), testSegment(6, 2))
	if err := w.analyzeNewSegments(ctx); err != nil {
		t.Fatal(err)
	}
	if analyzer.calls != 4 {
		t.Fatalf("analyzer calls = %d, want 4", analyzer.calls)
	}
	if w.lastSegmentSequence != 6 {
		t.Fatalf("lastSegmentSequence = %d, want 6", w.lastSegmentSequence)
	}
	if len(sender.calls) != 1 || sender.calls[0].EventType != webhook.EventAlertBlackout {
		t.Fatalf("expected one blackout alert, got %+v", sender.calls)
	}
	if dur := sender.calls[0].Data["duration_sec"].(float64); dur != 6.0 {
		t.Fatalf("duration_sec = %v, want 6 (alert fires as soon as threshold is reached)", dur)
	}
}

func TestAnalyzeNewSegments_GapResetsContinuity(t *testing.T) {
	cfg := newTestWorkerConfig()
	cfg.BlackoutThreshold = 3 * time.Second
	parser := &windowManifestParser{}
	analyzer := &blackAnalyzer{}
	sender := &captureWebhookSender{}
	w := NewWorkerWithDeps(cfg, &stubYtDlpClient{}, parser, analyzer, sender, &spyCallbackClient{})
	w.currentManifestURL = "https://example.com/manifest.m3u8"
	ctx := context.Background()

	parser.setWindow(testSegment(1, 2))
	if err := w.analyzeNewSegments(ctx); err != nil {
		t.Fatal(err)
	}
	if w.consecutiveBlack != 2 {
		t.Fatalf("consecutiveBlack = %v, want 2", w.consecutiveBlack)
	}

	// Segments 2-4 slid out of the window unanalyzed; the next one is seq 5.
	parser.setWindow(testSegment(5, 2))
	if err := w.analyzeNewSegments(ctx); err != nil {
		t.Fatal(err)
	}
	if w.consecutiveBlack != 2 {
		t.Fatalf("consecutiveBlack = %v, want 2 (reset by gap, not 4)", w.consecutiveBlack)
	}
	if len(sender.calls) != 0 {
		t.Fatalf("expected no alert across a gap, got %+v", sender.calls)
	}

	// Contiguous continuation reaches the threshold.
	parser.setWindow(testSegment(5, 2), testSegment(6, 2))
	if err := w.analyzeNewSegments(ctx); err != nil {
		t.Fatal(err)
	}
	if len(sender.calls) != 1 || sender.calls[0].EventType != webhook.EventAlertBlackout {
		t.Fatalf("expected blackout alert after contiguous segments, got %+v", sender.calls)
	}
}

func TestAnalyzeNewSegments_SkipsPersistentlyFailingSegment(t *testing.T) {
	cfg := newTestWorkerConfig()
	cfg.BlackoutThreshold = 60 * time.Second
	parser := &windowManifestParser{}
	analyzer := &blackAnalyzer{}
	w := NewWorkerWithDeps(cfg, &stubYtDlpClient{}, parser, analyzer, &captureWebhookSender{}, &spyCallbackClient{})
	w.currentManifestURL = "https://example.com/manifest.m3u8"
	ctx := context.Background()

	parser.setWindow(testSegment(1, 2))
	if err := w.analyzeNewSegments(ctx); err != nil {
		t.Fatal(err)
	}

	parser.failURL = testSegment(2, 2).URL
	parser.setWindow(testSegment(1, 2), testSegment(2, 2), testSegment(3, 2))
	for i := 1; i < maxSegmentFailures; i++ {
		if err := w.analyzeNewSegments(ctx); err == nil {
			t.Fatalf("attempt %d: expected error", i)
		}
		if w.lastSegmentSequence != 1 {
			t.Fatalf("position advanced too early: %d", w.lastSegmentSequence)
		}
	}
	// Final failure: gap recorded, newer segment 3 analyzed in the same cycle.
	if err := w.analyzeNewSegments(ctx); err != nil {
		t.Fatalf("expected failing segment to be skipped, got %v", err)
	}
	if w.lastSegmentSequence != 3 {
		t.Fatalf("lastSegmentSequence = %d, want 3", w.lastSegmentSequence)
	}
	if w.consecutiveBlack != 2 {
		t.Fatalf("consecutiveBlack = %v, want 2 (reset by gap)", w.consecutiveBlack)
	}
	// Skipped as the newest segment: error state must persist until a success.
	parser.setWindow(testSegment(3, 2), testSegment(4, 2))
	parser.failURL = testSegment(4, 2).URL
	for i := 0; i < maxSegmentFailures; i++ {
		_ = w.analyzeNewSegments(ctx)
	}
	if err := w.analyzeNewSegments(ctx); err == nil {
		t.Fatal("expected error to persist after the last segment was skipped")
	}
	parser.failURL = ""
	parser.setWindow(testSegment(3, 2), testSegment(4, 2), testSegment(5, 2))
	if err := w.analyzeNewSegments(ctx); err != nil {
		t.Fatalf("expected recovery after successful analysis, got %v", err)
	}
}

func TestAnalyzeNewSegments_StopsBatchOnWebhookFailure(t *testing.T) {
	cfg := newTestWorkerConfig()
	cfg.BlackoutThreshold = 1 * time.Second
	parser := &windowManifestParser{}
	analyzer := &blackAnalyzer{}
	sender := &failingWebhookSender{}
	w := NewWorkerWithDeps(cfg, &stubYtDlpClient{}, parser, analyzer, sender, &spyCallbackClient{})
	w.currentManifestURL = "https://example.com/manifest.m3u8"
	w.lastSegmentSequence = 0
	w.lastSegmentURL = "http://example.com/seg0.ts"

	parser.setWindow(testSegment(1, 2), testSegment(2, 2), testSegment(3, 2))
	if err := w.analyzeNewSegments(context.Background()); err == nil {
		t.Fatal("expected webhook delivery error")
	}
	if analyzer.calls != 1 {
		t.Fatalf("analyzer calls = %d, want 1 (batch must stop after failure)", analyzer.calls)
	}
}
