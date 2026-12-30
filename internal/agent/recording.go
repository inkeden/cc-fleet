package agent

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"ccfleet/internal/control"
	"ccfleet/internal/discover"
	"ccfleet/internal/proto"
	"ccfleet/internal/record"
)

// DefaultRecordDir is the local recording spool directory
// (~/.local/state/cc-fleet/rec-spool, honouring XDG_STATE_HOME).
func DefaultRecordDir() string {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		if home, err := os.UserHomeDir(); err == nil {
			base = filepath.Join(home, ".local", "state")
		}
	}
	if base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "cc-fleet", "rec-spool")
}

// recSendLoop drains the recording spool to the hub as TypeRec frames while the
// connection lives. On connect it first flushes any backlog that accumulated
// while disconnected (resume), then batches events (<= 64 KiB) at most once a
// second. A send failure means the connection is dead: the batch is released
// unsent so the next connection re-sends it (nothing is lost).
func (c *conn) recSendLoop() {
	if c.a.rec == nil {
		return
	}
	sp := c.a.rec.Spool()
	drain := func() bool {
		for {
			evs := sp.Batch(record.MaxBatchBytes)
			if len(evs) == 0 {
				return true
			}
			if err := c.send(&proto.Msg{Type: proto.TypeRec, Rec: &proto.RecBatch{Events: evs}}); err != nil {
				sp.Abort()
				return false
			}
			sp.Commit()
		}
	}
	if !drain() { // flush backlog immediately on connect
		return
	}
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
			if !drain() {
				return
			}
		}
	}
}

// adjustAttached corrects the Attached flag so the recording observers do not
// appear as viewers:
//   - tmux: the recording client is control-mode; set Attached from the count
//     of non-control-mode clients (also hides any other control-mode client).
//   - screen: the recording display is one extra display, so a session we
//     record that screen does not report as multi-display has only our display
//     attached; report it detached.
func (c *conn) adjustAttached(sess []proto.Session) {
	ctx, cancel := context.WithTimeout(c.ctx, 4*time.Second)
	defer cancel()

	recording := c.a.rec.Recording()
	var (
		tmuxAtt    map[string]bool
		tmuxDone   bool
		tmuxOK     bool
		screenM    map[string]bool
		screenDone bool
		screenOK   bool
	)
	for i := range sess {
		s := &sess[i]
		switch s.Kind {
		case proto.KindTmux:
			if !tmuxDone {
				tmuxAtt, tmuxOK = control.TmuxNonControlAttached(ctx)
				tmuxDone = true
			}
			if tmuxOK {
				s.Attached = tmuxAtt[s.Name]
			}
		case proto.KindScreen:
			if !recording[s.ID] {
				continue
			}
			if !screenDone {
				screenM, screenOK = control.ScreenMulti(ctx)
				screenDone = true
			}
			if screenOK {
				// Only our display attached (not multi) => really detached.
				s.Attached = s.Attached && screenM[screenIDOf(s.ID)]
			}
		}
	}
}

// screenIDOf turns a "screen:<pid>.<name>" session ID into the "<pid>.<name>"
// form ScreenMulti keys by.
func screenIDOf(id string) string {
	if _, rest, err := discover.ParseID(id); err == nil {
		return rest
	}
	return id
}
