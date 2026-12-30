package discover

import (
	"strings"
	"testing"
	"time"
)

const psLinux = `      1       0       1       -1 systemd         /usr/lib/systemd/systemd --system
   1000       1    1000       -1 screen          SCREEN -S work
   1001    1000    1001     2001 bash            /bin/bash
   2001    1001    2001     2001 claude          claude --resume
   2050    2001    2050       -1 bash            /bin/bash -c sleep 5
   2051    2050    2050       -1 sleep           sleep 5
   1100       1    1100       -1 screen          SCREEN -dmS idle
   1101    1100    1101     1101 bash            /bin/bash
   3000       1    3000       -1 tmux: server    tmux new -s dev
   3001    3000    3001     3005 zsh             -zsh
   3005    3001    3005     3005 node            node /usr/lib/node_modules/@openai/codex/bin/codex.js
   4000       2       0       -1 kworker/u65:0   [kworker/u65:0]
`

const psMac = `  501     1   501   501 /Applications/Google Chrome.app/Contents/MacOS/Google Chrome /Applications/Google Chrome.app/Contents/MacOS/Google Chrome --type=renderer
  600     1   600   600 /usr/local/bin/claude claude
  601     1   601   601 -zsh -zsh
`

func TestParsePSLinux(t *testing.T) {
	tbl := ParsePS(psLinux)
	if len(tbl.ByPID) != 12 {
		t.Fatalf("got %d procs", len(tbl.ByPID))
	}
	p := tbl.ByPID[2001]
	if p.Comm != "claude" || p.PPID != 1001 || p.PGID != 2001 || p.TPGID != 2001 || strings.Join(p.Args, " ") != "claude --resume" {
		t.Fatalf("bad proc %+v", p)
	}
	if got := tbl.ByPID[4000].Comm; got != "u65:0" && got != "kworker/u65:0" {
		// path.Base of kernel thread names is harmless either way
		t.Fatalf("kworker comm %q", got)
	}
	if c := tbl.Children[1000]; len(c) != 1 || c[0] != 1001 {
		t.Fatalf("children of 1000: %v", c)
	}
	// "tmux: server" has a space; with no '/' in the line remainder we fall
	// back to the first token, which is acceptable.
	if tbl.ByPID[3000] == nil {
		t.Fatal("tmux server missing")
	}
}

func TestParsePSMac(t *testing.T) {
	tbl := ParsePS(psMac)
	if c := tbl.ByPID[501].Comm; c != "Google Chrome" {
		t.Fatalf("comm with spaces: %q", c)
	}
	if a := tbl.ByPID[501].Args; len(a) < 2 || a[len(a)-1] != "--type=renderer" {
		t.Fatalf("args: %q", a)
	}
	if c := tbl.ByPID[600].Comm; c != "claude" {
		t.Fatalf("comm basename: %q", c)
	}
	if c := tbl.ByPID[601].Comm; c != "-zsh" {
		t.Fatalf("login shell comm: %q", c)
	}
}

func TestForegroundAndAgent(t *testing.T) {
	tbl := ParsePS(psLinux)
	if fg := tbl.Foreground(1001); fg != 2001 {
		t.Fatalf("foreground of window shell = %d, want claude 2001", fg)
	}
	if fg := tbl.Foreground(1101); fg != 1101 {
		t.Fatalf("idle shell foreground = %d", fg)
	}
	if fg := tbl.Foreground(3001); fg != 3005 {
		t.Fatalf("zsh foreground = %d", fg)
	}
	if a := tbl.DetectAgent(1001); a != "claude" {
		t.Fatalf("agent = %q", a)
	}
	if a := tbl.DetectAgent(3001); a != "codex" {
		t.Fatalf("agent = %q", a)
	}
	if a := tbl.DetectAgent(1101); a != "" {
		t.Fatalf("agent = %q", a)
	}
	// Without tpgid info fall back to the deepest descendant.
	tbl.ByPID[1001].TPGID = -1
	if fg := tbl.Foreground(1001); fg != 2051 {
		t.Fatalf("fallback foreground = %d", fg)
	}
}

func TestAgentOf(t *testing.T) {
	cases := []struct {
		comm string
		args []string
		want string
	}{
		{"claude", []string{"claude"}, "claude"},
		{"node", []string{"node", "/usr/lib/node_modules/@anthropic-ai/claude-code/cli.js"}, "claude"},
		{"node", []string{"node", "/home/u/.local/bin/claude"}, "claude"},
		{"MainThread", []string{"/home/u/.local/bin/claude", "--resume"}, "claude"},
		{"codex", []string{"codex"}, "codex"},
		{"node", []string{"/usr/bin/node", "/usr/lib/node_modules/@openai/codex/bin/codex.js"}, "codex"},
		{"bash", []string{"/bin/bash", "-c", "claude"}, ""},
		{"vim", []string{"vim", "claude.md"}, ""},
		{"node", []string{"node", "server.js"}, ""},
	}
	for _, c := range cases {
		if got := AgentOf(&Proc{Comm: c.comm, Args: c.args}); got != c.want {
			t.Errorf("AgentOf(%q %q) = %q, want %q", c.comm, c.args, got, c.want)
		}
	}
}

func TestParseTmux(t *testing.T) {
	sess := ParseTmuxSessions("dev\t1\t1796736728\t3\nwork.x\t0\t1796700000\t1\n\nbroken\n")
	if len(sess) != 2 || sess[0] != (TmuxSession{"dev", true, 1796736728, 3}) || sess[1].Attached {
		t.Fatalf("sessions %+v", sess)
	}
	panes := ParseTmuxPanes("dev\t0\t1\t100\tbash\t/home/u\ndev\t1\t0\t101\tvim\t/tmp\ndev\t1\t1\t3001\tnode\t/home/u/my\tdir\nwork.x\t1\t1\t200\tbash\t/\n")
	if len(panes) != 4 || panes[2].Path != "/home/u/my\tdir" || panes[2].PID != 3001 {
		t.Fatalf("panes %+v", panes)
	}
	tbl := ParsePS(psLinux)
	res := BuildTmuxSessions(sess, panes, tbl, func(n string) string { return "p-" + n })
	if len(res) != 2 {
		t.Fatalf("res %+v", res)
	}
	d := res[0]
	if d.ID != "tmux:dev" || d.Command != "node" || d.Cwd != "/home/u/my\tdir" || d.Windows != 3 || !d.Attached || d.Agent != "codex" || d.Preview != "p-dev" {
		t.Fatalf("dev %+v", d)
	}
}

func TestParseTmuxAgent(t *testing.T) {
	tbl := ParsePS(psLinux)
	res := BuildTmuxSessions(
		[]TmuxSession{{Name: "a"}, {Name: "b"}},
		[]TmuxPane{{Session: "a", WindowActive: true, PaneActive: true, PID: 1101, Command: "bash"}, {Session: "a", PID: 3001}, {Session: "b", WindowActive: true, PaneActive: true, PID: 1101}},
		tbl, nil)
	if res[0].Agent != "codex" || res[0].Command != "bash" || res[1].Agent != "" {
		t.Fatalf("%+v", res)
	}
}

const screenLS = "There are screens on:\n" +
	"\t3280282.cc-tools\t(12/08/26 13:32:08)\t(Attached)\n" +
	"\t2518844.glxj.2\t(12/08/26 08:52:39)\t(Detached)\n" +
	"\t1234.nodate\t(Detached)\n" +
	"\t1235.multi\t(Multi, attached)\n" +
	"\t1236.multid\t(Multi, detached)\n" +
	"\t1237.dead\t(Dead ???)\n" +
	"\t1238.spaced name\t(12/08/2026 01:02:03 PM)\t(Attached)\n" +
	"6 Sockets in /run/screen/S-ubuntu.\n"

func TestParseScreenLS(t *testing.T) {
	es := ParseScreenLS(screenLS, time.UTC)
	if len(es) != 6 {
		t.Fatalf("got %d entries: %+v", len(es), es)
	}
	want := []ScreenEntry{
		{3280282, "cc-tools", time.Date(2026, 12, 8, 13, 32, 8, 0, time.UTC).Unix(), true},
		{2518844, "glxj.2", time.Date(2026, 12, 8, 8, 52, 39, 0, time.UTC).Unix(), false},
		{1234, "nodate", 0, false},
		{1235, "multi", 0, true},
		{1236, "multid", 0, false},
		{1238, "spaced name", time.Date(2026, 12, 8, 13, 2, 3, 0, time.UTC).Unix(), true},
	}
	for i, w := range want {
		if es[i] != w {
			t.Errorf("entry %d = %+v, want %+v", i, es[i], w)
		}
	}
	if es[1].ID() != "2518844.glxj.2" {
		t.Fatal(es[1].ID())
	}
	if len(ParseScreenLS("No Sockets found in /run/screen/S-x.\n", nil)) != 0 {
		t.Fatal("expected none")
	}
	// macOS screen 4.00: no date, spaces instead of tabs are not used, but
	// accept a trailing space.
	es = ParseScreenLS("There is a screen on:\n\t42.mac\t(Detached) \n1 Socket in /tmp/x.\n", nil)
	if len(es) != 1 || es[0].Name != "mac" || es[0].PID != 42 {
		t.Fatalf("%+v", es)
	}
}

func TestBuildScreenSessions(t *testing.T) {
	tbl := ParsePS(psLinux)
	es := []ScreenEntry{{PID: 1000, Name: "work", Attached: true}, {PID: 1100, Name: "idle"}, {PID: 9999, Name: "ghost"}}
	res := BuildScreenSessions(es, tbl, func(pid int) string { return "/cwd/" + string(rune('0'+pid%10)) }, nil)
	if len(res) != 3 {
		t.Fatal(res)
	}
	byName := map[string]int{}
	for i, s := range res {
		byName[s.Name] = i
	}
	w := res[byName["work"]]
	if w.ID != "screen:1000.work" || w.Command != "claude" || w.Agent != "claude" || w.Windows != 1 || w.Cwd != "/cwd/1" {
		t.Fatalf("work %+v", w)
	}
	i := res[byName["idle"]]
	if i.Command != "bash" || i.Agent != "" {
		t.Fatalf("idle %+v", i)
	}
	g := res[byName["ghost"]]
	if g.Command != "" || g.Windows != 0 {
		t.Fatalf("ghost %+v", g)
	}
}

func TestStripANSIAndLastLine(t *testing.T) {
	in := "\x1b[1;32mok\x1b[0m line\r\n\x1b]0;title\x07prompt \x1b[?2004h$ \n   \n\t\n"
	if got := LastLine(in); got != "prompt $" {
		t.Fatalf("LastLine = %q", got)
	}
	if got := StripANSI("a\x1b(Bb\x1b=c\x1bPq#0\x1b\\d"); got != "abcd" {
		t.Fatalf("StripANSI = %q", got)
	}
	long := strings.Repeat("中", 300)
	if got := LastLine(long); len([]rune(got)) != PreviewMax {
		t.Fatalf("len = %d", len([]rune(got)))
	}
	if LastLine("\n\n") != "" {
		t.Fatal("expected empty")
	}
	if got := LastLine("bad\xe9byte"); got != "badbyte" {
		t.Fatalf("invalid utf8: %q", got)
	}
}

func TestTailLines(t *testing.T) {
	if got := TailLines("a\nb\nc\n\n  \n", 2); got != "b\nc" {
		t.Fatalf("%q", got)
	}
	if got := TailLines("a\r\nb", 10); got != "a\nb" {
		t.Fatalf("%q", got)
	}
}

func TestParseID(t *testing.T) {
	good := map[string][2]string{
		"tmux:dev":           {"tmux", "dev"},
		"tmux:a:b":           {"tmux", "a:b"},
		"screen:123.glxj.2":  {"screen", "123.glxj.2"},
		"screen:1.ccf-test-": {"screen", "1.ccf-test-"},
	}
	for id, w := range good {
		k, r, err := ParseID(id)
		if err != nil || k != w[0] || r != w[1] {
			t.Errorf("ParseID(%q) = %q %q %v", id, k, r, err)
		}
	}
	for _, id := range []string{"", "tmux:", "screen:abc", "screen:12", "screen:x.y", "zellij:x", ":x"} {
		if _, _, err := ParseID(id); err == nil {
			t.Errorf("ParseID(%q) accepted", id)
		}
	}
}
