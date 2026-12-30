//go:build windows

package agent

// Windows session backend: ConPTY-hosted managed sessions. Windows has no
// tmux/screen, so the agent self-manages sessions. Each session owns a ConPTY
// plus a shell child process; the backend keeps a registry of them. Terminal
// streams subscribe to a session's live output (term_windows.go) rather than
// re-attaching (ConPTY cannot be re-attached), so many viewers can share one
// session. Output/input are mirrored to the local recording spool via the
// direct-recording path.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ccfleet/internal/discover"
	"ccfleet/internal/proto"
	"ccfleet/internal/record"
)

// kindWindows is the Session.Kind for ConPTY-hosted sessions. It is a Windows
// agent concept (there is no tmux/screen), kept local since proto's kind set is
// frozen for this milestone.
const kindWindows = "windows"

const (
	winRingBytes   = 256 << 10 // snapshot ring buffer per session
	winSubChanSize = 512       // buffered output chunks per terminal viewer
)

// winBackend is the Windows Backend implementation.
type winBackend struct {
	spoolDir string // recording spool (direct path); "" disables recording
	recOn    atomic.Bool

	mu   sync.Mutex
	sess map[string]*winSession
}

// newWinBackend builds the backend. opts is accepted for parity with the Unix
// backend but unused (there is nothing to discover on Windows).
func newWinBackend(_ discover.Options) *winBackend {
	b := &winBackend{
		spoolDir: DefaultRecordDir(),
		sess:     map[string]*winSession{},
	}
	b.recOn.Store(true) // full recording by default; the hub toggles via SetRecording
	return b
}

// SetRecording honors the hub's per-machine recording switch (RecordConfig).
// When off, ConPTY session output/input are not written to the spool. It
// satisfies the recToggler interface the agent's RecordConfig handler probes.
func (b *winBackend) SetRecording(on bool) { b.recOn.Store(on) }

func (b *winBackend) recording() bool { return b.recOn.Load() }

// winSub is one terminal viewer subscribed to a session's output.
type winSub struct {
	ch       chan []byte
	done     chan struct{} // closed when the session ends
	readonly bool
	// desynced is set when a chunk was dropped because this viewer's channel was
	// full. The pump then re-sends a fresh screen (clear + ring snapshot) so the
	// viewer self-heals instead of being left with broken escape sequences.
	desynced atomic.Bool
}

// winSession is one ConPTY-hosted session.
type winSession struct {
	be      *winBackend
	id      string
	name    string
	command string
	created int64
	pty     *conPTY

	mu       sync.Mutex
	cols     uint16
	rows     uint16
	subs     map[*winSub]struct{}
	ring     []byte
	ended    bool
	exitCode uint32
	rec      *record.DirectWriter
}

func winID(name string) string { return kindWindows + ":" + name }

// defaultShell picks the managed session's shell: PowerShell if present, else
// the classic command prompt.
func defaultShell() string {
	for _, p := range []string{"pwsh.exe", "powershell.exe"} {
		if _, err := exec.LookPath(p); err == nil {
			return p
		}
	}
	return "cmd.exe"
}

func (b *winBackend) Sessions(context.Context) ([]proto.Session, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]proto.Session, 0, len(b.sess))
	for _, ws := range b.sess {
		out = append(out, ws.describe())
	}
	return out, nil
}

func (b *winBackend) Create(_ context.Context, p proto.CreateParams) (proto.Session, error) {
	if !proto.NameRe.MatchString(p.Name) {
		return proto.Session{}, fmt.Errorf("invalid session name %q", p.Name)
	}
	id := winID(p.Name)

	b.mu.Lock()
	if _, ok := b.sess[id]; ok {
		b.mu.Unlock()
		return proto.Session{}, fmt.Errorf("session %q already exists", p.Name)
	}
	b.mu.Unlock()

	shell := defaultShell()
	cols, rows := uint16(defaultTermCols), uint16(defaultTermRows)
	pty, err := startConPTY([]string{shell}, expandCwd(p.Cwd), cols, rows)
	if err != nil {
		return proto.Session{}, err
	}

	ws := &winSession{
		be:      b,
		id:      id,
		name:    p.Name,
		command: shell,
		created: time.Now().Unix(),
		pty:     pty,
		cols:    cols,
		rows:    rows,
		subs:    map[*winSub]struct{}{},
	}
	if b.spoolDir != "" {
		if w, err := record.OpenDirectWriter(b.spoolDir, id); err == nil {
			ws.rec = w
		}
	}

	b.mu.Lock()
	// Re-check for a race on the same name.
	if _, ok := b.sess[id]; ok {
		b.mu.Unlock()
		pty.Close()
		if ws.rec != nil {
			_ = ws.rec.Close()
		}
		return proto.Session{}, fmt.Errorf("session %q already exists", p.Name)
	}
	b.sess[id] = ws
	b.mu.Unlock()

	go ws.readLoop()

	// Mirror the Unix contract: if a command was given, type it into the shell
	// so the session survives the command's exit.
	if strings.TrimSpace(p.Command) != "" {
		ws.command = p.Command
		ws.writeInput([]byte(p.Command + "\r\n"))
	}
	return ws.describe(), nil
}

func (b *winBackend) Kill(_ context.Context, p proto.TargetParams) error {
	ws := b.get(p.Session)
	if ws == nil {
		return fmt.Errorf("no such session %q", p.Session)
	}
	ws.pty.terminate() // child dies -> readLoop sees EOF, Waits, ends & unregisters (single Close)
	return nil
}

func (b *winBackend) Rename(_ context.Context, p proto.RenameParams) (proto.Session, error) {
	if !proto.NameRe.MatchString(p.Name) {
		return proto.Session{}, fmt.Errorf("invalid session name %q", p.Name)
	}
	newID := winID(p.Name)
	b.mu.Lock()
	defer b.mu.Unlock()
	ws := b.sess[p.Session]
	if ws == nil {
		return proto.Session{}, fmt.Errorf("no such session %q", p.Session)
	}
	if _, ok := b.sess[newID]; ok && newID != p.Session {
		return proto.Session{}, fmt.Errorf("session %q already exists", p.Name)
	}
	delete(b.sess, p.Session)
	ws.mu.Lock()
	ws.name = p.Name
	ws.id = newID
	ws.mu.Unlock()
	b.sess[newID] = ws
	return ws.describe(), nil
}

func (b *winBackend) Send(_ context.Context, p proto.SendParams) error {
	ws := b.get(p.Session)
	if ws == nil {
		return fmt.Errorf("no such session %q", p.Session)
	}
	var buf []byte
	if p.Text != "" {
		if p.Paste {
			buf = append(buf, "\x1b[200~"...)
			buf = append(buf, []byte(p.Text)...)
			buf = append(buf, "\x1b[201~"...)
		} else {
			buf = append(buf, []byte(p.Text)...)
		}
	}
	for _, k := range p.Keys {
		b, ok := winKeyBytes(k)
		if !ok {
			return fmt.Errorf("unknown key %q", k)
		}
		buf = append(buf, b...)
	}
	if p.Enter {
		buf = append(buf, '\r')
	}
	ws.writeInput(buf)
	return nil
}

func (b *winBackend) Snapshot(_ context.Context, p proto.SnapshotParams) (proto.Snapshot, error) {
	ws := b.get(p.Session)
	if ws == nil {
		return proto.Snapshot{}, fmt.Errorf("no such session %q", p.Session)
	}
	return proto.Snapshot{Session: p.Session, Text: ws.snapshot(p.Lines, p.ANSI)}, nil
}

// AttachCommand is unused on Windows: terminal streams subscribe to the live
// session output directly (see term_windows.go) because a ConPTY cannot be
// re-attached by spawning a client.
func (b *winBackend) AttachCommand(context.Context, string, bool) ([]string, error) {
	return nil, errors.New("windows uses in-process ConPTY streams, not an attach command")
}

func (b *winBackend) get(id string) *winSession {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sess[id]
}

// ---- winSession ----

func (ws *winSession) describe() proto.Session {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return proto.Session{
		ID:       ws.id,
		Kind:     kindWindows,
		Name:     ws.name,
		Attached: len(ws.subs) > 0,
		Created:  ws.created,
		Windows:  1,
		Command:  ws.command,
	}
}

func (ws *winSession) readLoop() {
	buf := make([]byte, 32*1024)
	for {
		n, err := ws.pty.out.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			ws.onOutput(chunk)
		}
		if err != nil {
			break
		}
	}
	code, _ := ws.pty.Wait()
	ws.end(code)
}

func (ws *winSession) onOutput(chunk []byte) {
	ws.mu.Lock()
	ws.ring = appendRing(ws.ring, chunk, winRingBytes)
	rec := ws.rec
	id := ws.id
	cols, rows := int(ws.cols), int(ws.rows)
	subs := make([]*winSub, 0, len(ws.subs))
	for s := range ws.subs {
		subs = append(subs, s)
	}
	ws.mu.Unlock()

	for _, s := range subs {
		select {
		case s.ch <- chunk:
		default:
			// Viewer is too slow: dropping the chunk rather than stalling the
			// whole session (and every other viewer) is deliberate, but mark the
			// viewer desynced so the pump re-sends a full fresh screen instead of
			// leaving it with corrupted escape sequences.
			s.desynced.Store(true)
		}
	}
	if rec != nil && ws.be.recording() {
		_ = rec.Write(proto.RecEvent{Session: id, Dir: "o", Data: chunk, Cols: cols, Rows: rows})
	}
}

// ringSnapshot returns a copy of the current output ring (the recent screen
// bytes), used to re-sync a viewer that fell behind.
func (ws *winSession) ringSnapshot() []byte {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	out := make([]byte, len(ws.ring))
	copy(out, ws.ring)
	return out
}

func (ws *winSession) writeInput(b []byte) {
	if len(b) == 0 {
		return
	}
	ws.mu.Lock()
	rec := ws.rec
	id := ws.id
	ended := ws.ended
	ws.mu.Unlock()
	if ended {
		return
	}
	_, _ = ws.pty.in.Write(b)
	if rec != nil && ws.be.recording() {
		data := make([]byte, len(b))
		copy(data, b)
		_ = rec.Write(proto.RecEvent{Session: id, Dir: "i", Data: data})
	}
}

func (ws *winSession) resize(cols, rows uint16) {
	ws.mu.Lock()
	ws.cols, ws.rows = cols, rows
	ended := ws.ended
	ws.mu.Unlock()
	if !ended {
		_ = ws.pty.Resize(cols, rows)
	}
}

// subscribe registers a viewer and returns it plus the current ring snapshot to
// replay so a new viewer sees the live screen.
func (ws *winSession) subscribe(readonly bool) (*winSub, []byte, bool) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if ws.ended {
		return nil, nil, false
	}
	s := &winSub{ch: make(chan []byte, winSubChanSize), done: make(chan struct{}), readonly: readonly}
	ws.subs[s] = struct{}{}
	replay := make([]byte, len(ws.ring))
	copy(replay, ws.ring)
	return s, replay, true
}

func (ws *winSession) unsubscribe(s *winSub) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	delete(ws.subs, s)
}

func (ws *winSession) end(code uint32) {
	ws.mu.Lock()
	if ws.ended {
		ws.mu.Unlock()
		return
	}
	ws.ended = true
	ws.exitCode = code
	subs := make([]*winSub, 0, len(ws.subs))
	for s := range ws.subs {
		subs = append(subs, s)
	}
	rec := ws.rec
	ws.rec = nil
	ws.mu.Unlock()

	for _, s := range subs {
		close(s.done)
	}
	if rec != nil {
		_ = rec.Close()
	}
	ws.pty.Close()

	ws.be.mu.Lock()
	if ws.be.sess[ws.id] == ws {
		delete(ws.be.sess, ws.id)
	}
	ws.be.mu.Unlock()
}

func (ws *winSession) snapshot(lines int, ansi bool) string {
	if lines <= 0 {
		lines = 200
	} else if lines > 5000 {
		lines = 5000
	}
	ws.mu.Lock()
	data := make([]byte, len(ws.ring))
	copy(data, ws.ring)
	ws.mu.Unlock()

	text := string(data)
	if !ansi {
		text = stripANSI(text)
	}
	return tailLines(text, lines)
}

// appendRing appends b to ring, keeping at most max trailing bytes.
func appendRing(ring, b []byte, max int) []byte {
	ring = append(ring, b...)
	if len(ring) > max {
		ring = append(ring[:0], ring[len(ring)-max:]...)
	}
	return ring
}

func tailLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// stripANSI removes CSI/OSC escape sequences for a plain-text snapshot. It is a
// pragmatic stripper (not a full terminal model); the hub renders live terminal
// bytes elsewhere.
func stripANSI(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != 0x1b {
			if c != '\r' {
				b.WriteByte(c)
			}
			continue
		}
		// ESC: skip the escape sequence.
		i++
		if i >= len(s) {
			break
		}
		switch s[i] {
		case '[': // CSI ... final byte in 0x40-0x7e
			i++
			for i < len(s) && (s[i] < 0x40 || s[i] > 0x7e) {
				i++
			}
		case ']': // OSC ... terminated by BEL or ESC \
			i++
			for i < len(s) && s[i] != 0x07 {
				if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
					i++
					break
				}
				i++
			}
		default:
			// Two-char escape (e.g. ESC(B); already consumed the second byte.
		}
	}
	return b.String()
}

// winKeyBytes maps a SendParams key name to the bytes typed into the ConPTY.
func winKeyBytes(k string) ([]byte, bool) {
	m := map[string]string{
		"Enter": "\r", "Escape": "\x1b", "Tab": "\t", "BSpace": "\x7f",
		"Up": "\x1b[A", "Down": "\x1b[B", "Right": "\x1b[C", "Left": "\x1b[D",
		"Home": "\x1b[H", "End": "\x1b[F", "PageUp": "\x1b[5~", "PageDown": "\x1b[6~",
		"Space": " ",
		"C-c":   "\x03", "C-d": "\x04", "C-z": "\x1a", "C-l": "\x0c", "C-r": "\x12",
		"C-a": "\x01", "C-e": "\x05", "C-u": "\x15",
	}
	v, ok := m[k]
	return []byte(v), ok
}

// expandCwd expands a leading ~ to the user's home directory. An empty string
// means "inherit the agent's directory".
func expandCwd(cwd string) string {
	if cwd == "" {
		return ""
	}
	if cwd == "~" {
		home, _ := os.UserHomeDir()
		return home
	}
	if strings.HasPrefix(cwd, "~/") || strings.HasPrefix(cwd, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			return home + cwd[1:]
		}
	}
	return cwd
}
