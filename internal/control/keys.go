package control

import (
	"fmt"
	"strings"

	"ccfleet/internal/proto"
)

// tmuxKeys maps proto.KeyNames to tmux send-keys key names.
var tmuxKeys = map[string]string{
	"Enter": "Enter", "Escape": "Escape", "Tab": "Tab", "BSpace": "BSpace",
	"Up": "Up", "Down": "Down", "Left": "Left", "Right": "Right",
	"C-c": "C-c", "C-d": "C-d", "C-z": "C-z", "C-l": "C-l", "C-r": "C-r",
	"C-a": "C-a", "C-e": "C-e", "C-u": "C-u",
	"PageUp": "PageUp", "PageDown": "PageDown", "Home": "Home", "End": "End",
	"Space": "Space",
}

// keyBytes maps proto.KeyNames to the bytes a terminal (xterm) sends. Used for
// screen, which only accepts raw input via `stuff`.
var keyBytes = map[string]string{
	"Enter":    "\r",
	"Escape":   "\x1b",
	"Tab":      "\t",
	"BSpace":   "\x7f",
	"Up":       "\x1b[A",
	"Down":     "\x1b[B",
	"Right":    "\x1b[C",
	"Left":     "\x1b[D",
	"C-c":      "\x03",
	"C-d":      "\x04",
	"C-z":      "\x1a",
	"C-l":      "\x0c",
	"C-r":      "\x12",
	"C-a":      "\x01",
	"C-e":      "\x05",
	"C-u":      "\x15",
	"PageUp":   "\x1b[5~",
	"PageDown": "\x1b[6~",
	"Home":     "\x1b[H",
	"End":      "\x1b[F",
	"Space":    " ",
}

func init() {
	for _, k := range proto.KeyNames {
		if _, ok := tmuxKeys[k]; !ok {
			panic("control: tmuxKeys missing " + k)
		}
		if _, ok := keyBytes[k]; !ok {
			panic("control: keyBytes missing " + k)
		}
	}
}

// KeyBytes returns the raw bytes for a named key.
func KeyBytes(name string) (string, error) {
	b, ok := keyBytes[name]
	if !ok {
		return "", fmt.Errorf("unknown key %q", name)
	}
	return b, nil
}

// TmuxKey returns the tmux key name for a named key.
func TmuxKey(name string) (string, error) {
	k, ok := tmuxKeys[name]
	if !ok {
		return "", fmt.Errorf("unknown key %q", name)
	}
	return k, nil
}

// ScreenStuffEscape escapes s for `screen -X stuff`, whose argument goes
// through screen's string parser: backslash, caret and dollar are special
// (`\\` -> `\`, `\101` -> octal, `^X` -> control char, `$VAR` -> environment
// expansion), so all three are backslash-escaped. Other bytes, including
// control characters and quotes, are passed through literally.
func ScreenStuffEscape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' || c == '^' || c == '$' {
			b.WriteByte('\\')
		}
		b.WriteByte(c)
	}
	return b.String()
}

// chunkString splits s into pieces of at most n bytes without splitting
// UTF-8 sequences.
func chunkString(s string, n int) []string {
	var out []string
	for len(s) > n {
		i := n
		for i > 0 && s[i]&0xC0 == 0x80 { // don't cut inside a rune
			i--
		}
		if i == 0 {
			i = n
		}
		out = append(out, s[:i])
		s = s[i:]
	}
	if s != "" {
		out = append(out, s)
	}
	return out
}
