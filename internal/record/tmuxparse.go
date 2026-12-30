package record

import "strings"

// tmux control mode (`tmux -C`) emits one notification per line on stdout.
// We care about pane output and session/server exit; everything else
// (%begin/%end command blocks, %window-add, %layout-change, ...) is ignored.
//
// In a %output line the data is escaped by tmux: every byte that is not
// printable ASCII is written as a backslash followed by exactly three octal
// digits (e.g. CR -> \015, LF -> \012, and each byte of a UTF-8 rune such as
// 中 -> \344\270\255). Printable ASCII passes through literally.

type ctlKind int

const (
	ctlOther  ctlKind = iota
	ctlOutput         // pane output: Pane + Data set
	ctlExit           // %exit: the session/server is going away
)

type ctlLine struct {
	kind ctlKind
	pane string // e.g. "%0"
	data []byte
}

// parseControlLine classifies one control-mode line (without its trailing
// newline) and decodes %output / %extended-output data.
func parseControlLine(line string) ctlLine {
	line = strings.TrimRight(line, "\r")
	switch {
	case line == "%exit" || strings.HasPrefix(line, "%exit "):
		return ctlLine{kind: ctlExit}
	case strings.HasPrefix(line, "%output "):
		rest := line[len("%output "):]
		pane, data, ok := cut(rest, ' ')
		if !ok {
			return ctlLine{kind: ctlOther}
		}
		return ctlLine{kind: ctlOutput, pane: pane, data: decodeControlData(data)}
	case strings.HasPrefix(line, "%extended-output "):
		// %extended-output %<pane> <age> [: ]<data>
		rest := line[len("%extended-output "):]
		pane, after, ok := cut(rest, ' ')
		if !ok {
			return ctlLine{kind: ctlOther}
		}
		// Data follows the first " : " separator (newer tmux) or the next
		// space after the age field.
		if i := strings.Index(after, " : "); i >= 0 {
			return ctlLine{kind: ctlOutput, pane: pane, data: decodeControlData(after[i+3:])}
		}
		if _, data, ok := cut(after, ' '); ok {
			return ctlLine{kind: ctlOutput, pane: pane, data: decodeControlData(data)}
		}
		return ctlLine{kind: ctlOther}
	default:
		return ctlLine{kind: ctlOther}
	}
}

func cut(s string, sep byte) (before, after string, found bool) {
	if i := strings.IndexByte(s, sep); i >= 0 {
		return s[:i], s[i+1:], true
	}
	return s, "", false
}

// decodeControlData reverses tmux's control-mode escaping of %output data.
func decodeControlData(s string) []byte {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if c == '\\' && isOctal3(s, i+1) {
			out = append(out, octal3(s, i+1))
			i += 4
			continue
		}
		out = append(out, c)
		i++
	}
	return out
}

func isOctal3(s string, i int) bool {
	if i+3 > len(s) {
		return false
	}
	for k := i; k < i+3; k++ {
		if s[k] < '0' || s[k] > '7' {
			return false
		}
	}
	return true
}

func octal3(s string, i int) byte {
	return byte((s[i]-'0')<<6 | (s[i+1]-'0')<<3 | (s[i+2] - '0'))
}
