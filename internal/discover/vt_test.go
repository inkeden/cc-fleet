package discover

import "testing"

func TestRenderVT(t *testing.T) {
	cases := []struct {
		name       string
		in         string
		cols, rows int
		want       string
	}{
		{"plain", "hello\r\nworld", 20, 5, "hello\nworld"},
		{"wide chars keep columns", "\x1b[1;1H中文ab\x1b[1;9Hz", 20, 2, "中文ab  z"},
		{"cursor positioning", "\x1b[2;3Hx\x1b[1;1Hy", 10, 3, "y\n  x"},
		{"erase line", "abcdef\x1b[1;3H\x1b[K", 10, 2, "ab"},
		{"erase display", "abc\r\ndef\x1b[2J\x1b[1;1Hz", 10, 2, "z"},
		{"sgr ignored", "\x1b[1;31mred\x1b[0m!", 10, 1, "red!"},
		{"private modes and osc ignored", "\x1b[?25l\x1b]0;title\x07\x1b(Bok", 10, 1, "ok"},
		{"autowrap", "abcdefg", 4, 3, "abcd\nefg"},
		{"wide char wraps whole", "abc中", 4, 2, "abc\n中"},
		{"scroll at bottom", "1\r\n2\r\n3\r\n4", 5, 3, "2\n3\n4"},
		{"scroll region", "\x1b[1;1Htop\x1b[2;3r\x1b[2;1Ha\r\nb\r\nc", 5, 3, "top\nb\nc"},
		{"overwrite half of wide char", "中\x1b[1;2Hx", 5, 1, " x"},
		{"insert and delete chars", "abcd\x1b[1;2H\x1b[2@\x1b[1;1H\x1b[1P", 10, 1, "  bcd"},
		{"insert line", "a\r\nb\x1b[1;1H\x1b[L", 5, 3, "\na\nb"},
		{"backspace and tab", "ab\bc\td", 12, 1, "ac      d"},
		{"invalid utf8", "a\xffb", 5, 1, "a?b"},
		{"emoji wide", "😀x", 5, 1, "😀x"},
	}
	for _, c := range cases {
		if got := RenderVT([]byte(c.in), c.cols, c.rows); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestApplyScreenRC(t *testing.T) {
	cases := []struct {
		rc                 string
		status, noDetached bool
	}{
		{"", false, false},
		{"hardstatus off\nhardstatus string \"%h\"", false, false},
		{"caption always \"%n %t\"", true, false},
		{"  hardstatus alwayslastline", true, false},
		{"hardstatus lastline\nhardstatus ignore", false, false},
		{"# caption always\nautodetach off", false, true},
		{"autodetach off\nautodetach on", false, false},
	}
	for _, c := range cases {
		var rc screenRC
		applyScreenRC(&rc, c.rc)
		if rc.statusLine != c.status || rc.noAutodetach != c.noDetached {
			t.Errorf("%q: got status=%v noAutodetach=%v", c.rc, rc.statusLine, rc.noAutodetach)
		}
	}
}
