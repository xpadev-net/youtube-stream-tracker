package config

import (
	"encoding/json"
	"fmt"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/xpadev-net/youtube-stream-tracker/internal/model"
)

// GatewayConfig holds configuration for the API Gateway.
type GatewayConfig struct {
	// Server settings
	Port        int
	Environment string

	// API Keys
	APIKey         string
	InternalAPIKey string
	// AllowLegacyInternalKey accepts the master INTERNAL_API_KEY on the internal
	// API (for workers started before per-monitor tokens). Default false.
	AllowLegacyInternalKey bool
	// LegacyWorkerKey makes new workers receive the master key instead of a
	// per-monitor token. Only for the first step of a rolling upgrade from a
	// version without per-monitor tokens. Default false.
	LegacyWorkerKey                   bool
	WebhookSigningKey                 string
	GatewaySecretsName                string
	GatewayInternalAPIKeySecretKey    string
	GatewayWebhookSigningKeySecretKey string
	ReconcileWebhookURL               string

	// Kubernetes
	PodName        string
	Namespace      string
	WorkerImage    string
	WorkerImageTag string
	// WorkerHTTPProxy / WorkerHTTPSProxy are injected into worker Pods as
	// HTTP_PROXY / HTTPS_PROXY (used by yt-dlp/streamlink). They are
	// deliberately NOT the gateway's own HTTP_PROXY/HTTPS_PROXY so that the
	// gateway's Kubernetes API traffic is never routed through the proxy.
	WorkerHTTPProxy  string
	WorkerHTTPSProxy string
	// WorkerManifestMaxBytes, when > 0, is injected into worker Pods as
	// MANIFEST_MAX_BYTES (worker default 16 MiB).
	WorkerManifestMaxBytes int64
	InCluster              bool
	KubeConfigPath         string
	MaxMonitors            int
	ReconcileOnBoot        bool
	ReconcileTimeout       time.Duration
	ReconcileInterval      time.Duration
	// ScheduleLeadTime is how far ahead of scheduled_start_time a reservation
	// is promoted to a Pod-backed monitor.
	ScheduleLeadTime time.Duration
	// TerminalRetention is how long a monitor in a terminal phase
	// (completed/stopped/error) is kept before the gateway deletes it. 0
	// disables garbage collection.
	TerminalRetention time.Duration

	// Timeouts
	ReadTimeout       time.Duration
	ReadHeaderTimeout time.Duration
	WriteTimeout      time.Duration
	ShutdownTimeout   time.Duration

	// TrustedProxies lists the IPs/CIDRs of reverse proxies whose
	// X-Forwarded-For header is trusted. Empty (the default) trusts no proxy,
	// so the client IP is always the TCP peer address.
	TrustedProxies []string
}

// WorkerConfig holds configuration for the Worker.
type WorkerConfig struct {
	// Identity
	MonitorID string
	StreamURL string

	// Callback
	CallbackURL    string
	InternalAPIKey string

	// Config JSON (from CONFIG_JSON env var)
	ScheduledStartTime         *time.Time
	WaitingModeInitialInterval time.Duration
	WaitingModeDelayedInterval time.Duration
	ManifestFetchTimeout       time.Duration
	ManifestRefreshInterval    time.Duration
	SegmentFetchTimeout        time.Duration
	SegmentMaxBytes            int64
	// ManifestMaxBytes caps the manifest/MPD body read (MANIFEST_MAX_BYTES).
	ManifestMaxBytes   int64
	AnalysisInterval   time.Duration
	BlackoutThreshold  time.Duration
	SilenceThreshold   time.Duration
	SilenceDBThreshold float64
	DelayThreshold     time.Duration
	Metadata           json.RawMessage

	// Webhook
	WebhookURL        string
	WebhookSigningKey string

	// Proxy
	HTTPProxy  string
	HTTPSProxy string

	// FFmpeg
	FFmpegPath  string
	FFprobePath string

	// yt-dlp
	YtDlpPath string

	// streamlink
	StreamlinkPath string
}

// LoadGatewayConfig loads the gateway configuration from environment variables.
// Unset or empty variables fall back to defaults; malformed or out-of-range
// values are reported as errors naming the variable.
func LoadGatewayConfig() (*GatewayConfig, error) {
	var l envLoader
	cfg := &GatewayConfig{
		Port:                              l.intRange("PORT", 8080, 1, 65535),
		Environment:                       getEnv("ENVIRONMENT", "development"),
		APIKey:                            getEnv("API_KEY", ""),
		InternalAPIKey:                    getEnv("INTERNAL_API_KEY", ""),
		AllowLegacyInternalKey:            l.boolean("ALLOW_LEGACY_INTERNAL_KEY", false),
		LegacyWorkerKey:                   l.boolean("LEGACY_WORKER_INTERNAL_KEY", false),
		WebhookSigningKey:                 getEnv("WEBHOOK_SIGNING_KEY", ""),
		ReconcileWebhookURL:               getEnv("RECONCILIATION_WEBHOOK_URL", ""),
		GatewaySecretsName:                getEnv("GATEWAY_SECRETS_NAME", "stream-monitor-secrets"),
		GatewayInternalAPIKeySecretKey:    getEnv("GATEWAY_INTERNAL_API_KEY_SECRET_KEY", "internal-api-key"),
		GatewayWebhookSigningKeySecretKey: getEnv("GATEWAY_WEBHOOK_SIGNING_KEY_SECRET_KEY", "webhook-signing-key"),
		PodName:                           getEnv("POD_NAME", ""),
		Namespace:                         getEnv("NAMESPACE", "default"),
		WorkerImage:                       getEnv("WORKER_IMAGE", "stream-monitor-worker"),
		WorkerImageTag:                    getEnv("WORKER_IMAGE_TAG", "latest"),
		WorkerHTTPProxy:                   getEnv("WORKER_HTTP_PROXY", ""),
		WorkerHTTPSProxy:                  getEnv("WORKER_HTTPS_PROXY", ""),
		WorkerManifestMaxBytes:            l.int64Min("WORKER_MANIFEST_MAX_BYTES", 0, 0),
		InCluster:                         l.boolean("IN_CLUSTER", false),
		KubeConfigPath:                    getEnv("KUBECONFIG", ""),
		MaxMonitors:                       l.intRange("MAX_MONITORS", 50, 1, math.MaxInt32),
		ReconcileOnBoot:                   l.boolean("RECONCILE_ON_BOOT", true),
		ReconcileTimeout:                  l.durationFallback([]string{"GATEWAY_RECONCILE_TIMEOUT", "RECONCILE_TIMEOUT"}, 30*time.Second, 0),
		// 0 disables periodic reconciliation.
		ReconcileInterval: l.duration("RECONCILE_INTERVAL", 5*time.Minute, 0),
		ScheduleLeadTime:  l.duration("SCHEDULE_LEAD_TIME", 10*time.Minute, 0),
		// 0 disables garbage collection of terminal monitors.
		TerminalRetention: l.duration("TERMINAL_RETENTION", 168*time.Hour, 0),
		// 0 means "no timeout" for the HTTP server timeouts.
		ReadTimeout:       l.duration("READ_TIMEOUT", 30*time.Second, 0),
		ReadHeaderTimeout: l.duration("READ_HEADER_TIMEOUT", 10*time.Second, 0),
		WriteTimeout:      l.duration("WRITE_TIMEOUT", 30*time.Second, 0),
		ShutdownTimeout:   l.duration("SHUTDOWN_TIMEOUT", 30*time.Second, 0),
		TrustedProxies:    l.trustedProxies("TRUSTED_PROXIES"),
	}

	if cfg.APIKey == "" {
		l.errs = append(l.errs, "API_KEY is required")
	}
	if cfg.InternalAPIKey == "" {
		l.errs = append(l.errs, "INTERNAL_API_KEY is required")
	}
	if cfg.WebhookSigningKey == "" {
		l.errs = append(l.errs, "WEBHOOK_SIGNING_KEY is required")
	}
	if cfg.LegacyWorkerKey && !cfg.AllowLegacyInternalKey {
		l.errs = append(l.errs, "LEGACY_WORKER_INTERNAL_KEY=true requires ALLOW_LEGACY_INTERNAL_KEY=true (workers would otherwise be rejected with 401)")
	}
	if err := l.err(); err != nil {
		return nil, err
	}

	return cfg, nil
}

// LoadWorkerConfig loads the worker configuration from environment variables.
func LoadWorkerConfig() (*WorkerConfig, error) {
	var l envLoader
	cfg := &WorkerConfig{
		MonitorID:                  getEnv("MONITOR_ID", ""),
		StreamURL:                  getEnv("STREAM_URL", ""),
		CallbackURL:                getEnv("CALLBACK_URL", ""),
		InternalAPIKey:             getEnv("INTERNAL_API_KEY", ""),
		WebhookURL:                 getEnv("WEBHOOK_URL", ""),
		WebhookSigningKey:          getEnv("WEBHOOK_SIGNING_KEY", ""),
		HTTPProxy:                  getEnv("HTTP_PROXY", ""),
		HTTPSProxy:                 getEnv("HTTPS_PROXY", ""),
		FFmpegPath:                 getEnv("FFMPEG_PATH", "ffmpeg"),
		FFprobePath:                getEnv("FFPROBE_PATH", "ffprobe"),
		YtDlpPath:                  getEnv("YTDLP_PATH", "yt-dlp"),
		StreamlinkPath:             getEnv("STREAMLINK_PATH", "streamlink"),
		WaitingModeInitialInterval: l.duration("WAITING_MODE_INITIAL_INTERVAL", 30*time.Second, 1),
		WaitingModeDelayedInterval: l.duration("WAITING_MODE_DELAYED_INTERVAL", 10*time.Second, 1),
		ManifestFetchTimeout:       l.duration("MANIFEST_FETCH_TIMEOUT", 10*time.Second, 1),
		ManifestRefreshInterval:    l.duration("MANIFEST_REFRESH_INTERVAL", 30*time.Second, 1),
		SegmentFetchTimeout:        l.duration("SEGMENT_FETCH_TIMEOUT", 30*time.Second, 1),
		SegmentMaxBytes:            l.int64Min("SEGMENT_MAX_BYTES", 10*1024*1024, 1),
		ManifestMaxBytes:           l.int64Min("MANIFEST_MAX_BYTES", 16*1024*1024, 1),
		AnalysisInterval:           l.duration("ANALYSIS_INTERVAL", 10*time.Second, 1),
		BlackoutThreshold:          l.duration("BLACKOUT_THRESHOLD", 5*time.Second, 1),
		SilenceThreshold:           l.duration("SILENCE_THRESHOLD", 5*time.Second, 1),
		SilenceDBThreshold:         model.DefaultMonitorConfig().SilenceDBThreshold,
		DelayThreshold:             l.duration("DELAY_THRESHOLD", 300*time.Second, 1),
	}

	if err := l.err(); err != nil {
		return nil, err
	}

	if configJSON := os.Getenv("CONFIG_JSON"); configJSON != "" {
		var monitorConfig model.MonitorConfig
		if err := json.Unmarshal([]byte(configJSON), &monitorConfig); err != nil {
			return nil, fmt.Errorf("parse CONFIG_JSON: %w", err)
		}

		if monitorConfig.ScheduledStartTime != nil {
			cfg.ScheduledStartTime = monitorConfig.ScheduledStartTime
		}
		if monitorConfig.CheckIntervalSec > 0 {
			cfg.AnalysisInterval = time.Duration(monitorConfig.CheckIntervalSec) * time.Second
		}
		if monitorConfig.BlackoutThresholdSec > 0 {
			cfg.BlackoutThreshold = time.Duration(monitorConfig.BlackoutThresholdSec) * time.Second
		}
		if monitorConfig.SilenceThresholdSec > 0 {
			cfg.SilenceThreshold = time.Duration(monitorConfig.SilenceThresholdSec) * time.Second
		}
		if monitorConfig.StartDelayToleranceSec > 0 {
			cfg.DelayThreshold = time.Duration(monitorConfig.StartDelayToleranceSec) * time.Second
		}
		if monitorConfig.SilenceDBThreshold != 0 {
			cfg.SilenceDBThreshold = monitorConfig.SilenceDBThreshold
		}
	}

	if metadataJSON := os.Getenv("METADATA_JSON"); metadataJSON != "" {
		var metadata json.RawMessage
		if err := json.Unmarshal([]byte(metadataJSON), &metadata); err != nil {
			return nil, fmt.Errorf("parse METADATA_JSON: %w", err)
		}
		cfg.Metadata = metadata
	}

	if cfg.MonitorID == "" {
		return nil, fmt.Errorf("MONITOR_ID is required")
	}
	if cfg.StreamURL == "" {
		return nil, fmt.Errorf("STREAM_URL is required")
	}
	if cfg.CallbackURL == "" {
		return nil, fmt.Errorf("CALLBACK_URL is required")
	}
	if cfg.WaitingModeInitialInterval <= 0 {
		return nil, fmt.Errorf("WAITING_MODE_INITIAL_INTERVAL must be positive")
	}
	if cfg.WaitingModeDelayedInterval <= 0 {
		return nil, fmt.Errorf("WAITING_MODE_DELAYED_INTERVAL must be positive")
	}
	if cfg.ManifestRefreshInterval <= 0 {
		return nil, fmt.Errorf("MANIFEST_REFRESH_INTERVAL must be positive")
	}
	if cfg.SegmentMaxBytes <= 0 {
		return nil, fmt.Errorf("SEGMENT_MAX_BYTES must be positive")
	}
	if cfg.ManifestMaxBytes <= 0 {
		return nil, fmt.Errorf("MANIFEST_MAX_BYTES must be positive")
	}

	return cfg, nil
}

// envLoader parses environment variables and collects every problem so that
// a misconfiguration is reported in one go, naming each offending variable.
type envLoader struct {
	errs []string
}

func (l *envLoader) err() error {
	if len(l.errs) == 0 {
		return nil
	}
	return fmt.Errorf("invalid configuration: %s", strings.Join(l.errs, "; "))
}

func (l *envLoader) fail(format string, args ...any) {
	l.errs = append(l.errs, fmt.Sprintf(format, args...))
}

// intRange reads an integer in [min, max]. Empty means defaultValue.
func (l *envLoader) intRange(key string, defaultValue, min, max int) int {
	v := os.Getenv(key)
	if v == "" {
		return defaultValue
	}
	i, err := strconv.Atoi(v)
	if err != nil {
		l.fail("%s must be an integer, got %q", key, v)
		return defaultValue
	}
	if i < min || i > max {
		l.fail("%s must be between %d and %d, got %d", key, min, max, i)
		return defaultValue
	}
	return i
}

// int64Min reads an int64 that must be >= min. Empty means defaultValue.
func (l *envLoader) int64Min(key string, defaultValue, min int64) int64 {
	v := os.Getenv(key)
	if v == "" {
		return defaultValue
	}
	i, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		l.fail("%s must be an integer, got %q", key, v)
		return defaultValue
	}
	if i < min {
		l.fail("%s must be >= %d, got %d", key, min, i)
		return defaultValue
	}
	return i
}

func (l *envLoader) boolean(key string, defaultValue bool) bool {
	v := os.Getenv(key)
	if v == "" {
		return defaultValue
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		l.fail("%s must be a boolean (true/false), got %q", key, v)
		return defaultValue
	}
	return b
}

// duration reads a Go duration (e.g. "30s", "5m") that must be >= min.
// A bare number without a unit is rejected, except "0".
func (l *envLoader) duration(key string, defaultValue, min time.Duration) time.Duration {
	return l.durationFallback([]string{key}, defaultValue, min)
}

// durationFallback uses the first key in keys that is set.
func (l *envLoader) durationFallback(keys []string, defaultValue, min time.Duration) time.Duration {
	for _, key := range keys {
		v := os.Getenv(key)
		if v == "" {
			continue
		}
		d, err := time.ParseDuration(v)
		if err != nil {
			l.fail("%s must be a duration with a unit (e.g. \"30s\", \"5m\"), got %q", key, v)
			return defaultValue
		}
		if d < min {
			l.fail("%s must be >= %s, got %s", key, min, d)
			return defaultValue
		}
		return d
	}
	return defaultValue
}

// trustedProxies parses a comma-separated list of IPs and CIDRs.
func (l *envLoader) trustedProxies(key string) []string {
	v := os.Getenv(key)
	if strings.TrimSpace(v) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(v, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.Contains(part, "/") {
			if _, _, err := net.ParseCIDR(part); err != nil {
				l.fail("%s contains invalid CIDR %q", key, part)
				continue
			}
		} else if net.ParseIP(part) == nil {
			l.fail("%s contains invalid IP %q", key, part)
			continue
		}
		out = append(out, part)
	}
	return out
}

func getEnv(key, defaultValue string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return defaultValue
}
