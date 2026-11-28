package ytdlp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeBin writes a script that records its args (one per line) to argsFile and runs body.
func fakeBin(t *testing.T, dir, name, argsFile, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	script := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\" >> '" + argsFile + "'; done\n" + body + "\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func readArgs(t *testing.T, f string) []string {
	t.Helper()
	b, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func indexOf(s []string, v string) int {
	for i, x := range s {
		if x == v {
			return i
		}
	}
	return -1
}

func TestGetStreamInfo_SeparatorAndProxy(t *testing.T) {
	dir := t.TempDir()
	af := filepath.Join(dir, "args")
	bin := fakeBin(t, dir, "yt-dlp", af, `echo '{"live_status":"is_live"}'`)
	c := NewClient(bin, "", "http://hp:1", "http://sp:2")

	const u = "-https://www.youtube.com/watch?v=abc"
	info, err := c.GetStreamInfo(context.Background(), u)
	if err != nil || !info.IsLive {
		t.Fatalf("info=%+v err=%v", info, err)
	}
	args := readArgs(t, af)
	if args[len(args)-1] != u || args[len(args)-2] != "--" {
		t.Fatalf("expected trailing `-- URL`, got %v", args)
	}
	i := indexOf(args, "--proxy")
	if i < 0 || args[i+1] != "http://sp:2" {
		t.Fatalf("expected https proxy, got %v", args)
	}
}

func TestProxyFor(t *testing.T) {
	tests := []struct {
		name        string
		http, https string
		url, want   string
	}{
		{"https prefers https", "h", "s", "https://x/y", "s"},
		{"http prefers http", "h", "s", "http://x/y", "h"},
		{"https falls back to http", "h", "", "https://x/y", "h"},
		{"http falls back to https", "", "s", "http://x/y", "s"},
		{"none", "", "", "https://x/y", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := NewClient("", "", tc.http, tc.https)
			if got := c.proxyFor(tc.url); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}

func TestGetManifestURL_Separator(t *testing.T) {
	dir := t.TempDir()
	af := filepath.Join(dir, "args")
	bin := fakeBin(t, dir, "yt-dlp", af, `echo https://m/x.m3u8`)
	c := NewClient(bin, "", "", "")
	got, err := c.GetManifestURL(context.Background(), "https://youtu.be/a")
	if err != nil || got != "https://m/x.m3u8" {
		t.Fatalf("got %q err %v", got, err)
	}
	args := readArgs(t, af)
	if args[len(args)-2] != "--" {
		t.Fatalf("missing --: %v", args)
	}
}

func TestGetManifestURL_StreamlinkFallback(t *testing.T) {
	dir := t.TempDir()
	yaf := filepath.Join(dir, "yargs")
	saf := filepath.Join(dir, "sargs")
	yt := fakeBin(t, dir, "yt-dlp", yaf, `exit 1`)
	sl := fakeBin(t, dir, "streamlink", saf, `echo https://sl/x.m3u8`)
	c := NewClient(yt, sl, "http://hp:1", "http://sp:2")
	got, err := c.GetManifestURL(context.Background(), "https://youtu.be/a")
	if err != nil || got != "https://sl/x.m3u8" {
		t.Fatalf("got %q err %v", got, err)
	}
	args := readArgs(t, saf)
	if indexOf(args, "--") < 0 || indexOf(args, "--https-proxy") < 0 || indexOf(args, "--http-proxy") < 0 {
		t.Fatalf("streamlink args: %v", args)
	}
}

func TestHangingYtdlpTimesOut(t *testing.T) {
	dir := t.TempDir()
	bin := fakeBin(t, dir, "yt-dlp", filepath.Join(dir, "args"), `sleep 30`)
	c := NewClient(bin, "", "", "")
	c.SetCommandTimeout(300 * time.Millisecond)

	start := time.Now()
	_, err := c.GetStreamInfo(context.Background(), "https://youtu.be/a")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("took too long")
	}
}

func TestGetStreamInfo_PermanentError(t *testing.T) {
	dir := t.TempDir()
	bin := fakeBin(t, dir, "yt-dlp", filepath.Join(dir, "args"),
		`echo "ERROR: [youtube] abc: Video unavailable. This video has been removed" >&2; exit 1`)
	c := NewClient(bin, "streamlink", "", "")
	_, err := c.GetStreamInfo(context.Background(), "https://www.youtube.com/watch?v=abc")
	if !IsPermanentError(err) {
		t.Fatalf("err = %v, want permanent error", err)
	}
}

func TestGetStreamInfo_TransientErrorIsNotPermanent(t *testing.T) {
	dir := t.TempDir()
	bin := fakeBin(t, dir, "yt-dlp", filepath.Join(dir, "args"),
		`echo "ERROR: Unable to download webpage: connection reset" >&2; exit 1`)
	c := NewClient(bin, "streamlink", "", "")
	_, err := c.GetStreamInfo(context.Background(), "https://www.youtube.com/watch?v=abc")
	if err == nil || IsPermanentError(err) {
		t.Fatalf("err = %v, want non-permanent error", err)
	}
}

func TestGetManifestURL_PermanentErrorSkipsFallback(t *testing.T) {
	dir := t.TempDir()
	yaf := filepath.Join(dir, "yargs")
	saf := filepath.Join(dir, "sargs")
	yt := fakeBin(t, dir, "yt-dlp", yaf, `echo "ERROR: Private video. Sign in" >&2; exit 1`)
	sl := fakeBin(t, dir, "streamlink", saf, `echo https://sl/x.m3u8`)
	c := NewClient(yt, sl, "", "")
	_, err := c.GetManifestURL(context.Background(), "https://www.youtube.com/watch?v=abc")
	if !IsPermanentError(err) {
		t.Fatalf("err = %v, want permanent error", err)
	}
	if _, statErr := os.Stat(saf); statErr == nil {
		t.Fatalf("streamlink must not be tried for a permanent error")
	}
}

func TestPermanentError_InvalidURLClassification(t *testing.T) {
	perr := permanentError(errors.New("exit 1"), "ERROR: Unsupported URL: foo")
	if !IsInvalidURLError(perr) || !IsPermanentError(perr) {
		t.Fatalf("err = %v, want invalid-URL and permanent", perr)
	}
	perr = permanentError(errors.New("exit 1"), "ERROR: Private video")
	if IsInvalidURLError(perr) || !IsPermanentError(perr) {
		t.Fatalf("err = %v, want permanent but not invalid-URL", perr)
	}
	if permanentError(errors.New("exit 1"), "timeout") != nil {
		t.Fatalf("transient stderr must not be permanent")
	}
}
