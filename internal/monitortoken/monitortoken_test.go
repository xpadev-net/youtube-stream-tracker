package monitortoken

import "testing"

func TestDeriveVerify(t *testing.T) {
	tok := Derive("master", "mon-a")
	if tok == "master" || tok == Derive("master", "mon-b") || tok == Derive("other", "mon-a") {
		t.Fatal("token must be unique per key and monitor")
	}
	if !Verify("master", "mon-a", tok) {
		t.Fatal("valid token rejected")
	}
	if Verify("master", "mon-b", tok) || Verify("master", "mon-a", "master") || Verify("master", "mon-a", "") {
		t.Fatal("invalid token accepted")
	}
}
