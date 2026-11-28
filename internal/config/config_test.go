package config

import (
	"strings"
	"testing"
	"time"
)

// clearEnv blanks every variable the loaders read so tests do not depend on
// the caller's shell (empty means "use default").
func clearEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"PORT", "ENVIRONMENT", "API_KEY", "INTERNAL_API_KEY", "WEBHOOK_SIGNING_KEY",
		"IN_CLUSTER", "MAX_MONITORS", "RECONCILE_ON_BOOT", "GATEWAY_RECONCILE_TIMEOUT",
		"RECONCILE_TIMEOUT", "RECONCILE_INTERVAL", "SCHEDULE_LEAD_TIME", "TERMINAL_RETENTION", "READ_TIMEOUT",
		"READ_HEADER_TIMEOUT", "WRITE_TIMEOUT", "SHUTDOWN_TIMEOUT", "TRUSTED_PROXIES",
		"MONITOR_ID", "STREAM_URL", "CALLBACK_URL", "CONFIG_JSON", "METADATA_JSON",
		"WAITING_MODE_INITIAL_INTERVAL", "WAITING_MODE_DELAYED_INTERVAL",
		"MANIFEST_FETCH_TIMEOUT", "MANIFEST_REFRESH_INTERVAL", "SEGMENT_FETCH_TIMEOUT",
		"SEGMENT_MAX_BYTES", "MANIFEST_MAX_BYTES", "WORKER_MANIFEST_MAX_BYTES", "ANALYSIS_INTERVAL", "BLACKOUT_THRESHOLD",
		"SILENCE_THRESHOLD", "DELAY_THRESHOLD",
	} {
		t.Setenv(k, "")
	}
}

func setGatewayBase(t *testing.T) {
	t.Helper()
	clearEnv(t)
	t.Setenv("API_KEY", "a")
	t.Setenv("INTERNAL_API_KEY", "b")
	t.Setenv("WEBHOOK_SIGNING_KEY", "c")
}

func TestLoadGatewayConfigDefaults(t *testing.T) {
	setGatewayBase(t)
	cfg, err := LoadGatewayConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxMonitors != 50 || cfg.Port != 8080 || cfg.ReconcileInterval != 5*time.Minute ||
		cfg.ReadHeaderTimeout != 10*time.Second || cfg.TerminalRetention != 168*time.Hour || len(cfg.TrustedProxies) != 0 {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestLoadGatewayConfigEmptyIsDefault(t *testing.T) {
	setGatewayBase(t)
	t.Setenv("MAX_MONITORS", "")
	t.Setenv("RECONCILE_INTERVAL", "")
	cfg, err := LoadGatewayConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxMonitors != 50 || cfg.ReconcileInterval != 5*time.Minute {
		t.Fatalf("empty should mean default: %+v", cfg)
	}
}

func TestLoadGatewayConfigValid(t *testing.T) {
	setGatewayBase(t)
	t.Setenv("MAX_MONITORS", "7")
	t.Setenv("RECONCILE_INTERVAL", "0")
	t.Setenv("RECONCILE_TIMEOUT", "45s")
	t.Setenv("TRUSTED_PROXIES", "10.0.0.0/8, 192.168.1.1 ,::1")
	cfg, err := LoadGatewayConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxMonitors != 7 || cfg.ReconcileInterval != 0 || cfg.ReconcileTimeout != 45*time.Second {
		t.Fatalf("unexpected: %+v", cfg)
	}
	if len(cfg.TrustedProxies) != 3 || cfg.TrustedProxies[1] != "192.168.1.1" {
		t.Fatalf("trusted proxies: %v", cfg.TrustedProxies)
	}
}

func TestLoadGatewayConfigInvalid(t *testing.T) {
	cases := []struct{ key, val string }{
		{"MAX_MONITORS", "abc"},
		{"MAX_MONITORS", "0"},
		{"MAX_MONITORS", "-1"},
		{"PORT", "70000"},
		{"PORT", "http"},
		{"RECONCILE_INTERVAL", "5"},
		{"RECONCILE_INTERVAL", "-1m"},
		{"SCHEDULE_LEAD_TIME", "ten minutes"},
		{"TERMINAL_RETENTION", "7d"},
		{"TERMINAL_RETENTION", "-1h"},
		{"GATEWAY_RECONCILE_TIMEOUT", "30"},
		{"READ_HEADER_TIMEOUT", "-1s"},
		{"IN_CLUSTER", "maybe"},
		{"TRUSTED_PROXIES", "not-an-ip"},
		{"TRUSTED_PROXIES", "10.0.0.0/99"},
	}
	for _, c := range cases {
		t.Run(c.key+"="+c.val, func(t *testing.T) {
			setGatewayBase(t)
			t.Setenv(c.key, c.val)
			_, err := LoadGatewayConfig()
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), c.key) {
				t.Fatalf("error should name %s: %v", c.key, err)
			}
		})
	}
}

func TestLoadGatewayConfigReportsAllErrors(t *testing.T) {
	setGatewayBase(t)
	t.Setenv("MAX_MONITORS", "x")
	t.Setenv("RECONCILE_INTERVAL", "5")
	_, err := LoadGatewayConfig()
	if err == nil || !strings.Contains(err.Error(), "MAX_MONITORS") || !strings.Contains(err.Error(), "RECONCILE_INTERVAL") {
		t.Fatalf("expected both vars in error: %v", err)
	}
}

func TestLoadGatewayConfigRequiredKeys(t *testing.T) {
	clearEnv(t)
	if _, err := LoadGatewayConfig(); err == nil || !strings.Contains(err.Error(), "API_KEY is required") {
		t.Fatalf("got %v", err)
	}
}

func setWorkerBase(t *testing.T) {
	t.Helper()
	clearEnv(t)
	t.Setenv("MONITOR_ID", "m")
	t.Setenv("STREAM_URL", "https://www.youtube.com/watch?v=x")
	t.Setenv("CALLBACK_URL", "http://gw/cb")
}

func TestLoadWorkerConfig(t *testing.T) {
	setWorkerBase(t)
	cfg, err := LoadWorkerConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AnalysisInterval != 10*time.Second || cfg.SegmentMaxBytes != 10*1024*1024 || cfg.ManifestMaxBytes != 16*1024*1024 {
		t.Fatalf("defaults: %+v", cfg)
	}
}

func TestLoadWorkerConfigInvalid(t *testing.T) {
	cases := []struct{ key, val string }{
		{"ANALYSIS_INTERVAL", "10"},
		{"ANALYSIS_INTERVAL", "0s"},
		{"SEGMENT_MAX_BYTES", "big"},
		{"SEGMENT_MAX_BYTES", "0"},
		{"MANIFEST_MAX_BYTES", "0"},
		{"MANIFEST_MAX_BYTES", "-1"},
		{"MANIFEST_MAX_BYTES", "big"},
		{"MANIFEST_FETCH_TIMEOUT", "-5s"},
	}
	for _, c := range cases {
		t.Run(c.key+"="+c.val, func(t *testing.T) {
			setWorkerBase(t)
			t.Setenv(c.key, c.val)
			_, err := LoadWorkerConfig()
			if err == nil || !strings.Contains(err.Error(), c.key) {
				t.Fatalf("expected error naming %s, got %v", c.key, err)
			}
		})
	}
}

func TestLoadGatewayConfigWorkerProxy(t *testing.T) {
	setGatewayBase(t)
	t.Setenv("HTTP_PROXY", "http://gw-proxy:1")
	t.Setenv("WORKER_HTTP_PROXY", "http://w:3128")
	t.Setenv("WORKER_HTTPS_PROXY", "http://w:3129")
	cfg, err := LoadGatewayConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WorkerHTTPProxy != "http://w:3128" || cfg.WorkerHTTPSProxy != "http://w:3129" {
		t.Errorf("worker proxy = %q/%q", cfg.WorkerHTTPProxy, cfg.WorkerHTTPSProxy)
	}
}

func TestLoadGatewayConfigTerminalRetentionZeroDisables(t *testing.T) {
	setGatewayBase(t)
	t.Setenv("TERMINAL_RETENTION", "0")
	cfg, err := LoadGatewayConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TerminalRetention != 0 {
		t.Fatalf("TerminalRetention = %v, want 0", cfg.TerminalRetention)
	}
}

func TestLoadGatewayConfigLegacyKeyFlags(t *testing.T) {
	setGatewayBase(t)
	cfg, err := LoadGatewayConfig()
	if err != nil || cfg.AllowLegacyInternalKey {
		t.Fatalf("default must reject legacy key: cfg=%+v err=%v", cfg, err)
	}
	t.Setenv("LEGACY_WORKER_INTERNAL_KEY", "true")
	if _, err := LoadGatewayConfig(); err == nil {
		t.Fatal("LEGACY_WORKER_INTERNAL_KEY=true without ALLOW_LEGACY_INTERNAL_KEY must fail")
	}
	t.Setenv("ALLOW_LEGACY_INTERNAL_KEY", "true")
	if _, err := LoadGatewayConfig(); err != nil {
		t.Fatalf("both flags true should load: %v", err)
	}
}
