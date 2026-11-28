package store

import (
	"os"
	"testing"
)

// client-go >= 0.35 lists via a streaming watch (WatchListClient) by default,
// which the fake dynamic client does not implement; fall back to a plain
// List+Watch so informers sync in tests.
func TestMain(m *testing.M) {
	if os.Getenv("KUBE_FEATURE_WatchListClient") == "" {
		os.Setenv("KUBE_FEATURE_WatchListClient", "false")
	}
	os.Exit(m.Run())
}
