package ytdlp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"strings"
	"time"
)

// UnixTime wraps time.Time to support unmarshalling from a Unix timestamp (number)
// as returned by yt-dlp's release_timestamp field.
type UnixTime struct {
	time.Time
}

// UnmarshalJSON handles both Unix timestamp integers and RFC3339 strings.
func (u *UnixTime) UnmarshalJSON(data []byte) error {
	// Try as number (Unix timestamp)
	var ts float64
	if err := json.Unmarshal(data, &ts); err == nil {
		u.Time = time.Unix(int64(ts), 0).UTC()
		return nil
	}

	// Fall back to standard time string
	var t time.Time
	if err := json.Unmarshal(data, &t); err != nil {
		return err
	}
	u.Time = t
	return nil
}

// StreamInfo contains information about a YouTube stream.
type StreamInfo struct {
	IsLive          bool      `json:"is_live"`
	LiveStatus      string    `json:"live_status"` // "is_live", "is_upcoming", "was_live", "not_live"
	ReleaseTime     *UnixTime `json:"release_timestamp,omitempty"`
	ManifestURL     string    `json:"url,omitempty"`
	Title           string    `json:"title,omitempty"`
	ChannelID       string    `json:"channel_id,omitempty"`
	Duration        *float64  `json:"duration,omitempty"`
	ViewCount       *int      `json:"view_count,omitempty"`
	Formats         []Format  `json:"formats,omitempty"`
	RequestedFormat *Format   `json:"requested_format,omitempty"`
}

// Format represents a video/audio format.
type Format struct {
	FormatID   string  `json:"format_id"`
	URL        string  `json:"url"`
	Ext        string  `json:"ext"`
	Protocol   string  `json:"protocol"`
	Width      *int    `json:"width,omitempty"`
	Height     *int    `json:"height,omitempty"`
	VCodec     string  `json:"vcodec,omitempty"`
	ACodec     string  `json:"acodec,omitempty"`
	Tbr        float64 `json:"tbr,omitempty"`
	Resolution string  `json:"resolution,omitempty"`
}

const (
	// DefaultCommandTimeout bounds each yt-dlp / streamlink invocation.
	DefaultCommandTimeout = 60 * time.Second
	killWaitDelay         = 2 * time.Second
)

// Client wraps yt-dlp command execution.
type Client struct {
	ytdlpPath      string
	streamlinkPath string
	httpProxy      string
	httpsProxy     string
	commandTimeout time.Duration
}

// NewClient creates a new yt-dlp client.
func NewClient(ytdlpPath, streamlinkPath, httpProxy, httpsProxy string) *Client {
	if ytdlpPath == "" {
		ytdlpPath = "yt-dlp"
	}
	if streamlinkPath == "" {
		streamlinkPath = "streamlink"
	}
	return &Client{
		ytdlpPath:      ytdlpPath,
		streamlinkPath: streamlinkPath,
		httpProxy:      httpProxy,
		httpsProxy:     httpsProxy,
		commandTimeout: DefaultCommandTimeout,
	}
}

// SetCommandTimeout overrides the per-command timeout. Non-positive values are ignored.
func (c *Client) SetCommandTimeout(d time.Duration) {
	if d > 0 {
		c.commandTimeout = d
	}
}

// proxyFor selects the proxy for a target URL by scheme, falling back to the other one.
func (c *Client) proxyFor(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil && strings.EqualFold(u.Scheme, "http") {
		if c.httpProxy != "" {
			return c.httpProxy
		}
		return c.httpsProxy
	}
	if c.httpsProxy != "" {
		return c.httpsProxy
	}
	return c.httpProxy
}

// run executes a command with the per-command timeout.
func (c *Client) run(ctx context.Context, name string, args []string) (stdout, stderr string, err error) {
	cctx, cancel := context.WithTimeout(ctx, c.commandTimeout)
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

// ErrPermanent marks a yt-dlp failure that will not resolve by retrying, such
// as a deleted, private or otherwise unavailable video.
var ErrPermanent = errors.New("permanent yt-dlp error")

// permanentErrorMarkers are lower-case fragments of yt-dlp stderr output that
// indicate the video itself can no longer be monitored.
var permanentErrorMarkers = []string{
	"video unavailable",
	"this video is unavailable",
	"this video is not available",
	"private video",
	"this video is private",
	"video has been removed",
	"this video has been removed",
	"this video is no longer available",
	"account associated with this video has been terminated",
	"video is no longer available",
	"this video does not exist",
}

// invalidURLErrorMarkers indicate that the URL itself is malformed or not
// supported. Unlike the markers above these never resolve with time, so they
// are reported as ErrInvalidURL and callers may give up quickly.
var invalidURLErrorMarkers = []string{
	"incomplete youtube id",
	"is not a valid url",
	"unsupported url",
}

// ErrInvalidURL marks a yt-dlp failure caused by a malformed or unsupported
// URL. Such errors are also ErrPermanent.
var ErrInvalidURL = errors.New("invalid stream url")

// IsInvalidURLError reports whether err indicates a malformed/unsupported URL.
func IsInvalidURLError(err error) bool {
	return err != nil && errors.Is(err, ErrInvalidURL)
}

// permanentError builds the error for a permanent stderr, or nil if stderr is
// not permanent.
func permanentError(err error, stderr string) error {
	lower := strings.ToLower(stderr)
	for _, m := range invalidURLErrorMarkers {
		if strings.Contains(lower, m) {
			return fmt.Errorf("yt-dlp failed: %w: %w: %v (stderr: %s)", ErrInvalidURL, ErrPermanent, err, stderr)
		}
	}
	for _, m := range permanentErrorMarkers {
		if strings.Contains(lower, m) {
			return fmt.Errorf("yt-dlp failed: %w: %v (stderr: %s)", ErrPermanent, err, stderr)
		}
	}
	return nil
}

// IsPermanentError reports whether err (or the stderr text it carries)
// indicates a failure that retrying cannot fix.
func IsPermanentError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, ErrPermanent)
}

// GetStreamInfo retrieves stream information using yt-dlp.
func (c *Client) GetStreamInfo(ctx context.Context, streamURL string) (*StreamInfo, error) {
	args := []string{
		"--dump-json",
		"--no-playlist",
		"--no-warnings",
	}

	if proxy := c.proxyFor(streamURL); proxy != "" {
		args = append(args, "--proxy", proxy)
	}

	// "--" prevents the URL from being interpreted as an option.
	args = append(args, "--", streamURL)

	stdout, stderr, err := c.run(ctx, c.ytdlpPath, args)
	if err != nil {
		if perr := permanentError(err, stderr); perr != nil {
			return nil, perr
		}
		return nil, fmt.Errorf("yt-dlp failed: %w (stderr: %s)", err, stderr)
	}

	var info StreamInfo
	if err := json.Unmarshal([]byte(stdout), &info); err != nil {
		return nil, fmt.Errorf("parse yt-dlp output: %w", err)
	}

	// Determine is_live from live_status if not set
	if info.LiveStatus == "is_live" {
		info.IsLive = true
	}

	return &info, nil
}

// GetManifestURL retrieves the manifest URL for a live stream.
func (c *Client) GetManifestURL(ctx context.Context, streamURL string) (string, error) {
	args := []string{
		"--get-url",
		"--format", "worst[protocol^=m3u8]",
		"--no-playlist",
		"--no-warnings",
		"--quiet",
	}

	if proxy := c.proxyFor(streamURL); proxy != "" {
		args = append(args, "--proxy", proxy)
	}

	args = append(args, "--", streamURL)

	stdout, stderr, err := c.run(ctx, c.ytdlpPath, args)
	if err != nil {
		// Try streamlink as fallback (unless the caller's context is done)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		// A deleted/private video cannot be fixed by another extractor.
		if perr := permanentError(err, stderr); perr != nil {
			return "", perr
		}
		return c.getManifestURLWithStreamlink(ctx, streamURL)
	}

	url := strings.TrimSpace(stdout)
	if url == "" {
		return c.getManifestURLWithStreamlink(ctx, streamURL)
	}

	return url, nil
}

// getManifestURLWithStreamlink is a fallback using streamlink.
func (c *Client) getManifestURLWithStreamlink(ctx context.Context, streamURL string) (string, error) {
	args := []string{"--stream-url"}
	if c.httpProxy != "" {
		args = append(args, "--http-proxy", c.httpProxy)
	}
	if c.httpsProxy != "" {
		args = append(args, "--https-proxy", c.httpsProxy)
	}
	args = append(args, "--", streamURL, "worst")

	stdout, stderr, err := c.run(ctx, c.streamlinkPath, args)
	if err != nil {
		return "", fmt.Errorf("streamlink failed: %w (stderr: %s)", err, stderr)
	}

	url := strings.TrimSpace(stdout)
	if url == "" {
		return "", fmt.Errorf("no manifest URL returned")
	}

	return url, nil
}

// IsStreamLive checks if the stream is currently live.
func (c *Client) IsStreamLive(ctx context.Context, streamURL string) (bool, *StreamInfo, error) {
	info, err := c.GetStreamInfo(ctx, streamURL)
	if err != nil {
		return false, nil, err
	}

	isLive := info.IsLive || info.LiveStatus == "is_live"
	return isLive, info, nil
}
