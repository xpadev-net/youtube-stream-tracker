package ffmpeg

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// BlackDetectResult contains the result of black frame detection.
type BlackDetectResult struct {
	HasBlackFrames bool
	BlackDuration  float64
	BlackStartTime float64
	TotalDuration  float64
	BlackRatio     float64
	FullyBlack     bool
}

// SilenceDetectResult contains the result of silence detection.
type SilenceDetectResult struct {
	HasSilence       bool
	SilenceDuration  float64
	SilenceStartTime float64
	TotalDuration    float64
	SilenceRatio     float64
	FullySilent      bool
}

// AnalysisResult contains the combined analysis result.
type AnalysisResult struct {
	Black   *BlackDetectResult
	Silence *SilenceDetectResult
}

const (
	// DefaultAnalyzeTimeout bounds the whole AnalyzeSegment call.
	DefaultAnalyzeTimeout = 2 * time.Minute
	// DefaultCommandTimeout bounds each individual ffprobe/ffmpeg invocation.
	DefaultCommandTimeout = 45 * time.Second
	// killWaitDelay is how long to wait for I/O to drain after the process is killed
	// (guards against orphaned children keeping the output pipes open).
	killWaitDelay = 2 * time.Second
)

var (
	blackRegex        = regexp.MustCompile(`black_start:([0-9.]+)\s+black_end:([0-9.]+)\s+black_duration:([0-9.]+)`)
	silenceStartRegex = regexp.MustCompile(`silence_start:\s*([0-9.]+)`)
	silenceEndRegex   = regexp.MustCompile(`silence_end:\s*([0-9.]+)\s*\|\s*silence_duration:\s*([0-9.]+)`)
)

// Analyzer handles FFmpeg-based media analysis.
type Analyzer struct {
	ffmpegPath         string
	ffprobePath        string
	tmpDir             string
	silenceDBThreshold float64
	analyzeTimeout     time.Duration
	commandTimeout     time.Duration
}

// NewAnalyzer creates a new FFmpeg analyzer.
func NewAnalyzer(ffmpegPath, ffprobePath, tmpDir string, silenceDBThreshold float64) *Analyzer {
	if ffmpegPath == "" {
		ffmpegPath = "ffmpeg"
	}
	if ffprobePath == "" {
		ffprobePath = "ffprobe"
	}
	if silenceDBThreshold == 0 {
		silenceDBThreshold = -50
	}
	return &Analyzer{
		ffmpegPath:         ffmpegPath,
		ffprobePath:        ffprobePath,
		tmpDir:             tmpDir,
		silenceDBThreshold: silenceDBThreshold,
		analyzeTimeout:     DefaultAnalyzeTimeout,
		commandTimeout:     DefaultCommandTimeout,
	}
}

// SetTimeouts overrides the overall (per AnalyzeSegment) and per-command timeouts.
// Non-positive values keep the current setting.
func (a *Analyzer) SetTimeouts(analyze, command time.Duration) {
	if analyze > 0 {
		a.analyzeTimeout = analyze
	}
	if command > 0 {
		a.commandTimeout = command
	}
}

// runCommand runs a command with the per-command timeout and returns its captured output.
func (a *Analyzer) runCommand(ctx context.Context, name string, args []string) (stdout, stderr string, err error) {
	cctx, cancel := context.WithTimeout(ctx, a.commandTimeout)
	defer cancel()

	cmd := exec.CommandContext(cctx, name, args...)
	cmd.WaitDelay = killWaitDelay
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf

	err = cmd.Run()
	if err != nil && errors.Is(cctx.Err(), context.DeadlineExceeded) {
		err = fmt.Errorf("command timed out (deadline exceeded): %w", context.DeadlineExceeded)
	}
	return outBuf.String(), errBuf.String(), err
}

// EnsureTmpDir creates the temporary directory if it doesn't exist.
func (a *Analyzer) EnsureTmpDir() error {
	return os.MkdirAll(a.tmpDir, 0755)
}

// AnalyzeSegment performs black and silence detection on a segment file.
func (a *Analyzer) AnalyzeSegment(ctx context.Context, segmentPath string) (*AnalysisResult, error) {
	ctx, cancel := context.WithTimeout(ctx, a.analyzeTimeout)
	defer cancel()

	// First, get the duration of the segment
	duration, err := a.getDuration(ctx, segmentPath)
	if err != nil {
		return nil, fmt.Errorf("get duration: %w", err)
	}

	// Analyze for black frames
	blackResult, err := a.detectBlack(ctx, segmentPath, duration)
	if err != nil {
		return nil, fmt.Errorf("detect black: %w", err)
	}

	// Analyze for silence
	silenceResult, err := a.detectSilence(ctx, segmentPath, duration)
	if err != nil {
		return nil, fmt.Errorf("detect silence: %w", err)
	}

	return &AnalysisResult{
		Black:   blackResult,
		Silence: silenceResult,
	}, nil
}

// getDuration gets the duration of a media file using ffprobe.
func (a *Analyzer) getDuration(ctx context.Context, filePath string) (float64, error) {
	args := []string{
		"-v", "error",
		"-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1",
		filePath,
	}

	stdout, stderr, err := a.runCommand(ctx, a.ffprobePath, args)
	if err != nil {
		return 0, fmt.Errorf("ffprobe failed: %w (stderr: %s)", err, stderr)
	}

	return parseDuration(stdout)
}

// parseDuration parses ffprobe's duration output.
func parseDuration(out string) (float64, error) {
	duration, err := strconv.ParseFloat(strings.TrimSpace(out), 64)
	if err != nil {
		return 0, fmt.Errorf("parse duration: %w", err)
	}
	return duration, nil
}

// detectBlack detects black frames in a media file.
func (a *Analyzer) detectBlack(ctx context.Context, filePath string, totalDuration float64) (*BlackDetectResult, error) {
	// blackdetect parameters:
	// d=0.1: minimum black duration to detect (100ms)
	// pix_th=0.10: pixel threshold (0.0-1.0)
	args := []string{
		"-i", filePath,
		"-vf", "blackdetect=d=0.1:pix_th=0.10",
		"-an",
		"-f", "null",
		"-",
	}

	// FFmpeg outputs blackdetect info to stderr
	_, stderr, err := a.runCommand(ctx, a.ffmpegPath, args)
	if err != nil {
		return nil, fmt.Errorf("ffmpeg blackdetect failed: %w (stderr: %s)", err, stderr)
	}

	return parseBlackDetect(stderr, totalDuration), nil
}

// parseBlackDetect parses ffmpeg blackdetect stderr output.
// Format: [blackdetect @ 0x...] black_start:0 black_end:2.0 black_duration:2.0
func parseBlackDetect(stderr string, totalDuration float64) *BlackDetectResult {
	result := &BlackDetectResult{
		TotalDuration: totalDuration,
	}

	matches := blackRegex.FindAllStringSubmatch(stderr, -1)

	var totalBlackDuration float64
	var firstBlackStart float64 = -1

	for _, match := range matches {
		if len(match) >= 4 {
			result.HasBlackFrames = true
			blackStart, _ := strconv.ParseFloat(match[1], 64)
			blackDuration, _ := strconv.ParseFloat(match[3], 64)

			totalBlackDuration += blackDuration
			if firstBlackStart < 0 {
				firstBlackStart = blackStart
			}
		}
	}

	result.BlackDuration = totalBlackDuration
	if firstBlackStart >= 0 {
		result.BlackStartTime = firstBlackStart
	}

	if totalDuration > 0 {
		result.BlackRatio = totalBlackDuration / totalDuration
		// Consider fully black if >90% is black
		result.FullyBlack = result.BlackRatio > 0.9
	}

	return result
}

// detectSilence detects silence in a media file.
func (a *Analyzer) detectSilence(ctx context.Context, filePath string, totalDuration float64) (*SilenceDetectResult, error) {
	// silencedetect parameters:
	// n=-50dB: noise threshold
	// d=0.5: minimum silence duration
	args := []string{
		"-i", filePath,
		"-af", fmt.Sprintf("silencedetect=n=%gdB:d=0.5", a.silenceDBThreshold),
		"-vn",
		"-f", "null",
		"-",
	}

	// FFmpeg outputs silencedetect info to stderr
	_, stderr, err := a.runCommand(ctx, a.ffmpegPath, args)
	if err != nil {
		return nil, fmt.Errorf("ffmpeg silencedetect failed: %w (stderr: %s)", err, stderr)
	}

	return parseSilenceDetect(stderr, totalDuration), nil
}

// parseSilenceDetect parses ffmpeg silencedetect stderr output.
// Format: [silencedetect @ 0x...] silence_start: 0
// Format: [silencedetect @ 0x...] silence_end: 2.0 | silence_duration: 2.0
func parseSilenceDetect(stderrStr string, totalDuration float64) *SilenceDetectResult {
	result := &SilenceDetectResult{
		TotalDuration: totalDuration,
	}

	startMatches := silenceStartRegex.FindAllStringSubmatch(stderrStr, -1)
	endMatches := silenceEndRegex.FindAllStringSubmatch(stderrStr, -1)

	var totalSilenceDuration float64
	var firstSilenceStart float64 = -1

	// Track silence starts
	for _, match := range startMatches {
		if len(match) >= 2 {
			result.HasSilence = true
			silenceStart, _ := strconv.ParseFloat(match[1], 64)
			if firstSilenceStart < 0 {
				firstSilenceStart = silenceStart
			}
		}
	}

	// Calculate total silence duration
	for _, match := range endMatches {
		if len(match) >= 3 {
			silenceDuration, _ := strconv.ParseFloat(match[2], 64)
			totalSilenceDuration += silenceDuration
		}
	}

	// Handle case where silence continues to end of file (no silence_end)
	if len(startMatches) > len(endMatches) && len(startMatches) > 0 {
		lastStartMatch := startMatches[len(startMatches)-1]
		if len(lastStartMatch) >= 2 {
			lastStart, _ := strconv.ParseFloat(lastStartMatch[1], 64)
			remainingSilence := totalDuration - lastStart
			if remainingSilence > 0 {
				totalSilenceDuration += remainingSilence
			}
		}
	}

	result.SilenceDuration = totalSilenceDuration
	if firstSilenceStart >= 0 {
		result.SilenceStartTime = firstSilenceStart
	}

	if totalDuration > 0 {
		result.SilenceRatio = totalSilenceDuration / totalDuration
		// Consider fully silent if >90% is silent
		result.FullySilent = result.SilenceRatio > 0.9
	}

	return result
}

// SaveSegment saves segment data to a temporary file and returns the path.
func (a *Analyzer) SaveSegment(monitorID string, data []byte) (string, error) {
	segmentDir := filepath.Join(a.tmpDir, monitorID)
	if err := os.MkdirAll(segmentDir, 0755); err != nil {
		return "", fmt.Errorf("create segment dir: %w", err)
	}

	filename := fmt.Sprintf("segment_%d.ts", time.Now().UnixNano())
	segmentPath := filepath.Join(segmentDir, filename)

	if err := os.WriteFile(segmentPath, data, 0644); err != nil {
		return "", fmt.Errorf("write segment: %w", err)
	}

	return segmentPath, nil
}

// CleanupSegment removes a segment file.
func (a *Analyzer) CleanupSegment(segmentPath string) error {
	return os.Remove(segmentPath)
}

// CleanupMonitor removes all segment files for a monitor.
func (a *Analyzer) CleanupMonitor(monitorID string) error {
	segmentDir := filepath.Join(a.tmpDir, monitorID)
	return os.RemoveAll(segmentDir)
}
