package agent

import (
	"path/filepath"
	"time"

	"ccfleet/internal/proto"
)

// eventResendInterval is a safety-net tick for the event sender: a drain is
// normally driven by the spool's Ready signal, but a periodic tick covers any
// missed wakeup. It does not cause within-connection retransmits (the sender
// only sends events past its cursor); resends happen on reconnect.
const eventResendInterval = 5 * time.Second

// DefaultEventSpoolDir is the local event spool directory, a sibling of the
// recording spool (~/.local/state/cc-fleet/event-spool, honouring
// XDG_STATE_HOME), so offline events survive a power loss or agent restart.
func DefaultEventSpoolDir() string {
	rec := DefaultRecordDir()
	return filepath.Join(filepath.Dir(rec), "event-spool")
}

// eventSendLoop delivers spooled SessionEvents to the hub as TypeEvent frames
// while the connection lives. On connect it resends every un-acked event from
// the last ack (backlog + anything sent-but-not-acked before the last break),
// then sends newly appended events as they arrive. A send failure means the
// connection is dead; the loop returns and the next connection resumes from the
// last ack. The hub acks each event by id (TypeEventAck), which conn.dispatch
// routes to EventSpool.Ack to advance and truncate the spool.
//
// The loop is owned by the connection: it starts in serve and returns when the
// connection context is cancelled, so no goroutine leaks across reconnects. The
// sender cursor (sentSeq) is per-connection, so a reconnect naturally resends
// everything the hub has not yet acked.
func (c *conn) eventSendLoop() {
	sp := c.a.evspool
	if sp == nil {
		return
	}
	var sentSeq int64
	drain := func() bool {
		for {
			recs := sp.Unacked(sentSeq)
			if len(recs) == 0 {
				return true
			}
			for i := range recs {
				ev := recs[i].Event
				if err := c.send(&proto.Msg{Type: proto.TypeEvent, Event: &ev}); err != nil {
					return false
				}
				sentSeq = recs[i].Seq
			}
		}
	}
	if !drain() { // resend the un-acked backlog immediately on connect
		return
	}
	t := time.NewTicker(eventResendInterval)
	defer t.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-sp.Ready():
			if !drain() {
				return
			}
		case <-t.C:
			if !drain() {
				return
			}
		}
	}
}
