package discover

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"ccfleet/internal/proto"
)

// cmdTimeout bounds every external command run during discovery.
const cmdTimeout = 5 * time.Second

// Run executes name args... and returns stdout. On failure the error includes
// trimmed stderr. Stdout is returned even when the command exits non-zero.
func Run(ctx context.Context, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, cmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = CleanEnv()
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	if err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = strings.TrimSpace(out.String())
		}
		if msg != "" {
			err = fmt.Errorf("%s: %w: %s", name, err, Truncate(msg, 300))
		} else {
			err = fmt.Errorf("%s: %w", name, err)
		}
	}
	return out.String(), err
}

// CleanEnv returns the process environment without variables that make tmux
// or screen think they are nested inside the agent's own session.
func CleanEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "TMUX=") || strings.HasPrefix(kv, "TMUX_PANE=") || strings.HasPrefix(kv, "STY=") || strings.HasPrefix(kv, "WINDOW=") {
			continue
		}
		env = append(env, kv)
	}
	return env
}

// Has reports whether a binary is on PATH.
func Has(bin string) bool {
	_, err := exec.LookPath(bin)
	return err == nil
}

// Kinds lists the session kinds available on this machine.
func Kinds() []string {
	var k []string
	if Has("tmux") {
		k = append(k, proto.KindTmux)
	}
	if Has("screen") {
		k = append(k, proto.KindScreen)
	}
	return k
}

// ProcessTable runs ps once and parses it.
func ProcessTable(ctx context.Context) (*ProcTable, error) {
	out, err := Run(ctx, "ps", PSArgs...)
	if err != nil && out == "" {
		return nil, err
	}
	return ParsePS(out), nil
}

// TmuxSessions lists tmux sessions; nil (no error) when tmux is missing or no
// server is running.
func TmuxSessions(ctx context.Context) []TmuxSession {
	if !Has("tmux") {
		return nil
	}
	out, err := Run(ctx, "tmux", "list-sessions", "-F", TmuxSessionFormat)
	if err != nil {
		return nil
	}
	return ParseTmuxSessions(out)
}

// ScreenSessions lists screen sessions; nil when screen is missing.
func ScreenSessions(ctx context.Context) []ScreenEntry {
	if !Has("screen") {
		return nil
	}
	out, _ := Run(ctx, "screen", "-ls") // exits 1 when sessions exist on many builds
	return ParseScreenLS(out, nil)
}

// TmuxCapture returns the visible content of the active pane of a session.
func TmuxCapture(ctx context.Context, name string) (string, error) {
	return Run(ctx, "tmux", "capture-pane", "-p", "-t", "="+name+":")
}

// Options tune Discover.
type Options struct {
	// NoScreenPreview disables screen previews (ScreenCapture: a brief
	// invisible extra display per session, refreshed in the background).
	NoScreenPreview bool
	// NoPreview disables previews entirely.
	NoPreview bool
	// PreviewOnly, if set, limits previews to sessions whose name it accepts
	// (tests use it so they never capture a user's real sessions).
	PreviewOnly func(name string) bool
}

// Discover returns all tmux and screen sessions on this machine, sorted by
// kind and name. Missing tmux/screen yield no sessions and no error.
func Discover(ctx context.Context, opt Options) ([]proto.Session, error) {
	tbl, err := ProcessTable(ctx)
	if err != nil {
		tbl = &ProcTable{ByPID: map[int]*Proc{}, Children: map[int][]int{}}
	}
	var res []proto.Session
	res = append(res, discoverTmux(ctx, tbl, opt)...)
	res = append(res, discoverScreen(ctx, tbl, opt)...)
	return res, nil
}

func discoverTmux(ctx context.Context, tbl *ProcTable, opt Options) []proto.Session {
	sess := TmuxSessions(ctx)
	if len(sess) == 0 {
		return nil
	}
	paneOut, _ := Run(ctx, "tmux", "list-panes", "-a", "-F", TmuxPaneFormat)
	return BuildTmuxSessions(sess, ParseTmuxPanes(paneOut), tbl, func(name string) string {
		if opt.NoPreview || (opt.PreviewOnly != nil && !opt.PreviewOnly(name)) {
			return ""
		}
		out, err := TmuxCapture(ctx, name)
		if err != nil {
			return ""
		}
		return LastLine(out)
	})
}

// BuildTmuxSessions combines tmux listings with the process table. preview
// may be nil.
func BuildTmuxSessions(sess []TmuxSession, panes []TmuxPane, tbl *ProcTable, preview func(name string) string) []proto.Session {
	var res []proto.Session
	for _, s := range sess {
		ps := proto.Session{
			ID:       proto.KindTmux + ":" + s.Name,
			Kind:     proto.KindTmux,
			Name:     s.Name,
			Attached: s.Attached,
			Created:  s.Created,
			Windows:  s.Windows,
		}
		var roots []int
		for _, p := range panes {
			if p.Session != s.Name {
				continue
			}
			roots = append(roots, p.PID)
			if p.WindowActive && p.PaneActive {
				ps.Cwd = p.Path
				ps.Command = p.Command
			}
		}
		if tbl != nil {
			ps.Agent = tbl.DetectAgent(roots...)
		}
		if preview != nil {
			ps.Preview = preview(s.Name)
		}
		res = append(res, ps)
	}
	sort.Slice(res, func(i, j int) bool { return res[i].Name < res[j].Name })
	return res
}

func discoverScreen(ctx context.Context, tbl *ProcTable, opt Options) []proto.Session {
	entries := ScreenSessions(ctx)
	if len(entries) == 0 {
		return nil
	}
	if !opt.NoPreview && !opt.NoScreenPreview {
		screenPreviews.prune(entries)
	}
	return BuildScreenSessions(entries, tbl, ProcCwd, func(e ScreenEntry) string {
		if opt.NoPreview || opt.NoScreenPreview || (opt.PreviewOnly != nil && !opt.PreviewOnly(e.Name)) {
			return ""
		}
		return screenPreviews.get(e, tbl)
	})
}

// screenPreviewTTL is how often a screen session's preview is re-captured.
const screenPreviewTTL = 20 * time.Second

// previewCache refreshes screen previews in the background so a discovery
// pass never waits on attach captures; at most 2 run at once.
type previewCache struct {
	mu       sync.Mutex
	m        map[string]previewEntry
	inflight map[string]bool
	sem      chan struct{}
}

type previewEntry struct {
	text string
	at   time.Time
}

var screenPreviews = &previewCache{
	m: map[string]previewEntry{}, inflight: map[string]bool{}, sem: make(chan struct{}, 2),
}

func (c *previewCache) get(e ScreenEntry, tbl *ProcTable) string {
	id := e.ID()
	c.mu.Lock()
	defer c.mu.Unlock()
	ent, ok := c.m[id]
	if (!ok || time.Since(ent.at) > screenPreviewTTL) && !c.inflight[id] {
		c.inflight[id] = true
		go c.refresh(e, tbl)
	}
	return ent.text
}

func (c *previewCache) refresh(e ScreenEntry, tbl *ProcTable) {
	c.sem <- struct{}{}
	defer func() { <-c.sem }()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	text, err := ScreenCapture(ctx, e, tbl)
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.inflight, e.ID())
	if err == nil {
		c.m[e.ID()] = previewEntry{text: LastLine(text), at: time.Now()}
	} else {
		old := c.m[e.ID()]
		c.m[e.ID()] = previewEntry{text: old.text, at: time.Now()} // retry after the TTL
	}
}

// prune drops cache entries of sessions that no longer exist.
func (c *previewCache) prune(entries []ScreenEntry) {
	live := map[string]bool{}
	for _, e := range entries {
		live[e.ID()] = true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for id := range c.m {
		if !live[id] {
			delete(c.m, id)
		}
	}
}

// BuildScreenSessions combines `screen -ls` entries with the process table.
// cwd and preview may be nil.
func BuildScreenSessions(entries []ScreenEntry, tbl *ProcTable, cwd func(pid int) string, preview func(ScreenEntry) string) []proto.Session {
	var res []proto.Session
	for _, e := range entries {
		ps := proto.Session{
			ID:       proto.KindScreen + ":" + e.ID(),
			Kind:     proto.KindScreen,
			Name:     e.Name,
			Attached: e.Attached,
			Created:  e.Created,
		}
		if tbl != nil {
			kids := tbl.Children[e.PID]
			ps.Windows = len(kids)
			if len(kids) > 0 {
				// Foreground process of the window shells' ttys; screen does
				// not expose the active window, so take the deepest one.
				best, bestDepth := 0, -1
				for _, k := range kids {
					leaf := tbl.Foreground(k)
					d := tbl.depthFrom(leaf, e.PID)
					if d > bestDepth || (d == bestDepth && leaf > best) {
						best, bestDepth = leaf, d
					}
				}
				if p := tbl.ByPID[best]; p != nil {
					ps.Command = p.Comm
				}
				if cwd != nil {
					ps.Cwd = cwd(best)
				}
			}
			ps.Agent = tbl.DetectAgent(kids...)
		}
		if preview != nil {
			ps.Preview = preview(e)
		}
		res = append(res, ps)
	}
	sort.Slice(res, func(i, j int) bool {
		if res[i].Name != res[j].Name {
			return res[i].Name < res[j].Name
		}
		return res[i].ID < res[j].ID
	})
	return res
}

// FindScreen returns the screen entry whose "pid.name" equals id.
func FindScreen(entries []ScreenEntry, id string) (ScreenEntry, bool) {
	for _, e := range entries {
		if e.ID() == id {
			return e, true
		}
	}
	return ScreenEntry{}, false
}

// ParseID splits a Session.ID into kind and the kind-specific name:
// "tmux:<name>" -> ("tmux", name); "screen:<pid>.<name>" -> ("screen", "pid.name").
func ParseID(id string) (kind, rest string, err error) {
	i := strings.IndexByte(id, ':')
	if i <= 0 || i == len(id)-1 {
		return "", "", fmt.Errorf("invalid session id %q", id)
	}
	kind, rest = id[:i], id[i+1:]
	switch kind {
	case proto.KindTmux:
		return kind, rest, nil
	case proto.KindScreen:
		dot := strings.IndexByte(rest, '.')
		if dot <= 0 || dot == len(rest)-1 {
			return "", "", fmt.Errorf("invalid screen session id %q", id)
		}
		if _, err := strconv.Atoi(rest[:dot]); err != nil {
			return "", "", fmt.Errorf("invalid screen session id %q", id)
		}
		return kind, rest, nil
	}
	return "", "", fmt.Errorf("unknown session kind %q", kind)
}
