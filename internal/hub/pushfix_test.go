package hub

import (
	"testing"
	"time"
)

func TestValidatePushEndpoint(t *testing.T) {
	bad := []string{
		"http://example.com/push",        // not https
		"ftp://example.com/push",         // not https
		"https://127.0.0.1/push",         // loopback
		"https://localhost/push",         // resolves to loopback
		"https://10.0.0.1/push",          // private
		"https://192.168.1.5/push",       // private
		"https://169.254.169.254/latest", // link-local (cloud metadata)
		"https://[::1]/push",             // loopback v6
		"not a url",
		"",
	}
	for _, e := range bad {
		if err := validatePushEndpoint(e); err == nil {
			t.Errorf("validatePushEndpoint(%q) = nil, want error", e)
		}
	}
}

// Two machines of the same owner may hold identically-named sessions; an
// approval on each must not be throttled against the other.
func TestThrottleKeyPerMachine(t *testing.T) {
	pm := &pushManager{last: map[throttleKey]time.Time{}}
	a := throttleKey{owner: "u", machine: "m1", session: "tmux:work", kind: "approval"}
	b := throttleKey{owner: "u", machine: "m2", session: "tmux:work", kind: "approval"}
	if !pm.allow(a) {
		t.Fatal("first allow(m1) = false")
	}
	if !pm.allow(b) {
		t.Fatal("allow(m2) = false; machine not part of throttle key")
	}
	if pm.allow(a) {
		t.Fatal("second allow(m1) within window = true; should throttle")
	}
}
