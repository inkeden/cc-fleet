package discover

import (
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// ---- tmux ----

// TmuxSessionFormat / TmuxPaneFormat are the -F formats ParseTmuxSessions /
// ParseTmuxPanes expect (fields separated by TAB).
const (
	TmuxSessionFormat = "#{session_name}\t#{session_attached}\t#{session_created}\t#{session_windows}"
	TmuxPaneFormat    = "#{session_name}\t#{window_active}\t#{pane_active}\t#{pane_pid}\t#{pane_current_command}\t#{pane_current_path}"
)

// TmuxSession is one row of `tmux list-sessions -F TmuxSessionFormat`.
type TmuxSession struct {
	Name     string
	Attached bool
	Created  int64
	Windows  int
}

// TmuxPane is one row of `tmux list-panes -a -F TmuxPaneFormat`.
type TmuxPane struct {
	Session      string
	WindowActive bool
	PaneActive   bool
	PID          int
	Command      string
	Path         string
}

// ParseTmuxSessions parses list-sessions output.
func ParseTmuxSessions(out string) []TmuxSession {
	var res []TmuxSession
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) < 4 {
			continue
		}
		att, _ := strconv.Atoi(f[1])
		created, _ := strconv.ParseInt(f[2], 10, 64)
		win, _ := strconv.Atoi(f[3])
		res = append(res, TmuxSession{Name: f[0], Attached: att > 0, Created: created, Windows: win})
	}
	return res
}

// ParseTmuxPanes parses list-panes -a output.
func ParseTmuxPanes(out string) []TmuxPane {
	var res []TmuxPane
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		f := strings.SplitN(line, "\t", 6)
		if len(f) < 6 {
			continue
		}
		pid, _ := strconv.Atoi(f[3])
		res = append(res, TmuxPane{
			Session:      f[0],
			WindowActive: f[1] == "1",
			PaneActive:   f[2] == "1",
			PID:          pid,
			Command:      f[4],
			Path:         f[5],
		})
	}
	return res
}

// ---- screen ----

// ScreenEntry is one session line of `screen -ls`.
type ScreenEntry struct {
	PID      int
	Name     string
	Created  int64 // unix seconds, 0 if not printed
	Attached bool
}

// ID returns "<pid>.<name>", the exact screen session selector.
func (e ScreenEntry) ID() string { return strconv.Itoa(e.PID) + "." + e.Name }

var screenLineRe = regexp.MustCompile(`^(\d+)\.(\S.*?)\s*$`)

var screenDateLayouts = []string{
	"01/02/06 15:04:05",
	"01/02/2006 15:04:05",
	"01/02/06 03:04:05 PM",
	"01/02/2006 03:04:05 PM",
	"02/01/06 15:04:05",
	"2006-01-02 15:04:05",
	"Mon Jan _2 15:04:05 2006",
}

// ParseScreenLS parses `screen -ls` output (exit status is ignored by the
// caller: screen exits 1 when sessions exist on many builds). Lines look like
//
//	\t3280282.cc-tools\t(12/08/26 13:32:08)\t(Attached)
//	\t1234.foo\t(Detached)
//	\t1234.bar\t(Multi, attached)
//
// Dead sessions are skipped. loc is used to interpret the date (nil = Local).
func ParseScreenLS(out string, loc *time.Location) []ScreenEntry {
	if loc == nil {
		loc = time.Local
	}
	var res []ScreenEntry
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "\t") && !strings.HasPrefix(line, " ") {
			continue
		}
		f := strings.Split(strings.TrimSpace(line), "\t")
		m := screenLineRe.FindStringSubmatch(strings.TrimSpace(f[0]))
		if m == nil {
			continue
		}
		pid, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		e := ScreenEntry{PID: pid, Name: m[2]}
		dead := false
		for _, part := range f[1:] {
			part = strings.TrimSpace(part)
			if !strings.HasPrefix(part, "(") || !strings.HasSuffix(part, ")") {
				continue
			}
			inner := strings.TrimSpace(part[1 : len(part)-1])
			low := strings.ToLower(inner)
			switch {
			case strings.Contains(low, "dead"):
				dead = true
			case strings.Contains(low, "detached"):
				e.Attached = false
			case strings.Contains(low, "attached"):
				e.Attached = true
			default:
				if e.Created == 0 {
					for _, l := range screenDateLayouts {
						if t, err := time.ParseInLocation(l, inner, loc); err == nil {
							e.Created = t.Unix()
							break
						}
					}
				}
			}
		}
		if dead {
			continue
		}
		res = append(res, e)
	}
	return res
}

// ---- text helpers ----

var ansiRe = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[PX^_][^\x1b]*\x1b\\|\x1b[()*+][0-9A-Za-z]|\x1b[0-~]`)

// StripANSI removes terminal escape sequences, other control characters
// (except newline and tab) and invalid UTF-8 bytes.
func StripANSI(s string) string {
	s = ansiRe.ReplaceAllString(s, "")
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if r < 0x20 || r == 0x7f || r == utf8.RuneError {
			return -1 // control chars and invalid UTF-8 bytes
		}
		return r
	}, s)
}

// PreviewMax is the maximum preview length in characters.
const PreviewMax = 200

// LastLine returns the last non-empty line of text with ANSI stripped,
// whitespace trimmed and truncated to PreviewMax runes.
func LastLine(text string) string {
	lines := strings.Split(StripANSI(text), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(strings.ReplaceAll(lines[i], "\t", " "))
		if l != "" {
			return Truncate(l, PreviewMax)
		}
	}
	return ""
}

// Truncate cuts s to at most n runes (and drops invalid UTF-8).
func Truncate(s string, n int) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "")
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n])
}

// TailLines trims trailing blank lines and returns the last n lines of text.
func TailLines(text string, n int) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for len(lines) > 0 && strings.TrimSpace(StripANSI(lines[len(lines)-1])) == "" {
		lines = lines[:len(lines)-1]
	}
	if n > 0 && len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
