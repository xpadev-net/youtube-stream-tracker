// Package monitortoken derives and verifies per-monitor internal API tokens.
//
// Each worker Pod receives a token that is only valid for its own monitor ID:
//
//	token = hex(HMAC-SHA256(internalAPIKey, "monitor-token:" + monitorID))
//
// A compromised worker therefore cannot call the internal API of another
// monitor, and it never learns the gateway's master internal key.
package monitortoken

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
)

// Derive returns the internal API token for monitorID.
func Derive(internalAPIKey, monitorID string) string {
	mac := hmac.New(sha256.New, []byte(internalAPIKey))
	mac.Write([]byte("monitor-token:" + monitorID))
	return hex.EncodeToString(mac.Sum(nil))
}

// Verify reports whether token is the valid token for monitorID (constant time).
func Verify(internalAPIKey, monitorID, token string) bool {
	return subtle.ConstantTimeCompare([]byte(Derive(internalAPIKey, monitorID)), []byte(token)) == 1
}
