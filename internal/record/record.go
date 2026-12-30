// Package record implements machine-side session recording for the cc-fleet
// agent (see docs/PROTOCOL.md section 7). It attaches a read-only observer to
// every tmux/screen session, decodes its byte stream into proto.RecEvent, and
// spools the events to disk so none are lost across a hub reconnect.
//
// Safety is paramount: a recorder must never change what the user sees or the
// size of their window, and must never write a command into a session. tmux is
// observed with a read-only control-mode client; screen with an invisible
// extra display that tracks the window size (the same technique the discover
// package uses for screen previews). Sessions that cannot be observed safely
// are skipped and logged, never disturbed.
package record

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"ccfleet/internal/proto"
)

// Tunables.
const (
	// DefaultSpoolMaxBytes bounds the on-disk spool. Over it, the oldest
	// events are dropped and counted.
	DefaultSpoolMaxBytes = 64 << 20 // 64 MiB
	// DefaultMemQueue bounds the in-memory queue in front of the disk spool.
	DefaultMemQueue = 4096
	// MaxBatchBytes is the soft cap on one RecBatch frame's events.
	MaxBatchBytes = 64 << 10 // 64 KiB
)

// logf matches log.Printf / testing.T.Logf.
type logf = func(format string, args ...any)

// starter runs a per-session recorder. It blocks until ctx is cancelled or the
// session ends, emitting output events through emit. It must return promptly
// after ctx is done. A starter that cannot safely observe the session logs why
// and returns without emitting.
type starter func(ctx context.Context, s proto.Session, emit func(proto.RecEvent), logf logf)

// recUnit is one running per-session recorder.
type recUnit struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// Recorder manages one recorder per discovered session and spools their events.
type Recorder struct {
	spool     *Spool
	directDir string
	logf      logf

	mem        chan proto.RecEvent
	memDropped atomic.Uint64

	startTmux   starter
	startScreen starter

	// onApproval, when set, is called when a Codex session's output stream shows
	// an approval-request OSC 9 notification. The agent wires it to post a
	// waiting_approval SessionEvent (Codex's notify hook never fires for
	// approvals; see osc9.go). It is set once at startup, before any recorder
	// runs, so it needs no lock.
	onApproval func(session, detail string)

	mu      sync.Mutex
	enabled bool
	units   map[string]*recUnit // session ID -> running recorder

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// New opens the spool under spoolDir and returns a Recorder that is enabled by
// default (recording is on unless the hub turns it off; see PROTOCOL.md §7).
func New(spoolDir string, maxSpool int64, logf logf) (*Recorder, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	sp, err := OpenSpool(spoolDir, maxSpool, logf)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &Recorder{
		spool:       sp,
		directDir:   filepath.Join(spoolDir, directSubdir),
		logf:        logf,
		mem:         make(chan proto.RecEvent, DefaultMemQueue),
		startTmux:   recordTmux,
		startScreen: recordScreen,
		enabled:     true,
		units:       map[string]*recUnit{},
		ctx:         ctx,
		cancel:      cancel,
	}
	r.wg.Add(2)
	go r.drain()
	go r.ingestDirect()
	return r, nil
}

// SetApprovalHook installs the callback invoked when a Codex session's output
// shows an approval-request OSC 9 notification. Call it once before recorders
// start (e.g. right after New); it is not safe to change concurrently.
func (r *Recorder) SetApprovalHook(fn func(session, detail string)) { r.onApproval = fn }

// Spool returns the durable spool the agent drains to the hub.
func (r *Recorder) Spool() *Spool { return r.spool }

// Enabled reports whether recording is currently on.
func (r *Recorder) Enabled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.enabled
}

// MemDropped is how many events were dropped because the in-memory queue was
// full (disk could not keep up).
func (r *Recorder) MemDropped() uint64 { return r.memDropped.Load() }

// SetEnabled turns recording on or off for the whole machine. Turning it off
// stops every running recorder; turning it on lets the next Update start them.
func (r *Recorder) SetEnabled(on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.enabled == on {
		return
	}
	r.enabled = on
	if !on {
		for _, u := range r.units {
			u.cancel()
		}
	}
	r.logf("record: enabled=%v", on)
}

// Recording returns the set of session IDs currently being recorded. The agent
// uses it to correct the Attached flag for screen sessions it observes.
func (r *Recorder) Recording() map[string]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := make(map[string]bool, len(r.units))
	for id := range r.units {
		m[id] = true
	}
	return m
}

// Update reconciles the running recorders against the discovered sessions:
// it starts a recorder for each new tmux/screen session and stops recorders
// whose session has disappeared. It is a no-op while recording is disabled.
func (r *Recorder) Update(sessions []proto.Session) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.enabled || r.ctx.Err() != nil {
		return
	}
	live := make(map[string]bool, len(sessions))
	for _, s := range sessions {
		if s.Kind != proto.KindTmux && s.Kind != proto.KindScreen {
			continue
		}
		live[s.ID] = true
		if _, ok := r.units[s.ID]; !ok {
			r.launchLocked(s)
		}
	}
	for id, u := range r.units {
		if !live[id] {
			u.cancel() // the watcher goroutine removes it once it exits
		}
	}
}

// launchLocked starts a recorder for s. r.mu must be held.
func (r *Recorder) launchLocked(s proto.Session) {
	var fn starter
	switch s.Kind {
	case proto.KindTmux:
		fn = r.startTmux
	case proto.KindScreen:
		fn = r.startScreen
	default:
		return
	}
	ctx, cancel := context.WithCancel(r.ctx)
	u := &recUnit{cancel: cancel, done: make(chan struct{})}
	r.units[s.ID] = u
	// For a Codex session, tee the output stream through an OSC 9 scanner so an
	// approval request (which Codex never reports via its notify hook) still
	// surfaces as a waiting_approval status. Non-Codex sessions keep the plain
	// emit, so no other program's OSC 9 can be mistaken for an approval.
	emit := r.emit
	if s.Agent == "codex" && r.onApproval != nil {
		// One scanner per pane: tmux control mode interleaves %output from every
		// pane of the session, and feeding distinct byte streams into a single
		// buffer would splice one pane's bytes into another's half-read OSC 9
		// sequence. screen is single-stream (pane ""), so it uses one scanner.
		scanners := map[string]*osc9Scanner{}
		emit = func(ev proto.RecEvent) {
			if ev.Dir == "o" && len(ev.Data) > 0 {
				sc := scanners[ev.Pane]
				if sc == nil {
					sc = newOSC9Scanner(s.ID, r.onApproval)
					scanners[ev.Pane] = sc
				}
				sc.feed(ev.Data)
			}
			r.emit(ev)
		}
	}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer close(u.done)
		fn(ctx, s, emit, r.logf)
	}()
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		<-u.done
		r.mu.Lock()
		if r.units[s.ID] == u {
			delete(r.units, s.ID)
		}
		r.mu.Unlock()
	}()
}

// emit queues an event for the spool. It never blocks: if the in-memory queue
// is full it drops the event and counts it.
func (r *Recorder) emit(ev proto.RecEvent) {
	if ev.T == 0 {
		ev.T = time.Now().UnixMilli()
	}
	select {
	case r.mem <- ev:
	default:
		r.memDropped.Add(1)
	}
}

// drain moves queued events to the disk spool.
func (r *Recorder) drain() {
	defer r.wg.Done()
	for {
		select {
		case ev := <-r.mem:
			r.spool.Append(ev)
		case <-r.ctx.Done():
			for { // flush what is already queued so it survives to next run
				select {
				case ev := <-r.mem:
					r.spool.Append(ev)
				default:
					return
				}
			}
		}
	}
}

// Close stops all recorders, flushes the queue and closes the spool.
func (r *Recorder) Close() {
	r.cancel()
	r.wg.Wait()
	r.spool.Close()
}
