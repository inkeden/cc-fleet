package events

import (
	"testing"
	"time"

	"ccfleet/internal/proto"
)

// TestServerRoundTrip posts a permission_prompt event to the loopback port and
// asserts the status table changed and the event was forwarded.
func TestServerRoundTrip(t *testing.T) {
	tbl := NewTable()
	forwarded := make(chan *proto.SessionEvent, 1)
	changed := make(chan struct{}, 1)
	srv := NewServer(tbl,
		func(ev *proto.SessionEvent) { forwarded <- ev },
		func() { changed <- struct{}{} },
		t.Logf)
	if err := srv.Start("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	ev := &proto.SessionEvent{
		Session: "tmux:ccf-test-x",
		Agent:   "claude",
		Type:    proto.EventNotification,
		Notif:   "permission_prompt",
		Status:  proto.StatusWaitingApproval,
		T:       time.Now().UnixMilli(),
	}
	if err := PostEvent(srv.Addr(), "", ev); err != nil {
		t.Fatal(err)
	}

	select {
	case got := <-forwarded:
		eq(t, got.Session, "tmux:ccf-test-x")
		eq(t, got.Status, proto.StatusWaitingApproval)
	case <-time.After(2 * time.Second):
		t.Fatal("event was not forwarded")
	}
	select {
	case <-changed:
	case <-time.After(2 * time.Second):
		t.Fatal("onChange not fired")
	}
	eq(t, tbl.Status("tmux:ccf-test-x"), proto.StatusWaitingApproval)
}

func TestServerRejectsNonLoopback(t *testing.T) {
	srv := NewServer(NewTable(), nil, nil, t.Logf)
	if err := srv.Start("0.0.0.0:0"); err == nil {
		_ = srv.Close()
		t.Fatal("non-loopback bind should be rejected")
	}
}
