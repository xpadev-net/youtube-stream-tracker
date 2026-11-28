package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/xpadev-net/youtube-stream-tracker/internal/config"
	"github.com/xpadev-net/youtube-stream-tracker/internal/ffmpeg"
	"github.com/xpadev-net/youtube-stream-tracker/internal/log"
	"github.com/xpadev-net/youtube-stream-tracker/internal/manifest"
	"github.com/xpadev-net/youtube-stream-tracker/internal/model"
	"github.com/xpadev-net/youtube-stream-tracker/internal/webhook"
	"github.com/xpadev-net/youtube-stream-tracker/internal/ytdlp"
)

// State represents the worker's current state.
type State string

const (
	StateWaiting    State = "waiting"
	StateMonitoring State = "monitoring"
	StateCompleted  State = "completed"
	StateError      State = "error"
)

// suspensionAlertThreshold is the duration without new segments before
// a stream.suspended alert is fired.
const suspensionAlertThreshold = 10 * time.Second

// maxSegmentsPerCycle caps how many unanalyzed segments are processed in one
// analysis cycle. Segments beyond the cap are treated as missed.
const maxSegmentsPerCycle = 10

// maxSegmentFailures is how many consecutive cycles a single segment may fail
// (fetch/save/analyze) before it is skipped as a gap.
const maxSegmentFailures = 3

// WebhookSender provides webhook delivery.
type WebhookSender interface {
	Send(ctx context.Context, url string, payload *webhook.Payload) *webhook.SendResult
}

// ManifestParser provides manifest parsing operations.
type ManifestParser interface {
	GetNewSegments(ctx context.Context, manifestURL string, after *manifest.Segment, maxSegments int) (*manifest.SegmentBatch, error)
	FetchSegment(ctx context.Context, segmentURL string) ([]byte, error)
}

// SegmentAnalyzer provides segment analysis operations.
type SegmentAnalyzer interface {
	EnsureTmpDir() error
	CleanupMonitor(monitorID string) error
	SaveSegment(monitorID string, data []byte) (string, error)
	CleanupSegment(segmentPath string) error
	AnalyzeSegment(ctx context.Context, segmentPath string) (*ffmpeg.AnalysisResult, error)
}

// CallbackReporter provides gateway internal API operations.
type CallbackReporter interface {
	ReportStatus(ctx context.Context, monitorID string, status model.MonitorStatus, update *StatusUpdate) error
}

// YtDlpClient provides stream status and manifest lookup.
type YtDlpClient interface {
	IsStreamLive(ctx context.Context, streamURL string) (bool, *ytdlp.StreamInfo, error)
	GetManifestURL(ctx context.Context, streamURL string) (string, error)
}

// Worker monitors a single YouTube stream.
type Worker struct {
	cfg            *config.WorkerConfig
	ytdlpClient    YtDlpClient
	manifestParser ManifestParser
	analyzer       SegmentAnalyzer
	webhookSender  WebhookSender
	callbackClient CallbackReporter

	// State
	mu                  sync.Mutex
	leftWaiting         bool // the gateway has recorded a phase beyond "waiting"
	finalReported       bool // a terminal phase was reported to the gateway
	state               State
	streamStatus        model.StreamStatus
	currentManifestURL  string
	lastSegmentSequence uint64
	lastSegmentURL      string
	segmentErrorStart   *time.Time
	segmentErrorSent    bool
	segmentErrorChecked time.Time
	segmentAlertSent    bool  // alert.segment_error was sent for the current error run
	fatalErr            error // set when a helper decided the monitor must end in error
	lastLiveCheck       time.Time
	lastSegmentInfo     *manifest.Segment
	lastNewSegmentTime  time.Time
	suspendedAlertSent  bool
	manifestURLChanged  bool

	skippedSegmentErr   error // last error of a skipped segment; cleared by a successful analysis
	failingSegmentURL   string
	failingSegmentCount int

	// Analysis state
	blackoutStart      *time.Time
	silenceStart       *time.Time
	totalSegments      int
	blackoutEvents     int
	silenceEvents      int
	blackoutAlertSent  bool
	silenceAlertSent   bool
	consecutiveBlack   float64
	consecutiveSilence float64

	// Shutdown state
	shutdownRequested bool
	shutdownCh        chan struct{}
	cancelWork        context.CancelFunc

	// Metadata for webhooks
	metadata json.RawMessage

	// Webhook retry outbox (see outbox.go)
	outboxMu             sync.Mutex
	outbox               []*outboxJob
	outboxRunning        bool
	outboxDone           chan struct{}
	outboxCtx            context.Context
	outboxCancel         context.CancelFunc
	outboxFlush          chan struct{}
	terminalDrainTimeout time.Duration
	analysisGrace        time.Duration
	flushOnce            sync.Once
	webhookDropped       int
	webhookRetryBase     time.Duration
	webhookRetryMax      time.Duration
	webhookRetryMaxAge   time.Duration

	// Continuous-failure policy (see failures.go)
	failureWindow    time.Duration // give up after this long without any success
	failureBackoff   time.Duration // initial retry wait after a failure
	failureBackoffMx time.Duration // cap of the retry wait
	permanentWindow  time.Duration // tolerate private/unavailable errors this long (longer with a reservation)
}

// NewWorker creates a new worker.
func NewWorker(cfg *config.WorkerConfig) *Worker {
	return NewWorkerWithDeps(cfg, nil, nil, nil, nil, nil)
}

// NewWorkerWithDeps creates a worker with injectable dependencies for tests.
func NewWorkerWithDeps(
	cfg *config.WorkerConfig,
	ytdlpClient YtDlpClient,
	manifestParser ManifestParser,
	analyzer SegmentAnalyzer,
	webhookSender WebhookSender,
	callbackClient CallbackReporter,
) *Worker {
	if ytdlpClient == nil {
		ytdlpClient = ytdlp.NewClient(cfg.YtDlpPath, cfg.StreamlinkPath, cfg.HTTPProxy, cfg.HTTPSProxy)
	}
	if manifestParser == nil {
		manifestParser = manifest.NewParserWithLimit(cfg.ManifestFetchTimeout, cfg.SegmentFetchTimeout, cfg.SegmentMaxBytes, cfg.ManifestMaxBytes)
	}
	if analyzer == nil {
		analyzer = ffmpeg.NewAnalyzer(cfg.FFmpegPath, cfg.FFprobePath, "/tmp/segments", cfg.SilenceDBThreshold)
	}
	if webhookSender == nil {
		webhookSender = webhook.NewSender(cfg.WebhookSigningKey)
	}
	if callbackClient == nil {
		callbackClient = NewCallbackClient(cfg.CallbackURL, cfg.InternalAPIKey)
	}
	outboxCtx, outboxCancel := context.WithCancel(context.Background())
	return &Worker{
		outboxCtx:            outboxCtx,
		outboxCancel:         outboxCancel,
		outboxFlush:          make(chan struct{}),
		webhookRetryBase:     defaultWebhookRetryBase,
		webhookRetryMax:      defaultWebhookRetryMax,
		webhookRetryMaxAge:   defaultWebhookRetryMaxAge,
		terminalDrainTimeout: defaultTerminalDrainTimeout,
		analysisGrace:        shutdownAnalysisGrace,
		failureWindow:        defaultFailureWindow,
		failureBackoff:       defaultFailureBackoff,
		failureBackoffMx:     defaultFailureBackoffMax,
		permanentWindow:      defaultPermanentWindow,
		cfg:                  cfg,
		ytdlpClient:          ytdlpClient,
		manifestParser:       manifestParser,
		analyzer:             analyzer,
		webhookSender:        webhookSender,
		callbackClient:       callbackClient,
		state:                StateWaiting,
		streamStatus:         model.StreamStatusUnknown,
		shutdownCh:           make(chan struct{}),
	}
}

// shutdownAnalysisGrace is how long an in-flight segment analysis may keep
// running after SIGTERM. Shutdown budget within the 60s grace period:
// analysis <=10s + stopped report <=5s + webhook flush <=20s.
const shutdownAnalysisGrace = 10 * time.Second

// Run starts the worker's main loop.
func (w *Worker) Run(ctx context.Context) error {
	log.Info("worker starting",
		zap.String("monitor_id", w.cfg.MonitorID),
		zap.String("stream_url", w.cfg.StreamURL),
	)

	// Give queued webhooks a last delivery attempt before exiting.
	defer w.outboxCancel()
	defer w.drainWebhooks(webhookDrainTimeout)

	// Ensure temp directory exists
	if err := w.analyzer.EnsureTmpDir(); err != nil {
		return fmt.Errorf("ensure tmp dir: %w", err)
	}
	defer func() {
		if err := w.analyzer.CleanupMonitor(w.cfg.MonitorID); err != nil {
			log.Warn("failed to cleanup monitor temp files", zap.Error(err))
		}
	}()

	workCtx, cancelWork := context.WithCancel(ctx)
	w.mu.Lock()
	w.cancelWork = cancelWork
	w.mu.Unlock()
	defer cancelWork()
	go func() {
		<-ctx.Done()
		if w.requestShutdown() {
			log.Info("shutdown requested")
		}
	}()

	// Main loop
	for {
		if w.isShutdownRequested() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err := w.gracefulShutdown(shutdownCtx)
			cancel()
			return err
		}

		switch w.getState() {
		case StateWaiting:
			if err := w.waitingMode(workCtx); err != nil {
				log.Error("waiting mode error", zap.Error(err))
				w.transitionToError(workCtx, err.Error())
				return err
			}
		case StateMonitoring:
			if err := w.monitoringMode(workCtx); err != nil {
				log.Error("monitoring mode error", zap.Error(err))
				w.transitionToError(workCtx, err.Error())
				return err
			}
		case StateCompleted:
			log.Info("monitoring completed")
			w.finishTerminal(model.StatusCompleted)
			return nil
		case StateError:
			w.finishTerminal(model.StatusError)
			return fmt.Errorf("worker in error state")
		}
	}
}

// waitingMode checks if the stream is live and waits if not.
func (w *Worker) waitingMode(ctx context.Context) error {
	log.Info("entering waiting mode")
	w.reportStatus(ctx, model.StatusWaiting, nil)

	interval := w.cfg.WaitingModeInitialInterval
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var failures failureTracker

	// Check if delayed alert should be sent
	delayAlertSent := false
	firstCheck := true

	for {
		if w.getState() == StateError {
			return fmt.Errorf("worker in error state")
		}
		if w.isShutdownRequested() {
			log.Info("shutdown requested, leaving waiting mode")
			return nil
		}

		// Perform the first check immediately; subsequent checks wait
		// for the ticker interval to avoid hammering yt-dlp.
		if !firstCheck {
			select {
			case <-w.shutdownCh:
				log.Info("shutdown requested, leaving waiting mode")
				return nil
			case <-ticker.C:
			}
		}
		firstCheck = false

		isLive, info, err := w.ytdlpClient.IsStreamLive(ctx, w.cfg.StreamURL)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			wait, fatal := failures.record(err, w.failureWindow, w.failureBackoff, w.failureBackoffMx, w.permanentGiveUpAt)
			if fatal != nil {
				log.Error("giving up waiting for stream", zap.Error(fatal))
				return fatal
			}
			log.Warn("failed to check stream status",
				zap.Int("consecutive_failures", failures.count),
				zap.Duration("retry_in", wait),
				zap.Error(err),
			)
			ticker.Reset(wait)
			continue
		}
		if failures.count > 0 {
			failures.reset()
			ticker.Reset(interval)
		}

		// Update stream status
		if isLive {
			w.mu.Lock()
			w.streamStatus = model.StreamStatusLive
			w.mu.Unlock()

			// Claim "monitoring" with the gateway BEFORE announcing the
			// stream: the gateway's abandoned-reservation stop only applies
			// to waiting monitors, so publishing the phase first means a
			// slow stream.started delivery cannot get a live stream stopped.
			w.claimMonitoring(ctx)

			// Send stream started event
			title := ""
			if info != nil {
				title = info.Title
			}
			w.sendWebhook(ctx, webhook.EventStreamStarted, map[string]interface{}{
				"title": title,
			})

			// Transition to monitoring
			w.setState(StateMonitoring)
			log.Info("stream is live, transitioning to monitoring mode")
			return nil
		}

		// Check for scheduled start delay
		if w.cfg.ScheduledStartTime != nil && time.Now().After(*w.cfg.ScheduledStartTime) {
			if interval != w.cfg.WaitingModeDelayedInterval {
				interval = w.cfg.WaitingModeDelayedInterval
				ticker.Reset(interval)
			}
		}
		if w.cfg.ScheduledStartTime != nil && !delayAlertSent {
			threshold := w.cfg.ScheduledStartTime.Add(w.cfg.DelayThreshold)
			if time.Now().After(threshold) {
				delay := time.Since(*w.cfg.ScheduledStartTime)
				w.sendWebhook(ctx, webhook.EventStreamDelayed, map[string]interface{}{
					"scheduled_start_time": w.cfg.ScheduledStartTime.Format(time.RFC3339),
					"delay_sec":            int(delay.Seconds()),
					"tolerance_sec":        int(w.cfg.DelayThreshold.Seconds()),
				})
				delayAlertSent = true
			}
		}

		// Update status based on info
		if info != nil {
			switch info.LiveStatus {
			case "is_upcoming":
				w.mu.Lock()
				w.streamStatus = model.StreamStatusScheduled
				w.mu.Unlock()
			case "was_live", "not_live":
				// Stream ended before we could monitor it
				w.mu.Lock()
				w.streamStatus = model.StreamStatusEnded
				w.mu.Unlock()
				w.sendWebhook(ctx, webhook.EventStreamEnded, map[string]interface{}{
					"reason": info.LiveStatus,
				})
				w.setState(StateCompleted)
				w.finishTerminal(model.StatusCompleted)
				return nil
			}
		}

		liveStatus := "unknown"
		if info != nil {
			liveStatus = info.LiveStatus
		}
		log.Debug("stream not yet live, continuing to wait",
			zap.String("live_status", liveStatus),
		)
	}
}

// claimMonitoring reports the monitoring phase to the gateway, retrying a few
// times on failure. It is best effort: if every attempt fails the worker still
// proceeds (monitoringMode reports the phase again).
func (w *Worker) claimMonitoring(ctx context.Context) {
	const attempts = 3
	// Carrying stream_status=live gives the gateway evidence that the stream
	// started even if it never records the phase, so its abandoned-reservation
	// stop leaves this monitor alone.
	live := &StatusUpdate{StreamStatus: string(model.StreamStatusLive)}
	for i := 0; i < attempts; i++ {
		err := w.callbackClient.ReportStatus(ctx, w.cfg.MonitorID, model.StatusMonitoring, live)
		if err == nil {
			w.markLeftWaiting()
			return
		}
		if w.handlePhaseRejected(err) {
			return
		}
		log.Warn("failed to claim monitoring phase", zap.Int("attempt", i+1), zap.Error(err))
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(i+1) * 200 * time.Millisecond):
		}
	}
}

// monitoringMode performs segment analysis.
func (w *Worker) monitoringMode(ctx context.Context) error {
	log.Info("entering monitoring mode")
	w.reportStatus(ctx, model.StatusMonitoring, nil)

	// Get initial manifest URL
	manifestURL, err := w.getInitialManifestURL(ctx)
	if err != nil {
		return fmt.Errorf("get manifest URL: %w", err)
	}
	if manifestURL == "" { // shutdown requested while retrying
		return nil
	}
	w.mu.Lock()
	w.currentManifestURL = manifestURL
	w.mu.Unlock()

	log.Info("got manifest URL", zap.String("url", manifestURL))

	w.mu.Lock()
	w.lastNewSegmentTime = time.Now()
	w.mu.Unlock()

	manifestRefreshTicker := time.NewTicker(w.cfg.ManifestRefreshInterval)
	defer manifestRefreshTicker.Stop()

	for {
		if w.getState() == StateError {
			return fmt.Errorf("worker in error state")
		}
		if w.isShutdownRequested() {
			log.Info("shutdown requested, stopping new analysis")
			return nil
		}
		start := time.Now()
		if err := w.checkLiveStatus(ctx); err != nil {
			return err
		}
		if w.getState() == StateCompleted {
			return nil
		}
		for {
			select {
			case <-w.shutdownCh:
				log.Info("shutdown requested, stopping manifest refresh")
				return nil
			case <-manifestRefreshTicker.C:
				newURL, err := w.ytdlpClient.GetManifestURL(ctx, w.cfg.StreamURL)
				if err != nil {
					log.Warn("failed to refresh manifest URL", zap.Error(err))
				} else {
					w.mu.Lock()
					if w.currentManifestURL != newURL {
						w.manifestURLChanged = true
					}
					w.currentManifestURL = newURL
					w.mu.Unlock()
				}
			default:
				goto Analyze
			}
		}
	Analyze:
		if w.isShutdownRequested() {
			log.Info("shutdown requested, skipping analysis cycle")
			return nil
		}
		if err := w.analyzeNewSegments(ctx); err != nil {
			if w.isShutdownRequested() {
				log.Warn("segment analysis interrupted by shutdown", zap.Error(err))
				return nil
			}
			log.Warn("segment analysis failed", zap.Error(err))
			if w.handleSegmentError(ctx, err) {
				if w.getState() == StateError {
					return w.takeFatalErr()
				}
				w.finishTerminal(model.StatusCompleted)
				return nil
			}
		} else {
			w.clearSegmentError()
		}

		elapsed := time.Since(start)
		if remaining := w.cfg.AnalysisInterval - elapsed; remaining > 0 {
			timer := time.NewTimer(remaining)
			select {
			case <-w.shutdownCh:
				timer.Stop()
				log.Info("shutdown requested, stopping analysis wait")
				return nil
			case <-timer.C:
			}
		}
	}
}

// checkSuspension sends a stream.suspended webhook when no new segments
// have appeared for longer than suspensionAlertThreshold.
func (w *Worker) checkSuspension(ctx context.Context) {
	w.mu.Lock()
	stale := time.Since(w.lastNewSegmentTime)
	shouldSend := stale >= suspensionAlertThreshold && !w.suspendedAlertSent
	if shouldSend {
		w.suspendedAlertSent = true
	}
	w.mu.Unlock()
	if shouldSend {
		w.sendWebhook(ctx, webhook.EventStreamSuspended, nil)
	}
}

// analyzeNewSegments fetches and analyzes every segment that appeared since
// the last analyzed one (up to maxSegmentsPerCycle), in playback order, so that
// blackout/silence durations reflect contiguous analyzed media.
func (w *Worker) analyzeNewSegments(ctx context.Context) error {
	w.mu.Lock()
	manifestURL := w.currentManifestURL
	var after *manifest.Segment
	if !w.manifestURLChanged && w.lastSegmentURL != "" {
		after = &manifest.Segment{Sequence: w.lastSegmentSequence, URL: w.lastSegmentURL}
	}
	w.mu.Unlock()

	if w.isShutdownRequested() {
		log.Info("shutdown requested, skip fetching new segment")
		return nil
	}

	// A single playlist fetch yields both the end-of-stream flag and the
	// new segments.
	batch, err := w.manifestParser.GetNewSegments(ctx, manifestURL, after, maxSegmentsPerCycle)
	if err != nil {
		return fmt.Errorf("get new segments: %w", err)
	}
	if batch.Ended {
		w.sendWebhook(ctx, webhook.EventStreamEnded, map[string]interface{}{
			"reason": "endlist_detected",
		})
		w.setState(StateCompleted)
		return nil
	}

	if len(batch.Segments) == 0 {
		w.checkSuspension(ctx)
		return w.pendingSkippedErr()
	}

	if batch.Skipped > 0 {
		log.Warn("segments were missed between analysis cycles",
			zap.Uint64("skipped", batch.Skipped),
			zap.Uint64("next_sequence", batch.Segments[0].Sequence),
		)
		w.resetContinuityOnGap()
	}

	for _, segment := range batch.Segments {
		// A manifest URL change re-baselines tracking on the first segment only.
		w.mu.Lock()
		isRebaseline := w.manifestURLChanged
		w.manifestURLChanged = false
		w.mu.Unlock()

		if err := w.analyzeSegment(ctx, segment, isRebaseline); err != nil {
			if !w.giveUpOnSegment(segment, err) {
				return err
			}
			// Persistently failing segment: record a gap and move on.
			continue
		}
		w.mu.Lock()
		w.failingSegmentURL = ""
		w.failingSegmentCount = 0
		w.skippedSegmentErr = nil
		w.mu.Unlock()
		if w.isShutdownRequested() {
			return nil
		}
	}
	return w.pendingSkippedErr()
}

// pendingSkippedErr keeps the segment-error state alive (so alert.segment_error
// can fire) until a segment is successfully analyzed after one was skipped.
func (w *Worker) pendingSkippedErr() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.skippedSegmentErr != nil {
		return fmt.Errorf("segment skipped after repeated failures: %w", w.skippedSegmentErr)
	}
	return nil
}

// giveUpOnSegment counts consecutive failures of the same segment. After
// maxSegmentFailures it advances the analysis position past the segment (a gap)
// so newer media is not blocked behind it, and reports true.
func (w *Worker) giveUpOnSegment(segment *manifest.Segment, cause error) bool {
	w.mu.Lock()
	if w.failingSegmentURL != segment.URL {
		w.failingSegmentURL = segment.URL
		w.failingSegmentCount = 0
	}
	w.failingSegmentCount++
	if w.failingSegmentCount < maxSegmentFailures {
		w.mu.Unlock()
		return false
	}
	w.lastSegmentSequence = segment.Sequence
	w.lastSegmentURL = segment.URL
	w.failingSegmentURL = ""
	w.failingSegmentCount = 0
	w.skippedSegmentErr = cause
	w.mu.Unlock()

	log.Warn("giving up on persistently failing segment, treating as gap",
		zap.Uint64("sequence", segment.Sequence),
		zap.Error(cause),
	)
	w.resetContinuityOnGap()
	return true
}

// resetContinuityOnGap resets in-progress blackout/silence counters because
// the skipped segments cannot be assumed to be continuous with later ones.
// Counters of an already alerted condition are kept: whether it recovered
// during the gap is unknown, and recovery is reported on the next clean segment.
func (w *Worker) resetContinuityOnGap() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.blackoutAlertSent {
		w.consecutiveBlack = 0
		w.blackoutStart = nil
	}
	if !w.silenceAlertSent {
		w.consecutiveSilence = 0
		w.silenceStart = nil
	}
}

// analyzeSegment downloads and analyzes a single segment.
func (w *Worker) analyzeSegment(ctx context.Context, segment *manifest.Segment, isRebaseline bool) error {
	w.mu.Lock()
	w.lastSegmentInfo = segment
	w.mu.Unlock()

	log.Debug("analyzing segment",
		zap.Uint64("sequence", segment.Sequence),
		zap.Float64("duration", segment.Duration),
	)

	// Download segment
	data, err := w.manifestParser.FetchSegment(ctx, segment.URL)
	if err != nil {
		return fmt.Errorf("fetch segment: %w", err)
	}
	if w.isShutdownRequested() {
		log.Info("shutdown requested, skip analyzing segment")
		return nil
	}

	// Save segment to temp file
	segmentPath, err := w.analyzer.SaveSegment(w.cfg.MonitorID, data)
	if err != nil {
		return fmt.Errorf("save segment: %w", err)
	}
	defer func() {
		if err := w.analyzer.CleanupSegment(segmentPath); err != nil {
			log.Warn("failed to cleanup segment file", zap.Error(err))
		}
	}()

	// Analyze segment; allow in-flight ffmpeg work to finish even if shutdown is requested.
	// It is cancelled shutdownAnalysisGrace after shutdown is requested so
	// that the worker still fits in the Pod's termination grace period.
	analysisCtx, cancelAnalysis := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelAnalysis()
	go func() {
		select {
		case <-w.shutdownCh:
			t := time.NewTimer(w.analysisGrace)
			defer t.Stop()
			select {
			case <-t.C:
				cancelAnalysis()
			case <-analysisCtx.Done():
			}
		case <-analysisCtx.Done():
		}
	}()
	result, err := w.analyzer.AnalyzeSegment(analysisCtx, segmentPath)
	if err != nil {
		return fmt.Errorf("analyze segment: %w", err)
	}

	// Update state
	w.mu.Lock()
	w.lastSegmentSequence = segment.Sequence
	w.lastSegmentURL = segment.URL
	w.totalSegments++
	if isRebaseline {
		// Manifest URL changed — re-baseline segment tracking without
		// triggering a false stream.resumed or resetting the suspension timer.
		w.mu.Unlock()
	} else {
		wasSuspended := w.suspendedAlertSent
		w.lastNewSegmentTime = time.Now()
		w.suspendedAlertSent = false
		w.mu.Unlock()

		if wasSuspended {
			w.sendWebhook(ctx, webhook.EventStreamResumed, nil)
		}
	}

	// Process results
	w.processBlackDetection(ctx, result.Black, segment.Duration)
	w.processSilenceDetection(ctx, result.Silence, segment.Duration)

	// Report status update
	w.reportStatusUpdate(ctx)

	return nil
}

// processBlackDetection handles blackout detection results.
func (w *Worker) processBlackDetection(ctx context.Context, result *ffmpeg.BlackDetectResult, segmentDuration float64) {
	var (
		sendEvent bool
		eventType webhook.EventType
		data      map[string]interface{}
	)

	w.mu.Lock()
	if result.FullyBlack {
		w.consecutiveBlack += segmentDuration
		if w.blackoutStart == nil {
			now := time.Now()
			w.blackoutStart = &now
		}
		if !w.blackoutAlertSent && w.consecutiveBlack >= w.cfg.BlackoutThreshold.Seconds() {
			w.blackoutEvents++
			w.blackoutAlertSent = true
			startTime := *w.blackoutStart
			duration := w.consecutiveBlack
			thresholdSec := int(w.cfg.BlackoutThreshold.Seconds())
			segmentInfo := w.segmentInfoPayload()
			sendEvent = true
			eventType = webhook.EventAlertBlackout
			data = map[string]interface{}{
				"duration_sec":  duration,
				"started_at":    startTime.Format(time.RFC3339),
				"threshold_sec": thresholdSec,
			}
			if segmentInfo != nil {
				data["segment_info"] = segmentInfo
			}
		}
	} else {
		if w.blackoutAlertSent && w.blackoutStart != nil {
			startTime := *w.blackoutStart
			totalDuration := w.consecutiveBlack
			w.blackoutAlertSent = false
			sendEvent = true
			eventType = webhook.EventAlertBlackoutRecovered
			data = map[string]interface{}{
				"total_duration_sec": totalDuration,
				"started_at":         startTime.Format(time.RFC3339),
				"recovered_at":       time.Now().Format(time.RFC3339),
			}
		}
		w.consecutiveBlack = 0
		w.blackoutStart = nil
	}
	w.mu.Unlock()

	if sendEvent {
		w.sendWebhook(ctx, eventType, data)
	}
}

// processSilenceDetection handles silence detection results.
func (w *Worker) processSilenceDetection(ctx context.Context, result *ffmpeg.SilenceDetectResult, segmentDuration float64) {
	var (
		sendEvent bool
		eventType webhook.EventType
		data      map[string]interface{}
	)

	w.mu.Lock()
	if result.FullySilent {
		w.consecutiveSilence += segmentDuration

		if w.silenceStart == nil {
			now := time.Now()
			w.silenceStart = &now
		}

		if !w.silenceAlertSent && w.consecutiveSilence >= w.cfg.SilenceThreshold.Seconds() {
			w.silenceEvents++
			w.silenceAlertSent = true
			startTime := *w.silenceStart
			duration := w.consecutiveSilence
			thresholdSec := int(w.cfg.SilenceThreshold.Seconds())
			segmentInfo := w.segmentInfoPayload()
			sendEvent = true
			eventType = webhook.EventAlertSilence
			data = map[string]interface{}{
				"duration_sec":  duration,
				"started_at":    startTime.Format(time.RFC3339),
				"threshold_sec": thresholdSec,
			}
			if segmentInfo != nil {
				data["segment_info"] = segmentInfo
			}
		}
	} else {
		if w.silenceAlertSent && w.silenceStart != nil {
			startTime := *w.silenceStart
			totalDuration := w.consecutiveSilence
			w.silenceAlertSent = false
			sendEvent = true
			eventType = webhook.EventAlertSilenceRecovered
			data = map[string]interface{}{
				"total_duration_sec": totalDuration,
				"started_at":         startTime.Format(time.RFC3339),
				"recovered_at":       time.Now().Format(time.RFC3339),
			}
		}
		w.consecutiveSilence = 0
		w.silenceStart = nil
	}
	w.mu.Unlock()

	if sendEvent {
		w.sendWebhook(ctx, eventType, data)
	}
}

// handleSegmentError handles segment fetch/analysis errors.
func (w *Worker) handleSegmentError(ctx context.Context, err error) bool {
	w.mu.Lock()
	if w.state == StateCompleted {
		w.mu.Unlock()
		return true
	}

	if w.segmentErrorStart == nil {
		now := time.Now()
		w.segmentErrorStart = &now
		w.segmentErrorSent = false
		w.segmentAlertSent = false
		w.segmentErrorChecked = time.Time{}
	}

	// Alert once after 60s of errors, then keep re-checking whether the stream
	// is still live every segmentErrorRecheckInterval while errors persist, so
	// a stream that ended during the outage is not monitored forever.
	// If the liveness check itself fails before the alert went out, retry it
	// soon (segmentAlertRetryInterval) rather than waiting for the long recheck.
	sinceChecked := time.Since(w.segmentErrorChecked)
	alertDue := time.Since(*w.segmentErrorStart) >= 60*time.Second && !w.segmentAlertSent &&
		sinceChecked >= segmentAlertRetryInterval
	recheckDue := w.segmentAlertSent && sinceChecked >= segmentErrorRecheckInterval
	if alertDue || recheckDue {
		w.segmentErrorSent = true
		w.segmentErrorChecked = time.Now()
		sendAlert := !w.segmentAlertSent
		w.mu.Unlock()

		isLive, _, checkErr := w.ytdlpClient.IsStreamLive(ctx, w.cfg.StreamURL)
		if checkErr != nil {
			log.Warn("failed to check stream status during segment error", zap.Error(checkErr))
			if ytdlp.IsPermanentError(checkErr) {
				w.mu.Lock()
				w.state = StateError
				w.fatalErr = fmt.Errorf("stream is unavailable: %w", checkErr)
				w.mu.Unlock()
				return true
			}
			return false
		}
		if !isLive {
			w.sendWebhook(ctx, webhook.EventStreamEnded, map[string]interface{}{
				"reason": "segment_error_threshold",
			})
			w.setState(StateCompleted)
			return true
		}

		if sendAlert {
			w.mu.Lock()
			w.segmentAlertSent = true
			w.mu.Unlock()
			w.sendWebhook(ctx, webhook.EventAlertSegmentError, map[string]interface{}{
				"error":        err.Error(),
				"duration_sec": 60,
			})
		}
		return false
	}

	w.mu.Unlock()
	return false
}

// clearSegmentError clears the segment error state.
func (w *Worker) clearSegmentError() {
	w.mu.Lock()
	w.segmentErrorStart = nil
	w.segmentErrorSent = false
	w.segmentAlertSent = false
	w.mu.Unlock()
}

// sendWebhook sends a webhook notification.
func (w *Worker) sendWebhook(ctx context.Context, eventType webhook.EventType, data map[string]interface{}) {
	if data == nil {
		data = map[string]interface{}{}
	}
	payload := &webhook.Payload{
		EventType: eventType,
		MonitorID: w.cfg.MonitorID,
		StreamURL: w.cfg.StreamURL,
		Timestamp: time.Now(),
		Data:      data,
		Metadata:  w.metadata,
	}

	job := &outboxJob{eventType: eventType, payload: payload, enqueued: payload.Timestamp}

	// Earlier events are still being retried (or the worker is shutting down
	// and cannot make a fresh request): queue the event so that it is delivered
	// in order and picked up by the final flush.
	if w.outboxPending() || ctx.Err() != nil {
		w.queueFailedWebhook(job, nil)
		return
	}

	result := w.webhookSender.Send(ctx, w.cfg.WebhookURL, payload)
	if result.Success {
		log.Info("webhook delivered",
			zap.String("event_type", string(eventType)),
			zap.Int("attempts", result.Attempts),
		)
		return
	}

	if result.Permanent {
		log.Error("webhook rejected with non-retryable status; dropping event",
			zap.String("event_type", string(eventType)),
			zap.Int("status_code", result.StatusCode),
			zap.String("error", result.Error),
		)
		return
	}
	log.Error("webhook delivery failed; will keep retrying in the background and continue monitoring",
		zap.String("event_type", string(eventType)),
		zap.Int("attempts", result.Attempts),
		zap.String("error", result.Error),
	)
	w.queueFailedWebhook(job, result)
}

// queueFailedWebhook hands an undelivered event to the retry outbox. A failed
// delivery never stops monitoring; it is only recorded in the logs.
func (w *Worker) queueFailedWebhook(job *outboxJob, _ *webhook.SendResult) {
	if !w.enqueueWebhook(job) {
		log.Error("webhook outbox full; dropping event",
			zap.String("event_type", string(job.eventType)),
		)
	}
}

func (w *Worker) shouldCheckLive() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if time.Since(w.lastLiveCheck) < 5*time.Minute {
		return false
	}
	w.lastLiveCheck = time.Now()
	return true
}

func (w *Worker) segmentInfoPayload() map[string]interface{} {
	if w.lastSegmentInfo == nil {
		return nil
	}
	return map[string]interface{}{
		"sequence": w.lastSegmentInfo.Sequence,
		"duration": w.lastSegmentInfo.Duration,
	}
}

func (w *Worker) checkLiveStatus(ctx context.Context) error {
	if !w.shouldCheckLive() {
		return nil
	}
	isLive, _, err := w.ytdlpClient.IsStreamLive(ctx, w.cfg.StreamURL)
	if err != nil {
		log.Warn("failed to check stream status", zap.Error(err))
		return nil
	}
	if !isLive {
		w.sendWebhook(ctx, webhook.EventStreamEnded, map[string]interface{}{
			"reason": "stream_no_longer_live",
		})
		w.setState(StateCompleted)
	}
	return nil
}

// reportStatus reports the current status to the gateway.
func (w *Worker) reportStatus(ctx context.Context, status model.MonitorStatus, stats *StatusUpdate) {
	if err := w.callbackClient.ReportStatus(ctx, w.cfg.MonitorID, status, stats); err != nil {
		if w.handlePhaseRejected(err) {
			return
		}
		log.Warn("failed to report status to gateway", zap.Error(err))
		return
	}
	if status != model.StatusWaiting {
		w.markLeftWaiting()
	}
}

// handlePhaseRejected reports whether err is the gateway refusing a status
// report because the monitor is already terminal (e.g. the gateway stopped an
// expired reservation). The gateway's decision is final, so the worker stops
// instead of carrying on with a monitor that no longer exists in practice.
func (w *Worker) handlePhaseRejected(err error) bool {
	if !errors.Is(err, ErrPhaseRejected) {
		return false
	}
	log.Warn("gateway rejected status report; monitor is already finished, shutting down")
	w.requestShutdown()
	return true
}

// reportStatusUpdate reports statistics update to the gateway.
func (w *Worker) reportStatusUpdate(ctx context.Context) {
	w.mu.Lock()
	stats := &StatusUpdate{
		StreamStatus:   string(w.streamStatus),
		VideoHealth:    w.getVideoHealth(),
		AudioHealth:    w.getAudioHealth(),
		TotalSegments:  w.totalSegments,
		BlackoutEvents: w.blackoutEvents,
		SilenceEvents:  w.silenceEvents,
	}
	w.mu.Unlock()

	if err := w.callbackClient.ReportStatus(ctx, w.cfg.MonitorID, model.StatusMonitoring, stats); err != nil {
		if w.handlePhaseRejected(err) {
			return
		}
		log.Warn("failed to report status update", zap.Error(err))
		return
	}
	w.markLeftWaiting()
}

// getVideoHealth returns the current video health status. Callers must
// hold w.mu (its only caller, reportStatusUpdate, does).
func (w *Worker) getVideoHealth() string {
	if w.blackoutStart != nil {
		return string(model.HealthWarning)
	}
	return string(model.HealthOK)
}

// getAudioHealth returns the current audio health status. Callers must
// hold w.mu (its only caller, reportStatusUpdate, does).
func (w *Worker) getAudioHealth() string {
	if w.silenceStart != nil {
		return string(model.HealthWarning)
	}
	return string(model.HealthOK)
}

// transitionToError handles transitioning to error state.
func (w *Worker) transitionToError(ctx context.Context, reason string) {
	w.setState(StateError)
	if len(reason) > 500 {
		reason = reason[:500]
	}
	w.sendWebhook(ctx, webhook.EventMonitorError, map[string]interface{}{
		"reason": reason,
	})
	w.finishTerminal(model.StatusError)
}

func (w *Worker) leftWaitingNow() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.leftWaiting
}

func (w *Worker) markLeftWaiting() {
	w.mu.Lock()
	w.leftWaiting = true
	w.mu.Unlock()
}

// finishTerminal is the single exit path for completed and error endings:
// it delivers queued webhooks and then reports the terminal phase, once.
//
// A completed/error phase lets the Pod be reclaimed, so events are delivered
// first. If the gateway still sees this monitor as "waiting" while events are
// pending, leave the waiting phase first: the gateway's abandoned-reservation
// stop applies only to waiting monitors, so a long drain could otherwise be
// raced by that stop (Pod deleted, duplicate monitor.error).
func (w *Worker) finishTerminal(status model.MonitorStatus) {
	w.mu.Lock()
	if w.finalReported {
		w.mu.Unlock()
		return
	}
	left := w.leftWaiting
	stream := w.streamStatus
	w.mu.Unlock()

	if !left && w.outboxPending() {
		// Retry so a transient gateway error does not leave the reservation
		// exposed for the whole drain.
		for i := 0; i < 3 && !w.leftWaitingNow(); i++ {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err := w.callbackClient.ReportStatus(ctx, w.cfg.MonitorID, model.StatusMonitoring, &StatusUpdate{StreamStatus: string(stream)})
			cancel()
			if err == nil {
				w.markLeftWaiting()
				break
			}
			if w.handlePhaseRejected(err) {
				break
			}
			log.Warn("failed to leave waiting phase before draining", zap.Int("attempt", i+1), zap.Error(err))
			time.Sleep(time.Duration(i+1) * 200 * time.Millisecond)
		}
	}
	w.drainTerminal()
	w.reportFinalStatus(status)
	w.mu.Lock()
	w.finalReported = true
	w.mu.Unlock()
}

// reportFinalStatus reports a terminal phase with a fresh, bounded context:
// the worker context may already be cancelled by a shutdown that arrived
// while queued webhooks were being drained.
func (w *Worker) reportFinalStatus(status model.MonitorStatus) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	w.reportStatus(ctx, status, nil)
}

// gracefulShutdown performs cleanup on shutdown.
func (w *Worker) gracefulShutdown(ctx context.Context) error {
	log.Info("performing graceful shutdown")

	w.reportStatus(ctx, model.StatusStopped, nil)

	log.Info("graceful shutdown complete")
	return nil
}

func (w *Worker) requestShutdown() bool {
	w.mu.Lock()
	if w.shutdownRequested {
		w.mu.Unlock()
		return false
	}
	w.shutdownRequested = true
	close(w.shutdownCh)
	cancelWork := w.cancelWork
	w.mu.Unlock()
	if cancelWork != nil {
		cancelWork()
	}
	return true
}

func (w *Worker) isShutdownRequested() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.shutdownRequested
}

// getState returns the current state.
func (w *Worker) getState() State {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state
}

// setState sets the current state.
func (w *Worker) setState(state State) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.state = state
}

// SetMetadata sets the metadata for webhooks.
func (w *Worker) SetMetadata(metadata json.RawMessage) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.metadata = metadata
}

// takeFatalErr returns the error recorded by a helper that moved the worker to
// the error state.
func (w *Worker) takeFatalErr() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fatalErr != nil {
		return w.fatalErr
	}
	return fmt.Errorf("worker in error state")
}
