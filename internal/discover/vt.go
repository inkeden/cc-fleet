package discover

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// vtScreen is a minimal VT100/xterm screen model, just enough to turn the
// full redraw screen(1) sends to a freshly attached display into plain text.
// It tracks characters only (no attributes) and is wide-character aware.
type vtScreen struct {
	cols, rows int
	cells      [][]rune // 0 = empty cell, wideCont = right half of a wide rune
	x, y       int
	top, bot   int // scroll region, inclusive
	sx, sy     int // saved cursor
	wrapNext   bool
}

const wideCont = -1

func newVTScreen(cols, rows int) *vtScreen {
	s := &vtScreen{cols: cols, rows: rows, bot: rows - 1}
	s.cells = make([][]rune, rows)
	for i := range s.cells {
		s.cells[i] = make([]rune, cols)
	}
	return s
}

// RenderVT feeds terminal output into a cols x rows screen and returns the
// resulting text: one line per row, trailing blanks and empty bottom rows
// removed.
func RenderVT(data []byte, cols, rows int) string {
	if cols <= 0 || rows <= 0 {
		return ""
	}
	s := newVTScreen(cols, rows)
	s.feed(data)
	return s.text()
}

func (s *vtScreen) text() string {
	lines := make([]string, s.rows)
	for y, row := range s.cells {
		var b strings.Builder
		for _, r := range row {
			switch r {
			case wideCont:
			case 0:
				b.WriteByte(' ')
			default:
				b.WriteRune(r)
			}
		}
		lines[y] = strings.TrimRight(b.String(), " ")
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n")
}

func (s *vtScreen) feed(data []byte) {
	for i := 0; i < len(data); {
		c := data[i]
		switch {
		case c == 0x1b:
			i = s.escape(data, i+1)
			continue
		case c == '\r':
			s.x, s.wrapNext = 0, false
		case c == '\n' || c == '\v' || c == '\f':
			s.lineFeed()
		case c == '\b':
			if s.x > 0 {
				s.x--
			}
			s.wrapNext = false
		case c == '\t':
			s.x = min((s.x/8+1)*8, s.cols-1)
		case c < 0x20 || c == 0x7f:
			// BEL, SO/SI and other controls: ignored
		default:
			r, size := utf8.DecodeRune(data[i:])
			if r == utf8.RuneError && size <= 1 {
				r = '?'
				size = 1
			}
			s.put(r)
			i += size
			continue
		}
		i++
	}
}

func (s *vtScreen) put(r rune) {
	w := runeWidth(r)
	if w == 0 {
		return // combining marks etc.: dropped, text stays readable
	}
	if s.wrapNext || s.x+w > s.cols {
		s.x, s.wrapNext = 0, false
		s.lineFeed()
	}
	row := s.cells[s.y]
	s.clearWide(s.y, s.x)
	row[s.x] = r
	if w == 2 && s.x+1 < s.cols {
		s.clearWide(s.y, s.x+1)
		row[s.x+1] = wideCont
	}
	s.x += w
	if s.x >= s.cols {
		s.x, s.wrapNext = s.cols-1, true
	}
}

// clearWide blanks the other half of a wide character that overlaps cell x.
func (s *vtScreen) clearWide(y, x int) {
	row := s.cells[y]
	if row[x] == wideCont && x > 0 {
		row[x-1] = 0
	}
	if x+1 < s.cols && row[x+1] == wideCont {
		row[x+1] = 0
	}
}

func (s *vtScreen) lineFeed() {
	if s.y == s.bot {
		s.scrollUp(s.top, s.bot, 1)
	} else if s.y < s.rows-1 {
		s.y++
	}
}

func (s *vtScreen) scrollUp(top, bot, n int) {
	for ; n > 0; n-- {
		copy(s.cells[top:bot+1], s.cells[top+1:bot+1])
		s.cells[bot] = make([]rune, s.cols)
	}
}

func (s *vtScreen) scrollDown(top, bot, n int) {
	for ; n > 0; n-- {
		copy(s.cells[top+1:bot+1], s.cells[top:bot])
		s.cells[top] = make([]rune, s.cols)
	}
}

func (s *vtScreen) moveTo(x, y int) {
	s.x = clamp(x, 0, s.cols-1)
	s.y = clamp(y, 0, s.rows-1)
	s.wrapNext = false
}

// escape handles the sequence after an ESC at data[i-1] and returns the index
// of the first byte after it.
func (s *vtScreen) escape(data []byte, i int) int {
	if i >= len(data) {
		return i
	}
	c := data[i]
	i++
	switch c {
	case '[':
		return s.csi(data, i)
	case ']', 'P', '_', '^': // OSC / DCS / APC / PM: skip to BEL or ST
		for ; i < len(data); i++ {
			if data[i] == 0x07 {
				return i + 1
			}
			if data[i] == 0x1b && i+1 < len(data) && data[i+1] == '\\' {
				return i + 2
			}
		}
		return i
	case '(', ')', '*', '+', '#', '%': // charset designation etc.: one more byte
		return min(i+1, len(data))
	case '7':
		s.sx, s.sy = s.x, s.y
	case '8':
		s.moveTo(s.sx, s.sy)
	case 'D':
		s.lineFeed()
	case 'E':
		s.x = 0
		s.lineFeed()
	case 'M':
		if s.y == s.top {
			s.scrollDown(s.top, s.bot, 1)
		} else if s.y > 0 {
			s.y--
		}
	case 'c':
		*s = *newVTScreen(s.cols, s.rows)
	}
	return i
}

func (s *vtScreen) csi(data []byte, i int) int {
	start := i
	for i < len(data) && (data[i] < 0x40 || data[i] > 0x7e) {
		i++
	}
	if i >= len(data) {
		return i
	}
	final := data[i]
	raw := string(data[start:i])
	i++
	if raw != "" && (raw[0] == '?' || raw[0] == '>' || raw[0] == '=') {
		return i // private modes (cursor visibility, mouse, ...): ignored
	}
	var p []int
	for _, f := range strings.Split(raw, ";") {
		f = strings.TrimRight(f, " !\"#$%&'()*+,-./")
		n, _ := strconv.Atoi(f)
		p = append(p, n)
	}
	arg := func(k, def int) int {
		if k < len(p) && p[k] > 0 {
			return p[k]
		}
		return def
	}
	switch final {
	case 'A':
		s.moveTo(s.x, s.y-arg(0, 1))
	case 'B', 'e':
		s.moveTo(s.x, s.y+arg(0, 1))
	case 'C', 'a':
		s.moveTo(s.x+arg(0, 1), s.y)
	case 'D':
		s.moveTo(s.x-arg(0, 1), s.y)
	case 'E':
		s.moveTo(0, s.y+arg(0, 1))
	case 'F':
		s.moveTo(0, s.y-arg(0, 1))
	case 'G', '`':
		s.moveTo(arg(0, 1)-1, s.y)
	case 'd':
		s.moveTo(s.x, arg(0, 1)-1)
	case 'H', 'f':
		s.moveTo(arg(1, 1)-1, arg(0, 1)-1)
	case 'J':
		switch arg(0, 0) {
		case 0:
			s.eraseLine(s.y, s.x, s.cols)
			for y := s.y + 1; y < s.rows; y++ {
				s.eraseLine(y, 0, s.cols)
			}
		case 1:
			for y := 0; y < s.y; y++ {
				s.eraseLine(y, 0, s.cols)
			}
			s.eraseLine(s.y, 0, s.x+1)
		default:
			for y := 0; y < s.rows; y++ {
				s.eraseLine(y, 0, s.cols)
			}
		}
	case 'K':
		switch arg(0, 0) {
		case 0:
			s.eraseLine(s.y, s.x, s.cols)
		case 1:
			s.eraseLine(s.y, 0, s.x+1)
		default:
			s.eraseLine(s.y, 0, s.cols)
		}
	case 'X':
		s.eraseLine(s.y, s.x, s.x+arg(0, 1))
	case 'P':
		n := min(arg(0, 1), s.cols-s.x)
		row := s.cells[s.y]
		copy(row[s.x:], row[s.x+n:])
		for k := s.cols - n; k < s.cols; k++ {
			row[k] = 0
		}
	case '@':
		n := min(arg(0, 1), s.cols-s.x)
		row := s.cells[s.y]
		copy(row[s.x+n:], row[s.x:s.cols-n])
		for k := s.x; k < s.x+n; k++ {
			row[k] = 0
		}
	case 'L':
		if s.y >= s.top && s.y <= s.bot {
			s.scrollDown(s.y, s.bot, min(arg(0, 1), s.bot-s.y+1))
		}
	case 'M':
		if s.y >= s.top && s.y <= s.bot {
			s.scrollUp(s.y, s.bot, min(arg(0, 1), s.bot-s.y+1))
		}
	case 'S':
		s.scrollUp(s.top, s.bot, min(arg(0, 1), s.bot-s.top+1))
	case 'T':
		s.scrollDown(s.top, s.bot, min(arg(0, 1), s.bot-s.top+1))
	case 'r':
		top, bot := arg(0, 1)-1, arg(1, s.rows)-1
		if top < bot && bot < s.rows {
			s.top, s.bot = top, bot
		} else {
			s.top, s.bot = 0, s.rows-1
		}
		s.moveTo(0, 0)
	case 's':
		s.sx, s.sy = s.x, s.y
	case 'u':
		s.moveTo(s.sx, s.sy)
	}
	return i
}

func (s *vtScreen) eraseLine(y, from, to int) {
	from, to = clamp(from, 0, s.cols), clamp(to, 0, s.cols)
	row := s.cells[y]
	if from < to {
		if row[from] == wideCont && from > 0 {
			row[from-1] = 0
		}
		if to < s.cols && row[to] == wideCont {
			row[to] = 0
		}
	}
	for x := from; x < to; x++ {
		row[x] = 0
	}
	s.wrapNext = false
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// runeWidth returns the number of terminal cells r occupies (0, 1 or 2).
func runeWidth(r rune) int {
	if r == 0x200b || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
		return 0
	}
	for _, w := range wideRanges {
		if r < w[0] {
			break
		}
		if r <= w[1] {
			return 2
		}
	}
	return 1
}

// wideRanges are the East Asian Wide/Fullwidth blocks plus emoji, sorted.
var wideRanges = [][2]rune{
	{0x1100, 0x115f}, {0x231a, 0x231b}, {0x2329, 0x232a}, {0x23e9, 0x23ec},
	{0x23f0, 0x23f0}, {0x23f3, 0x23f3}, {0x25fd, 0x25fe}, {0x2614, 0x2615},
	{0x2648, 0x2653}, {0x267f, 0x267f}, {0x2693, 0x2693}, {0x26a1, 0x26a1},
	{0x26aa, 0x26ab}, {0x26bd, 0x26be}, {0x26c4, 0x26c5}, {0x26ce, 0x26ce},
	{0x26d4, 0x26d4}, {0x26ea, 0x26ea}, {0x26f2, 0x26f3}, {0x26f5, 0x26f5},
	{0x26fa, 0x26fa}, {0x26fd, 0x26fd}, {0x2705, 0x2705}, {0x270a, 0x270b},
	{0x2728, 0x2728}, {0x274c, 0x274c}, {0x274e, 0x274e}, {0x2753, 0x2755},
	{0x2757, 0x2757}, {0x2795, 0x2797}, {0x27b0, 0x27b0}, {0x27bf, 0x27bf},
	{0x2b1b, 0x2b1c}, {0x2b50, 0x2b50}, {0x2b55, 0x2b55}, {0x2e80, 0x303e},
	{0x3041, 0x33ff}, {0x3400, 0x4dbf}, {0x4e00, 0x9fff}, {0xa000, 0xa4cf},
	{0xa960, 0xa97f}, {0xac00, 0xd7a3}, {0xf900, 0xfaff}, {0xfe10, 0xfe19},
	{0xfe30, 0xfe6f}, {0xff00, 0xff60}, {0xffe0, 0xffe6}, {0x16fe0, 0x18aff},
	{0x1b000, 0x1b2ff}, {0x1f004, 0x1f004}, {0x1f0cf, 0x1f0cf}, {0x1f18e, 0x1f18e},
	{0x1f191, 0x1f19a}, {0x1f200, 0x1f2ff}, {0x1f300, 0x1f64f}, {0x1f680, 0x1f6ff},
	{0x1f7e0, 0x1f7eb}, {0x1f90c, 0x1f9ff}, {0x1fa70, 0x1faff}, {0x20000, 0x3fffd},
}
