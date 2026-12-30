package record

import (
	"strings"
	"testing"
)

// collect runs feeds against a fresh scanner and returns the approval details
// it reported, in order.
func collect(feeds ...[]byte) []string {
	var got []string
	sc := newOSC9Scanner("tmux:s", func(session, detail string) {
		got = append(got, detail)
	})
	for _, f := range feeds {
		sc.feed(f)
	}
	return got
}

// osc9BEL builds a bare BEL-terminated OSC 9 sequence.
func osc9BEL(body string) []byte { return append(append([]byte{0x1b, ']', '9', ';'}, body...), 0x07) }

// osc9ST builds a bare ST-terminated OSC 9 sequence.
func osc9ST(body string) []byte {
	return append(append([]byte{0x1b, ']', '9', ';'}, body...), 0x1b, 0x5c)
}

// osc9TmuxDCS builds the sequence exactly as Codex emits it inside tmux: the
// BEL-terminated OSC 9 wrapped in a tmux DCS passthrough with every inner ESC
// doubled (codex-rs terminal_capabilities::escaped_dcs). This is what tmux
// control-mode %output carries verbatim (verified on tmux 3.x), so the scanner
// must handle it.
func osc9TmuxDCS(body string) []byte {
	inner := append(append([]byte{0x1b, ']', '9', ';'}, body...), 0x07) // ESC]9;body BEL
	inner = []byte(strings.ReplaceAll(string(inner), "\x1b", "\x1b\x1b")) // double ESC
	out := append([]byte("\x1bPtmux;"), inner...)
	return append(out, 0x1b, 0x5c) // ESC \
}

func TestOSC9Approval(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want []string
	}{
		// Real Codex approval bodies (chatwidget/notifications.rs).
		{"exec approval", osc9BEL("Approval requested: run rm -rf /tmp/x"), []string{"Approval requested: run rm -rf /tmp/x"}},
		{"mcp approval", osc9BEL("Approval requested by filesystem"), []string{"Approval requested by filesystem"}},
		{"edit approval", osc9ST("Codex wants to edit main.go"), []string{"Codex wants to edit main.go"}},
		{"tmux DCS wrapped exec approval", osc9TmuxDCS("Approval requested: run npm test"), []string{"Approval requested: run npm test"}},
		// Non-approval attention events and plain output must not fire.
		{"turn complete ignored", osc9BEL("Fixed the bug and ran the tests"), nil},
		{"mentions approved but not a request", osc9BEL("Done: the change was approved; permissions fixed"), nil},
		{"plan mode excluded", osc9BEL("Plan mode prompt: refactor the parser"), nil},
		{"question excluded", osc9BEL("Question: continue with the migration?"), nil},
		{"plain output ignored", []byte("just some normal terminal output\r\n"), nil},
		{"other osc ignored", append([]byte{0x1b, ']', '0', ';'}, append([]byte("Approval requested: title"), 0x07)...), nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := collect(c.in)
			if len(got) != len(c.want) {
				t.Fatalf("got %v, want %v", got, c.want)
			}
			for i := range got {
				if got[i] != c.want[i] {
					t.Fatalf("got[%d]=%q, want %q", i, got[i], c.want[i])
				}
			}
		})
	}
}

func TestOSC9SplitAcrossChunks(t *testing.T) {
	for _, full := range [][]byte{
		osc9BEL("Approval requested: run the deploy"),
		osc9TmuxDCS("Approval requested: run the deploy"),
	} {
		for cut := 1; cut < len(full); cut++ {
			got := collect(full[:cut], full[cut:])
			if len(got) != 1 || !strings.Contains(got[0], "Approval requested") {
				t.Fatalf("cut=%d: got %v", cut, got)
			}
		}
	}
}

func TestOSC9MultipleInOneFeed(t *testing.T) {
	buf := append(osc9BEL("Approval requested: step one"), []byte("noise")...)
	buf = append(buf, osc9ST("Approval requested: step two")...)
	got := collect(buf)
	if len(got) != 2 || got[0] != "Approval requested: step one" || got[1] != "Approval requested: step two" {
		t.Fatalf("got %v", got)
	}
}

func TestOSC9Trailing(t *testing.T) {
	got := collect(
		append(osc9BEL("Approval requested: A"), []byte("more output")...),
		osc9BEL("Approval requested: B"),
	)
	if len(got) != 2 || got[0] != "Approval requested: A" || got[1] != "Approval requested: B" {
		t.Fatalf("got %v", got)
	}
}

func TestOSC9OverlongBounded(t *testing.T) {
	sc := newOSC9Scanner("tmux:s", func(string, string) { t.Fatal("unexpected fire") })
	big := append([]byte{0x1b, ']', '9', ';'}, make([]byte, osc9Max*3)...)
	sc.feed(big)
	if len(sc.buf) > osc9Max+8 {
		t.Fatalf("buffer not bounded: %d", len(sc.buf))
	}
	got := []string{}
	sc.on = func(_, d string) { got = append(got, d) }
	sc.feed(osc9BEL("Approval requested: after garbage"))
	if len(got) != 1 {
		t.Fatalf("got %v", got)
	}
}

func TestOSC9Truncation(t *testing.T) {
	long := "Approval requested: " + strings.Repeat("a", osc9DetailLn+100)
	got := collect(osc9BEL(long))
	if len(got) != 1 {
		t.Fatalf("expected one fire, got %v", got)
	}
	if len(got[0]) > osc9DetailLn+4 { // Truncate may add an ellipsis
		t.Fatalf("detail not truncated: len=%d", len(got[0]))
	}
}
