package control

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"ccfleet/internal/discover"
	"ccfleet/internal/proto"
)

// Integration tests create real sessions. SAFETY: they only ever touch
// sessions whose names start with "ccf-test-"; every mutating call goes
// through mustTest which refuses anything else.

const testPrefix = "ccf-test-"

func mustTest(t *testing.T, id string) {
	t.Helper()
	_, rest, err := discover.ParseID(id)
	if err != nil {
		t.Fatalf("bad id %q: %v", id, err)
	}
	name := rest
	if i := strings.IndexByte(rest, '.'); i >= 0 && strings.HasPrefix(id, "screen:") {
		name = rest[i+1:]
	}
	if !strings.HasPrefix(name, testPrefix) {
		t.Fatalf("SAFETY: refusing to touch non-test session %q", id)
	}
}

// isTestName limits discovery previews to test sessions so the tests never
// capture (attach to) a user's real sessions.
func isTestName(name string) bool { return strings.HasPrefix(name, testPrefix) }

func uniq(kind string) string {
	return fmt.Sprintf("%s%s-%d-%d", testPrefix, kind, os.Getpid(), time.Now().UnixNano()%1e6)
}

func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func snap(t *testing.T, ctx context.Context, id string) string {
	t.Helper()
	mustTest(t, id)
	s, err := Snapshot(ctx, proto.SnapshotParams{Session: id, Lines: 100})
	if err != nil {
		t.Fatalf("snapshot %s: %v", id, err)
	}
	return s.Text
}

func cleanup(t *testing.T, id *string) {
	t.Cleanup(func() {
		if *id == "" {
			return
		}
		mustTest(t, *id)
		_ = Kill(context.Background(), proto.TargetParams{Session: *id})
	})
}

func runLifecycle(t *testing.T, kind string) {
	if !discover.Has(kind) {
		t.Skipf("%s not installed", kind)
	}
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	name := uniq(kind)
	var id string
	cleanup(t, &id)

	dir := t.TempDir()
	s, err := Create(ctx, proto.CreateParams{Kind: kind, Name: name, Cwd: dir, Command: "echo hello-$((40+2))"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	id = s.ID
	mustTest(t, id)
	if s.Kind != kind || s.Name != name {
		t.Fatalf("unexpected session %+v", s)
	}
	if _, err := Create(ctx, proto.CreateParams{Kind: kind, Name: name}); err == nil {
		t.Fatalf("duplicate create succeeded")
	}
	for _, bad := range []string{"ccf-test-bad name", "ccf-test-py3.12", "ccf-test-a:b"} {
		if _, err := Create(ctx, proto.CreateParams{Kind: kind, Name: bad}); err == nil {
			t.Fatalf("invalid name %q accepted", bad)
		}
	}
	waitFor(t, "command output", func() bool { return strings.Contains(snap(t, ctx, id), "hello-42") })

	// Discovery sees it with the right cwd.
	waitFor(t, "discover cwd", func() bool {
		all, _ := discover.Discover(ctx, discover.Options{PreviewOnly: isTestName})
		for _, x := range all {
			if x.ID == id {
				return x.Cwd == dir && x.Preview != ""
			}
		}
		return false
	})

	// Rename.
	newName := name + "-r"
	s, err = Rename(ctx, proto.RenameParams{Session: id, Name: newName})
	if err != nil {
		t.Fatalf("rename: %v", err)
	}
	id = s.ID
	mustTest(t, id)
	if s.Name != newName {
		t.Fatalf("rename result %+v", s)
	}

	// Send text with characters special to screen's stuff parser and shells.
	tricky := `printf '%s\n' 'a^b\c $HOME "q" ~x'`
	if err := Send(ctx, proto.SendParams{Session: id, Text: tricky, Enter: true}); err != nil {
		t.Fatalf("send: %v", err)
	}
	waitFor(t, "tricky output", func() bool {
		for _, l := range strings.Split(snap(t, ctx, id), "\n") {
			if strings.TrimSpace(l) == `a^b\c $HOME "q" ~x` {
				return true
			}
		}
		return false
	})

	// CJK / wide characters must survive the snapshot (screen: attach capture,
	// not hardcopy, which drops the high bytes of wide characters).
	cjk := "中文测试 ✓ 日本語 한국어 ok"
	if err := Send(ctx, proto.SendParams{Session: id, Text: "printf '%s\\n' '" + cjk + "'", Enter: true}); err != nil {
		t.Fatalf("send cjk: %v", err)
	}
	waitFor(t, "cjk output", func() bool {
		for _, l := range strings.Split(snap(t, ctx, id), "\n") {
			if strings.TrimSpace(l) == cjk {
				return true
			}
		}
		return false
	})

	// Trailing ";" and "\;" must arrive intact (tmux treats a trailing ";" in
	// argv as a command separator).
	if err := Send(ctx, proto.SendParams{Session: id, Text: `echo semi-a; echo semi-b\;`, Enter: true}); err != nil {
		t.Fatalf("send semicolons: %v", err)
	}
	waitFor(t, "semicolon output", func() bool { return strings.Contains(snap(t, ctx, id), "\nsemi-b;") })

	// Keys: start a blocking command, interrupt it with C-c, then use Up to
	// recall history.
	if err := Send(ctx, proto.SendParams{Session: id, Text: "sleep 300", Enter: true}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if err := Send(ctx, proto.SendParams{Session: id, Keys: []string{"C-c"}}); err != nil {
		t.Fatal(err)
	}
	if err := Send(ctx, proto.SendParams{Session: id, Text: "echo after-$((1+1))", Keys: []string{"Space", "BSpace"}, Enter: true}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "after C-c", func() bool { return strings.Contains(snap(t, ctx, id), "after-2") })
	if err := Send(ctx, proto.SendParams{Session: id, Keys: []string{"Up"}, Enter: true}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "history recall", func() bool { return strings.Count(snap(t, ctx, id), "\nafter-2") >= 2 })
	if err := Send(ctx, proto.SendParams{Session: id, Keys: []string{"NoSuchKey"}}); err == nil {
		t.Fatal("unknown key accepted")
	}

	// Snapshot line limit.
	sn, err := Snapshot(ctx, proto.SnapshotParams{Session: id, Lines: 2})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(strings.Split(sn.Text, "\n")); n > 2 {
		t.Fatalf("snapshot returned %d lines, want <= 2", n)
	}

	// Kill.
	if err := Kill(ctx, proto.TargetParams{Session: id}); err != nil {
		t.Fatalf("kill: %v", err)
	}
	gone := id
	waitFor(t, "session gone", func() bool {
		_, err := resolve(ctx, gone)
		return err != nil
	})
	id = ""
	if err := Kill(ctx, proto.TargetParams{Session: gone}); err == nil {
		t.Fatal("killing a missing session succeeded")
	}
}

// TestSendPaste verifies SendParams.Paste wraps text in bracketed-paste markers
// so multi-line prompts arrive as one paste. cat -v echoes control bytes
// visibly (ESC -> "^["), so the markers show up on screen as "^[[200~…^[[201~".
func TestSendPaste(t *testing.T) {
	ctx := context.Background()
	name := testPrefix + "paste"
	s, err := Create(ctx, proto.CreateParams{Kind: proto.KindTmux, Name: name, Cwd: "/tmp"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	id := s.ID
	mustTest(t, id)
	defer Kill(ctx, proto.TargetParams{Session: id})

	if err := Send(ctx, proto.SendParams{Session: id, Text: "cat -v", Enter: true}); err != nil {
		t.Fatalf("start cat: %v", err)
	}
	// Confirm cat is running and echoing before pasting (a single probe byte).
	if err := Send(ctx, proto.SendParams{Session: id, Text: "Z"}); err != nil {
		t.Fatalf("probe: %v", err)
	}
	waitFor(t, "cat echoing", func() bool { return strings.Contains(snap(t, ctx, id), "Z") })

	if err := Send(ctx, proto.SendParams{Session: id, Text: "line1\nline2", Paste: true}); err != nil {
		t.Fatalf("paste: %v", err)
	}
	waitFor(t, "bracketed paste markers", func() bool {
		out := snap(t, ctx, id)
		return strings.Contains(out, "^[[200~line1") && strings.Contains(out, "line2^[[201~")
	})
}

func TestIntegrationTmux(t *testing.T)   { runLifecycle(t, proto.KindTmux) }
func TestIntegrationScreen(t *testing.T) { runLifecycle(t, proto.KindScreen) }
