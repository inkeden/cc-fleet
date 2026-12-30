package events

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"ccfleet/internal/proto"
)

func portServer(t *testing.T, file string) (*Server, chan *proto.SessionEvent) {
	t.Helper()
	got := make(chan *proto.SessionEvent, 4)
	s := NewServer(NewTable(), func(ev *proto.SessionEvent) { got <- ev }, nil, t.Logf)
	if err := s.UsePortFile([]string{file}); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(DefaultEventAddr); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, got
}

// Two system users with an agent each: hooks reach their own agent only.
func TestEventsReachOwnAgentOnly(t *testing.T) {
	fa, fb := filepath.Join(t.TempDir(), "s", "p.json"), filepath.Join(t.TempDir(), "s", "p.json")
	sa, gotA := portServer(t, fa)
	_, gotB := portServer(t, fb)
	pb, err := readPortFile(fb)
	if err != nil {
		t.Fatal(err)
	}
	ev := &proto.SessionEvent{Session: "tmux:b", Type: proto.EventStop, Message: "bob-secret"}
	if err := PostEvent(pb.Addr, pb.Secret, ev); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gotB:
	case <-time.After(2 * time.Second):
		t.Fatal("bob's agent got nothing")
	}
	// Bob's secret, or none, is worthless at Alice's agent.
	for _, s := range []string{"", pb.Secret} {
		if err := PostEvent(sa.Addr(), s, ev); err == nil {
			t.Error("alice's agent accepted a foreign event")
		}
	}
	if len(gotA) != 0 {
		t.Error("bob's event reached alice's agent")
	}
	if fi, _ := os.Stat(fa); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Errorf("port file mode %v", fi.Mode())
	}
}

func TestPortFileOwnership(t *testing.T) {
	old := portRecheck
	portRecheck = 20 * time.Millisecond
	t.Cleanup(func() { portRecheck = old })
	f := filepath.Join(t.TempDir(), "p.json")
	// Left behind by a crashed agent: replaced.
	if err := writePortFile(f, Port{Addr: "127.0.0.1:1", Secret: "x"}); err != nil {
		t.Fatal(err)
	}
	s1, _ := portServer(t, f)
	if p, _ := readPortFile(f); p.Addr != s1.Addr() {
		t.Fatalf("stale file kept: %+v", p)
	}
	// A second agent of the same user leaves it alone, and takes over later.
	s2, _ := portServer(t, f)
	time.Sleep(100 * time.Millisecond)
	if p, _ := readPortFile(f); p.Addr != s1.Addr() {
		t.Fatalf("running agent lost its hooks: %+v", p)
	}
	_ = s1.Close()
	for i := 0; ; i++ {
		if p, _ := readPortFile(f); p.Addr == s2.Addr() {
			break
		}
		if i > 100 {
			t.Fatal("second agent never took over")
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = s2.Close()
	if _, err := os.Stat(f); !os.IsNotExist(err) {
		t.Fatalf("file left after a clean stop: %v", err)
	}
}
