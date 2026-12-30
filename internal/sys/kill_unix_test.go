//go:build !windows

package sys

import (
	"syscall"
	"testing"
)

func TestParseSignal(t *testing.T) {
	cases := []struct {
		in   string
		want syscall.Signal
		ok   bool
	}{
		{"", syscall.SIGTERM, true},
		{"TERM", syscall.SIGTERM, true},
		{"term", syscall.SIGTERM, true},
		{"SIGKILL", syscall.SIGKILL, true},
		{"kill", syscall.SIGKILL, true},
		{"9", syscall.SIGKILL, true},
		{"HUP", syscall.SIGHUP, true},
		{"INT", syscall.SIGINT, true},
		{"BOGUS", 0, false},
		{"0", 0, false},
		{"999", 0, false},
	}
	for _, c := range cases {
		got, ok := parseSignal(c.in)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("parseSignal(%q) = %v,%v want %v,%v", c.in, got, ok, c.want, c.ok)
		}
	}
}
