package hub

import "testing"

func TestParseVncPort(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"", 5900},
		{"5900", 5900},
		{"5901", 5901},
		{"0", 5900},
		{"-1", 5900},
		{"70000", 5900},
		{"abc", 5900},
		{"1", 1},
		{"65535", 65535},
	}
	for _, c := range cases {
		if got := parseVncPort(c.in); got != c.want {
			t.Errorf("parseVncPort(%q)=%d want %d", c.in, got, c.want)
		}
	}
}
