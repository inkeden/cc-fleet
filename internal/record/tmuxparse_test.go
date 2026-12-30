package record

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

// tmuxEscape escapes bytes the way tmux's control mode does for %output data,
// so the parser can be tested against the real convention.
func tmuxEscape(b []byte) string {
	var sb strings.Builder
	for _, c := range b {
		if c >= 0x20 && c < 0x7f && c != '\\' {
			sb.WriteByte(c)
		} else {
			fmt.Fprintf(&sb, "\\%03o", c)
		}
	}
	return sb.String()
}

func TestDecodeControlData(t *testing.T) {
	cases := [][]byte{
		[]byte("hello world"),
		[]byte("中文录制\r\n"),
		{0x1b, '[', '1', 'm', 'x', 0x1b, '[', '0', 'm'},
		[]byte("back\\slash"),
		{0x00, 0x7f, 0xff},
		[]byte("$ echo 42\r\n42\r\n"),
	}
	for _, want := range cases {
		esc := tmuxEscape(want)
		got := decodeControlData(esc)
		if !bytes.Equal(got, want) {
			t.Errorf("decodeControlData(%q) = %q, want %q", esc, got, want)
		}
	}
}

func TestParseControlLine(t *testing.T) {
	// %output with CJK, keeping the pane id.
	data := []byte("中文录制\r\n")
	line := "%output %3 " + tmuxEscape(data)
	cl := parseControlLine(line)
	if cl.kind != ctlOutput {
		t.Fatalf("kind = %v, want output", cl.kind)
	}
	if cl.pane != "%3" {
		t.Fatalf("pane = %q, want %%3", cl.pane)
	}
	if !bytes.Equal(cl.data, data) {
		t.Fatalf("data = %q, want %q", cl.data, data)
	}
	if !strings.Contains(string(cl.data), "中文录制") {
		t.Fatalf("decoded data does not contain the Chinese text: %q", cl.data)
	}

	// %output with a trailing \r (line read includes it) is trimmed.
	cl = parseControlLine("%output %0 ab\r")
	if cl.kind != ctlOutput || cl.pane != "%0" || string(cl.data) != "ab" {
		t.Fatalf("CR-trimmed output: %+v", cl)
	}

	// %exit in both forms.
	for _, s := range []string{"%exit", "%exit server exited"} {
		if parseControlLine(s).kind != ctlExit {
			t.Fatalf("%q not parsed as exit", s)
		}
	}

	// Control lines we ignore.
	for _, s := range []string{"%begin 123 0 1", "%end 123 0 1", "%window-add @2", "%sessions-changed", "%layout-change @1 bffd,80x24,0,0,1"} {
		if parseControlLine(s).kind != ctlOther {
			t.Fatalf("%q should be ignored", s)
		}
	}

	// %extended-output with the " : " separator.
	cl = parseControlLine("%extended-output %1 0 : " + tmuxEscape([]byte("hi\r\n")))
	if cl.kind != ctlOutput || cl.pane != "%1" || string(cl.data) != "hi\r\n" {
		t.Fatalf("extended-output: %+v", cl)
	}
}
