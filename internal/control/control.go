// Package control implements the session.* RPC methods for tmux and screen.
package control

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"ccfleet/internal/discover"
	"ccfleet/internal/proto"
)

const (
	defaultSnapshotLines = 200
	maxSnapshotLines     = 5000
	stuffChunk           = 256 // bytes per `screen -X stuff` call
)

// run is the command runner (overridable in tests).
var run = discover.Run

// target is a resolved session.
type target struct {
	kind string
	name string // tmux: session name; screen: session name (no pid)
	sid  string // screen: "pid.name"
	pid  int    // screen pid
}

func (t target) tmuxSession() string { return "=" + t.name }       // exact session match
func (t target) tmuxPane() string    { return "=" + t.name + ":" } // active pane of the session

func (t target) id() string {
	if t.kind == proto.KindTmux {
		return proto.KindTmux + ":" + t.name
	}
	return proto.KindScreen + ":" + t.sid
}

// resolve parses a Session.ID and checks that the session exists.
func resolve(ctx context.Context, id string) (target, error) {
	kind, rest, err := discover.ParseID(id)
	if err != nil {
		return target{}, err
	}
	switch kind {
	case proto.KindTmux:
		if !discover.Has("tmux") {
			return target{}, errors.New("tmux is not installed")
		}
		if !tmuxExists(ctx, rest) {
			return target{}, fmt.Errorf("session %s not found", id)
		}
		return target{kind: kind, name: rest}, nil
	case proto.KindScreen:
		if !discover.Has("screen") {
			return target{}, errors.New("screen is not installed")
		}
		e, ok := discover.FindScreen(discover.ScreenSessions(ctx), rest)
		if !ok {
			return target{}, fmt.Errorf("session %s not found", id)
		}
		return target{kind: kind, name: e.Name, sid: e.ID(), pid: e.PID}, nil
	}
	return target{}, fmt.Errorf("unknown session kind %q", kind)
}

func tmuxExists(ctx context.Context, name string) bool {
	_, err := run(ctx, "tmux", "has-session", "-t", "="+name)
	return err == nil
}

func screenNameTaken(ctx context.Context, name string) bool {
	for _, e := range discover.ScreenSessions(ctx) {
		if e.Name == name {
			return true
		}
	}
	return false
}

// ExpandHome expands "~" and "~/x"; "" means the home directory.
func ExpandHome(p string) (string, error) {
	home, err := os.UserHomeDir()
	if p == "" || p == "~" {
		if err != nil {
			return "", err
		}
		return home, nil
	}
	if strings.HasPrefix(p, "~/") {
		if err != nil {
			return "", err
		}
		return filepath.Join(home, p[2:]), nil
	}
	return p, nil
}

// Shell returns the user's shell ($SHELL, default /bin/bash).
func Shell() string {
	if s := os.Getenv("SHELL"); s != "" {
		if _, err := exec.LookPath(s); err == nil {
			return s
		}
	}
	return "/bin/bash"
}

// Lookup returns the current proto.Session for id (no preview).
func Lookup(ctx context.Context, id string) (proto.Session, error) {
	all, err := discover.Discover(ctx, discover.Options{NoPreview: true})
	if err != nil {
		return proto.Session{}, err
	}
	for _, s := range all {
		if s.ID == id {
			return s, nil
		}
	}
	return proto.Session{}, fmt.Errorf("session %s not found", id)
}

// Create implements session.create.
func Create(ctx context.Context, p proto.CreateParams) (proto.Session, error) {
	if !proto.NameRe.MatchString(p.Name) {
		return proto.Session{}, fmt.Errorf("invalid session name %q", p.Name)
	}
	cwd, err := ExpandHome(p.Cwd)
	if err != nil {
		return proto.Session{}, err
	}
	if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
		return proto.Session{}, fmt.Errorf("cwd %q is not a directory", cwd)
	}
	shell := Shell()
	var t target
	switch p.Kind {
	case proto.KindTmux:
		if !discover.Has("tmux") {
			return proto.Session{}, errors.New("tmux is not installed")
		}
		if tmuxExists(ctx, p.Name) {
			return proto.Session{}, fmt.Errorf("tmux session %q already exists", p.Name)
		}
		if _, err := run(ctx, "tmux", "new-session", "-d", "-s", p.Name, "-c", cwd, shell, "-l"); err != nil {
			return proto.Session{}, err
		}
		t = target{kind: proto.KindTmux, name: p.Name}
	case proto.KindScreen:
		if !discover.Has("screen") {
			return proto.Session{}, errors.New("screen is not installed")
		}
		if screenNameTaken(ctx, p.Name) {
			return proto.Session{}, fmt.Errorf("screen session %q already exists", p.Name)
		}
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(cctx, "screen", "-U", "-dmS", p.Name, shell, "-l")
		cmd.Dir = cwd
		cmd.Env = discover.CleanEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			return proto.Session{}, fmt.Errorf("screen: %v: %s", err, strings.TrimSpace(string(out)))
		}
		var found bool
		for i := 0; i < 50 && !found; i++ {
			for _, e := range discover.ScreenSessions(ctx) {
				if e.Name == p.Name {
					t = target{kind: proto.KindScreen, name: e.Name, sid: e.ID(), pid: e.PID}
					found = true
				}
			}
			if !found {
				time.Sleep(50 * time.Millisecond)
			}
		}
		if !found {
			return proto.Session{}, errors.New("screen session did not appear after creation")
		}
	default:
		return proto.Session{}, fmt.Errorf("unknown session kind %q", p.Kind)
	}
	if strings.TrimSpace(p.Command) != "" {
		if err := send(ctx, t, p.Command, nil, true, false); err != nil {
			return proto.Session{}, fmt.Errorf("session created but sending command failed: %w", err)
		}
	}
	s, err := Lookup(ctx, t.id())
	if err != nil {
		return proto.Session{ID: t.id(), Kind: t.kind, Name: t.name, Cwd: cwd}, nil
	}
	return s, nil
}

// Kill implements session.kill.
func Kill(ctx context.Context, p proto.TargetParams) error {
	t, err := resolve(ctx, p.Session)
	if err != nil {
		return err
	}
	if t.kind == proto.KindTmux {
		_, err = run(ctx, "tmux", "kill-session", "-t", t.tmuxSession())
		return err
	}
	_, err = run(ctx, "screen", "-S", t.sid, "-X", "quit")
	return err
}

// Rename implements session.rename.
func Rename(ctx context.Context, p proto.RenameParams) (proto.Session, error) {
	if !proto.NameRe.MatchString(p.Name) {
		return proto.Session{}, fmt.Errorf("invalid session name %q", p.Name)
	}
	t, err := resolve(ctx, p.Session)
	if err != nil {
		return proto.Session{}, err
	}
	var newID string
	if t.kind == proto.KindTmux {
		if t.name != p.Name && tmuxExists(ctx, p.Name) {
			return proto.Session{}, fmt.Errorf("tmux session %q already exists", p.Name)
		}
		if _, err := run(ctx, "tmux", "rename-session", "-t", t.tmuxSession(), p.Name); err != nil {
			return proto.Session{}, err
		}
		newID = proto.KindTmux + ":" + p.Name
	} else {
		if t.name != p.Name && screenNameTaken(ctx, p.Name) {
			return proto.Session{}, fmt.Errorf("screen session %q already exists", p.Name)
		}
		if _, err := run(ctx, "screen", "-S", t.sid, "-X", "sessionname", p.Name); err != nil {
			return proto.Session{}, err
		}
		newID = proto.KindScreen + ":" + strconv.Itoa(t.pid) + "." + p.Name
	}
	var s proto.Session
	for i := 0; i < 20; i++ {
		if s, err = Lookup(ctx, newID); err == nil {
			return s, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return proto.Session{}, fmt.Errorf("renamed, but %s not found afterwards", newID)
}

// Send implements session.send.
func Send(ctx context.Context, p proto.SendParams) error {
	for _, k := range p.Keys {
		if _, err := TmuxKey(k); err != nil {
			return err
		}
	}
	t, err := resolve(ctx, p.Session)
	if err != nil {
		return err
	}
	return send(ctx, t, p.Text, p.Keys, p.Enter, p.Paste)
}

// bracketed-paste markers (ESC[200~ ... ESC[201~) as tmux -H hex bytes.
var (
	pasteStartHex = []string{"1b", "5b", "32", "30", "30", "7e"}
	pasteEndHex   = []string{"1b", "5b", "32", "30", "31", "7e"}
)

func send(ctx context.Context, t target, text string, keys []string, enter bool, paste bool) error {
	wrap := paste && text != ""
	if t.kind == proto.KindTmux {
		if wrap {
			if _, err := run(ctx, "tmux", append([]string{"send-keys", "-t", t.tmuxPane(), "-H"}, pasteStartHex...)...); err != nil {
				return err
			}
		}
		// tmux treats an argument ending in ";" as a command separator, so a
		// trailing ";" would be dropped (and a trailing `\;` would lose its backslash):
		// type the trailing semicolons as hex instead.
		body := strings.TrimRight(text, ";")
		if body != "" {
			if _, err := run(ctx, "tmux", "send-keys", "-t", t.tmuxPane(), "-l", "--", body); err != nil {
				return err
			}
		}
		if n := len(text) - len(body); n > 0 {
			args := []string{"send-keys", "-t", t.tmuxPane(), "-H"}
			for i := 0; i < n; i++ {
				args = append(args, "3b")
			}
			if _, err := run(ctx, "tmux", args...); err != nil {
				return err
			}
		}
		if wrap {
			if _, err := run(ctx, "tmux", append([]string{"send-keys", "-t", t.tmuxPane(), "-H"}, pasteEndHex...)...); err != nil {
				return err
			}
		}
		var names []string
		for _, k := range keys {
			tk, err := TmuxKey(k)
			if err != nil {
				return err
			}
			names = append(names, tk)
		}
		if enter {
			names = append(names, "Enter")
		}
		if len(names) > 0 {
			args := append([]string{"send-keys", "-t", t.tmuxPane()}, names...)
			if _, err := run(ctx, "tmux", args...); err != nil {
				return err
			}
		}
		return nil
	}
	// screen: everything becomes raw bytes stuffed into the current window.
	var b strings.Builder
	if wrap {
		b.WriteString("\x1b[200~")
	}
	b.WriteString(text)
	if wrap {
		b.WriteString("\x1b[201~")
	}
	for _, k := range keys {
		kb, err := KeyBytes(k)
		if err != nil {
			return err
		}
		b.WriteString(kb)
	}
	if enter {
		b.WriteString("\r")
	}
	for _, chunk := range chunkString(b.String(), stuffChunk) {
		if _, err := run(ctx, "screen", "-S", t.sid, "-X", "stuff", ScreenStuffEscape(chunk)); err != nil {
			return err
		}
	}
	return nil
}

// Snapshot implements session.snapshot.
func Snapshot(ctx context.Context, p proto.SnapshotParams) (proto.Snapshot, error) {
	n := p.Lines
	if n <= 0 {
		n = defaultSnapshotLines
	}
	if n > maxSnapshotLines {
		n = maxSnapshotLines
	}
	t, err := resolve(ctx, p.Session)
	if err != nil {
		return proto.Snapshot{}, err
	}
	var text string
	if t.kind == proto.KindTmux {
		args := []string{"capture-pane", "-p", "-J", "-S", "-" + strconv.Itoa(n), "-t", t.tmuxPane()}
		if p.ANSI {
			args = append(args, "-e")
		}
		text, err = run(ctx, "tmux", args...)
		if err != nil {
			return proto.Snapshot{}, err
		}
	} else {
		// Visible screen via an invisible extra display: correct UTF-8/CJK.
		// screen offers no clean way to read its scrollback, so only the
		// visible window is returned.
		e, ok := discover.FindScreen(discover.ScreenSessions(ctx), t.sid)
		if !ok {
			return proto.Snapshot{}, fmt.Errorf("session %s not found", p.Session)
		}
		text, err = discover.ScreenCapture(ctx, e, nil)
		if err != nil {
			// No hardcopy fallback: it can flash "Screen image written" on the
			// user's displays and loses CJK text on screen 4.x.
			return proto.Snapshot{}, fmt.Errorf("screen snapshot unavailable: %w", err)
		}
	}
	return proto.Snapshot{Session: t.id(), Text: discover.TailLines(text, n)}, nil
}

// AttachCommand returns the argv that attaches a terminal client to session
// id (used by term.open). It never ends the session when the client exits.
// -u / -U force UTF-8 since the browser terminal (xterm.js) is always UTF-8.
func AttachCommand(ctx context.Context, id string, readonly bool) ([]string, error) {
	t, err := resolve(ctx, id)
	if err != nil {
		return nil, err
	}
	if t.kind == proto.KindTmux {
		if readonly {
			return []string{"tmux", "-u", "attach-session", "-r", "-t", t.tmuxSession()}, nil
		}
		return []string{"tmux", "-u", "attach-session", "-t", t.tmuxSession()}, nil
	}
	// screen has no read-only attach; the agent drops input for read-only streams.
	return []string{"screen", "-U", "-x", t.sid}, nil
}
