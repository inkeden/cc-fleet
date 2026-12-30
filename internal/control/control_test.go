package control

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ccfleet/internal/proto"
)

func TestScreenStuffEscape(t *testing.T) {
	cases := map[string]string{
		`plain text`:   `plain text`,
		`a^b`:          `a\^b`,
		`back\slash`:   `back\\slash`,
		`$HOME ${X}`:   `\$HOME \${X}`,
		`"q" 'q'`:      `"q" 'q'`,
		"\x1b[A\x03\r": "\x1b[A\x03\r",
		`\101`:         `\\101`,
		"中文":           "中文",
	}
	for in, want := range cases {
		if got := ScreenStuffEscape(in); got != want {
			t.Errorf("ScreenStuffEscape(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestKeys(t *testing.T) {
	for _, k := range proto.KeyNames {
		if _, err := KeyBytes(k); err != nil {
			t.Error(err)
		}
		if _, err := TmuxKey(k); err != nil {
			t.Error(err)
		}
	}
	want := map[string]string{"Escape": "\x1b", "C-c": "\x03", "Up": "\x1b[A", "Enter": "\r", "BSpace": "\x7f", "Space": " "}
	for k, w := range want {
		if b, _ := KeyBytes(k); b != w {
			t.Errorf("KeyBytes(%s) = %q, want %q", k, b, w)
		}
	}
	if _, err := KeyBytes("F13"); err == nil {
		t.Error("unknown key accepted")
	}
}

func TestChunkString(t *testing.T) {
	s := strings.Repeat("a中", 100) // 400 bytes
	chunks := chunkString(s, 7)
	if strings.Join(chunks, "") != s {
		t.Fatal("chunks do not reassemble")
	}
	for _, c := range chunks {
		if len(c) > 7 || !isValidUTF8(c) {
			t.Fatalf("bad chunk %q", c)
		}
	}
	if len(chunkString("", 5)) != 0 {
		t.Fatal("empty")
	}
}

func isValidUTF8(s string) bool { return strings.ToValidUTF8(s, "\x00") == s }

func TestExpandHome(t *testing.T) {
	home, _ := os.UserHomeDir()
	for in, want := range map[string]string{"": home, "~": home, "~/x/y": filepath.Join(home, "x/y"), "/abs": "/abs", "rel": "rel"} {
		got, err := ExpandHome(in)
		if err != nil || got != want {
			t.Errorf("ExpandHome(%q) = %q, %v", in, got, err)
		}
	}
}

func TestValidation(t *testing.T) {
	ctx := context.Background()
	if _, err := Create(ctx, proto.CreateParams{Kind: "tmux", Name: "-bad"}); err == nil {
		t.Error("bad name accepted")
	}
	if _, err := Create(ctx, proto.CreateParams{Kind: "zellij", Name: "ccf-test-x", Cwd: "/"}); err == nil {
		t.Error("bad kind accepted")
	}
	if _, err := Create(ctx, proto.CreateParams{Kind: "tmux", Name: "ccf-test-x", Cwd: "/nonexistent/dir"}); err == nil {
		t.Error("bad cwd accepted")
	}
	if _, err := Rename(ctx, proto.RenameParams{Session: "tmux:ccf-test-nope", Name: "a b"}); err == nil {
		t.Error("bad rename accepted")
	}
	if err := Send(ctx, proto.SendParams{Session: "tmux:ccf-test-nope", Keys: []string{"Bogus"}}); err == nil {
		t.Error("bad key accepted")
	}
	if err := Kill(ctx, proto.TargetParams{Session: "bogus"}); err == nil {
		t.Error("bad id accepted")
	}
}
