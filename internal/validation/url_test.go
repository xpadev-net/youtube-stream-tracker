package validation

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestIsPrivateIP(t *testing.T) {
	tests := []struct {
		ip   string
		want bool
	}{
		// public
		{"8.8.8.8", false},
		{"1.1.1.1", false},
		{"100.63.255.255", false},
		{"100.128.0.1", false},
		{"198.17.255.255", false},
		{"198.20.0.1", false},
		{"2606:4700:4700::1111", false},
		{"2001:4860:4860::8888", false},
		{"::ffff:8.8.8.8", false},
		{"64:ff9b::808:808", false}, // NAT64 of 8.8.8.8
		// loopback / private / link-local
		{"127.0.0.1", true},
		{"10.0.0.1", true},
		{"172.16.0.1", true},
		{"192.168.1.1", true},
		{"169.254.169.254", true},
		{"::1", true},
		{"fe80::1", true},
		{"fd00::1", true},
		// special ranges
		{"0.0.0.0", true},
		{"0.1.2.3", true},
		{"100.64.0.1", true},
		{"100.127.255.254", true},
		{"192.0.0.1", true},
		{"192.0.2.1", true},
		{"198.18.0.1", true},
		{"198.19.255.255", true},
		{"198.51.100.1", true},
		{"203.0.113.1", true},
		{"224.0.0.1", true},
		{"240.0.0.1", true},
		{"255.255.255.255", true},
		{"::", true},
		{"ff02::1", true},
		{"2001:db8::1", true},
		{"2001:0:4136:e378:8000:63bf:3fff:fdd2", true}, // Teredo
		{"2002:c000:0204::1", true},                    // 6to4
		{"100::1", true},
		// embedded IPv4
		{"::ffff:127.0.0.1", true},
		{"::ffff:10.0.0.1", true},
		{"::ffff:100.64.0.1", true},
		{"64:ff9b::7f00:1", true},       // NAT64 of 127.0.0.1
		{"64:ff9b::a9fe:a9fe", true},    // NAT64 of 169.254.169.254
		{"64:ff9b::6440:1", true},       // NAT64 of 100.64.0.1
		{"64:ff9b:1::a00:1", true},      // local-use NAT64 of 10.0.0.1
		{"64:ff9b:1:0:a:0:100:0", true}, // local-use NAT64, non-/96 layout
		{"::127.0.0.1", true},           // IPv4-compatible
	}
	for _, tt := range tests {
		ip := net.ParseIP(tt.ip)
		if ip == nil {
			t.Fatalf("bad test ip %q", tt.ip)
		}
		if got := isPrivateIP(ip); got != tt.want {
			t.Errorf("isPrivateIP(%s) = %v, want %v", tt.ip, got, tt.want)
		}
	}
	if !isPrivateIP(nil) {
		t.Error("isPrivateIP(nil) should be true")
	}
}

func TestValidateOutboundURL(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name         string
		url          string
		allowPrivate bool
		wantErr      bool
	}{
		{"public ip", "https://8.8.8.8/hook", false, false},
		{"loopback", "http://127.0.0.1:8080/", false, true},
		{"loopback allowed", "http://127.0.0.1:8080/", true, false},
		{"cgnat", "http://100.64.0.1/", false, true},
		{"nat64 loopback", "http://[64:ff9b::7f00:1]/", false, true},
		{"mapped loopback", "http://[::ffff:127.0.0.1]/", false, true},
		{"bad scheme", "ftp://8.8.8.8/", false, true},
		{"no host", "http:///x", false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateOutboundURL(ctx, tt.url, tt.allowPrivate)
			if (err != nil) != tt.wantErr {
				t.Errorf("err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestPrivateOutboundForcedOverride(t *testing.T) {
	const privateURL = "http://10.1.2.3:8080/hook"
	t.Setenv(AllowPrivateOutboundEnv, "")
	if err := ValidateOutboundURL(context.Background(), privateURL, false); err == nil {
		t.Fatal("private ip must be rejected by default")
	}
	// Only the exact value "true" enables the override.
	t.Setenv(AllowPrivateOutboundEnv, "1")
	if err := ValidateOutboundURL(context.Background(), privateURL, false); err == nil {
		t.Fatal("override must require the value \"true\"")
	}
	t.Setenv(AllowPrivateOutboundEnv, "true")
	if err := ValidateOutboundURL(context.Background(), privateURL, false); err != nil {
		t.Fatalf("override should allow private ip: %v", err)
	}
}

func TestSafeHTTPClientPrivateOverride(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	get := func() error {
		resp, err := NewSafeHTTPClient(2 * time.Second).Get(srv.URL) // 127.0.0.1
		if err == nil {
			resp.Body.Close()
		}
		return err
	}

	for _, v := range []string{"", "1", "TRUE"} {
		t.Setenv(AllowPrivateOutboundEnv, v)
		if err := get(); err == nil {
			t.Fatalf("loopback must be refused with %s=%q", AllowPrivateOutboundEnv, v)
		}
	}
	t.Setenv(AllowPrivateOutboundEnv, "true")
	if err := get(); err != nil {
		t.Fatalf("loopback should be reachable with override: %v", err)
	}
}

func TestCheckPrivateOutboundAllowed(t *testing.T) {
	tests := []struct {
		name, val, env string
		wantErr        bool
	}{
		{"unset in production", "", "production", false},
		{"enabled in production", "true", "production", true},
		{"enabled in e2e", "true", "e2e", false},
		{"enabled in development", "true", "development", false},
		{"not exactly true in production", "1", "production", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(AllowPrivateOutboundEnv, tt.val)
			if err := CheckPrivateOutboundAllowed(tt.env); (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}
