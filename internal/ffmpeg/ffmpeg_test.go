package ffmpeg

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func approx(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestParseBlackDetect(t *testing.T) {
	tests := []struct {
		name      string
		in        string
		total     float64
		has       bool
		dur       float64
		start     float64
		fullBlack bool
	}{
		{"none", "frame= 10 fps", 10, false, 0, 0, false},
		{"single", "[blackdetect @ 0x1] black_start:1.5 black_end:3.5 black_duration:2", 10, true, 2, 1.5, false},
		{"multiple", "black_start:0 black_end:2 black_duration:2\nblack_start:5 black_end:6.5 black_duration:1.5", 10, true, 3.5, 0, false},
		{"fully black", "black_start:0 black_end:9.5 black_duration:9.5", 10, true, 9.5, 0, true},
		{"zero total", "black_start:0 black_end:1 black_duration:1", 0, true, 1, 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := parseBlackDetect(tc.in, tc.total)
			if r.HasBlackFrames != tc.has || !approx(r.BlackDuration, tc.dur) || !approx(r.BlackStartTime, tc.start) || r.FullyBlack != tc.fullBlack {
				t.Fatalf("unexpected result: %+v", r)
			}
		})
	}
}

func TestParseSilenceDetect(t *testing.T) {
	tests := []struct {
		name  string
		in    string
		total float64
		has   bool
		dur   float64
		start float64
		full  bool
	}{
		{"none", "size=N/A", 10, false, 0, 0, false},
		{"closed", "silence_start: 1\nsilence_end: 3 | silence_duration: 2", 10, true, 2, 1, false},
		{"open ended", "silence_start: 4", 10, true, 6, 4, false},
		{"fully silent", "silence_start: 0\nsilence_end: 10 | silence_duration: 10", 10, true, 10, 0, true},
		{"closed plus open", "silence_start: 0\nsilence_end: 1 | silence_duration: 1\nsilence_start: 8", 10, true, 3, 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := parseSilenceDetect(tc.in, tc.total)
			if r.HasSilence != tc.has || !approx(r.SilenceDuration, tc.dur) || !approx(r.SilenceStartTime, tc.start) || r.FullySilent != tc.full {
				t.Fatalf("unexpected result: %+v", r)
			}
		})
	}
}

func TestParseDuration(t *testing.T) {
	if d, err := parseDuration(" 12.5\n"); err != nil || !approx(d, 12.5) {
		t.Fatalf("got %v, %v", d, err)
	}
	if _, err := parseDuration("N/A"); err == nil {
		t.Fatal("expected error")
	}
}

func TestAnalyzeSegment_Success(t *testing.T) {
	dir := t.TempDir()
	probe := writeScript(t, dir, "ffprobe", `echo 10.0`)
	ff := writeScript(t, dir, "ffmpeg", `echo "black_start:0 black_end:2 black_duration:2" >&2
echo "silence_start: 8" >&2`)
	a := NewAnalyzer(ff, probe, dir, 0)
	res, err := a.AnalyzeSegment(context.Background(), "x.ts")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Black.HasBlackFrames || !approx(res.Black.BlackDuration, 2) {
		t.Fatalf("black: %+v", res.Black)
	}
	if !res.Silence.HasSilence || !approx(res.Silence.SilenceDuration, 2) {
		t.Fatalf("silence: %+v", res.Silence)
	}
}

func TestAnalyzeSegment_HangingFFmpegTimesOut(t *testing.T) {
	dir := t.TempDir()
	probe := writeScript(t, dir, "ffprobe", `echo 10.0`)
	// The child sleep inherits stdout/stderr, so this also covers orphaned pipe holders.
	ff := writeScript(t, dir, "ffmpeg", `sleep 30`)
	a := NewAnalyzer(ff, probe, dir, 0)
	a.SetTimeouts(5*time.Second, 300*time.Millisecond)

	start := time.Now()
	_, err := a.AnalyzeSegment(context.Background(), "x.ts")
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("took too long: %s", elapsed)
	}
}

func TestAnalyzeSegment_OverallTimeout(t *testing.T) {
	dir := t.TempDir()
	probe := writeScript(t, dir, "ffprobe", `sleep 30`)
	ff := writeScript(t, dir, "ffmpeg", `true`)
	a := NewAnalyzer(ff, probe, dir, 0)
	a.SetTimeouts(300*time.Millisecond, time.Minute)

	_, err := a.AnalyzeSegment(context.Background(), "x.ts")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
}
