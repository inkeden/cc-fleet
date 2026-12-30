package agent

import (
	"context"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"time"

	"ccfleet/internal/control"
	"ccfleet/internal/discover"
	"ccfleet/internal/proto"
)

// Backend performs the machine-local work. The default implementation uses
// the discover and control packages; tests substitute a fake.
type Backend interface {
	Sessions(ctx context.Context) ([]proto.Session, error)
	Create(ctx context.Context, p proto.CreateParams) (proto.Session, error)
	Kill(ctx context.Context, p proto.TargetParams) error
	Rename(ctx context.Context, p proto.RenameParams) (proto.Session, error)
	Send(ctx context.Context, p proto.SendParams) error
	Snapshot(ctx context.Context, p proto.SnapshotParams) (proto.Snapshot, error)
	// AttachCommand returns argv attaching a terminal client to the session.
	AttachCommand(ctx context.Context, session string, readonly bool) ([]string, error)
}

// LocalBackend is the real Backend.
type LocalBackend struct {
	Discover discover.Options
}

func (b LocalBackend) Sessions(ctx context.Context) ([]proto.Session, error) {
	return discover.Discover(ctx, b.Discover)
}
func (LocalBackend) Create(ctx context.Context, p proto.CreateParams) (proto.Session, error) {
	return control.Create(ctx, p)
}
func (LocalBackend) Kill(ctx context.Context, p proto.TargetParams) error {
	return control.Kill(ctx, p)
}
func (LocalBackend) Rename(ctx context.Context, p proto.RenameParams) (proto.Session, error) {
	return control.Rename(ctx, p)
}
func (LocalBackend) Send(ctx context.Context, p proto.SendParams) error { return control.Send(ctx, p) }
func (LocalBackend) Snapshot(ctx context.Context, p proto.SnapshotParams) (proto.Snapshot, error) {
	return control.Snapshot(ctx, p)
}
func (LocalBackend) AttachCommand(ctx context.Context, session string, readonly bool) ([]string, error) {
	argv, err := control.AttachCommand(ctx, session, readonly)
	if err != nil || !readonly {
		return argv, err
	}
	return tmuxReadOnlyArgv(argv, tmuxSupportsAttachFlags()), nil
}

// tmuxReadOnlyArgv upgrades a read-only tmux attach ("attach-session -r") to
// "attach-session -f read-only,ignore-size" when supported, so the viewer's
// terminal size never shrinks the session for other clients. Other argv is
// returned unchanged.
func tmuxReadOnlyArgv(argv []string, supported bool) []string {
	if !supported || len(argv) == 0 || filepath.Base(argv[0]) != "tmux" {
		return argv
	}
	sub := -1
	for i, a := range argv[1:] {
		if a == "attach-session" || a == "attach" || a == "a" {
			sub = i + 1
			break
		}
	}
	if sub < 0 {
		return argv
	}
	for i := sub + 1; i < len(argv); i++ {
		if argv[i] == "-t" {
			break // the target follows; no -r before it
		}
		if argv[i] == "-r" {
			out := make([]string, 0, len(argv)+1)
			out = append(out, argv[:i]...)
			out = append(out, "-f", "read-only,ignore-size")
			return append(out, argv[i+1:]...)
		}
	}
	return argv
}

var (
	tmuxVersionRE = regexp.MustCompile(`(\d+)\.(\d+)`)
	tmuxMasterRE  = regexp.MustCompile(`\bmaster\b`)
)

// tmuxVersionAtLeast32 parses `tmux -V` output ("tmux 3.6", "tmux 3.2a",
// "tmux next-3.4", "tmux master") and reports whether it is 3.2 or newer
// (attach-session -f read-only,ignore-size).
func tmuxVersionAtLeast32(v string) bool {
	m := tmuxVersionRE.FindStringSubmatch(v)
	if m == nil {
		return tmuxMasterRE.MatchString(v) // development build
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	return major > 3 || (major == 3 && minor >= 2)
}

var tmuxFlagsOnce struct {
	sync.Once
	ok bool
}

// tmuxSupportsAttachFlags checks the local tmux version once per process.
func tmuxSupportsAttachFlags() bool {
	tmuxFlagsOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "tmux", "-V").Output()
		tmuxFlagsOnce.ok = err == nil && tmuxVersionAtLeast32(string(out))
	})
	return tmuxFlagsOnce.ok
}
