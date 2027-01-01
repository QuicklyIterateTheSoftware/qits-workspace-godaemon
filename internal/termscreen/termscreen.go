// Package termscreen draws what a program writes to its terminal, so that a rule can look at the screen
// and not at the bytes (qits-5269). It knows the controls that programs commonly draw with. After one
// that it does not know, or a resize that a real terminal answers by moving text, the screen is not Sure
// until the program has drawn it anew.
package termscreen

import (
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Cell is one place of the screen. Text is "" for an empty one, and for the right half of a wide
// character.
type Cell struct {
	Text    string
	Reverse bool
}

func (c Cell) shows() bool { return c.Text != "" && c.Text != " " }

// maxSide bounds a screen that a viewer asks for.
const maxSide = 1000

// Screen is a terminal's screen. It is not safe for concurrent use.
type Screen struct {
	cols, rows int
	page
	main *page // while the alternate screen is shown

	reverse, hidden, noWrap, graphics bool
	last                              string // for a control that repeats it
	broken                            bool   // a mode is set that is not drawn here

	state  func(*Screen, rune)
	seq    []rune
	partly []byte // of a character
}

type page struct {
	cells       [][]Cell
	wrapped     []bool // cells[y] auto-wrapped into cells[y+1]
	x, y        int
	wraps       bool // the next character goes to the next line
	top, bottom int
	saved       struct {
		x, y              int
		reverse, graphics bool
	}
	scrolled                  bool
	unsureText, unsureX, unsureY bool
}

// New is an empty screen.
func New(cols, rows int) *Screen {
	s := &Screen{cols: min(max(cols, 1), maxSide), rows: min(max(rows, 1), maxSide)}
	s.reset()
	return s
}

func (s *Screen) reset() {
	*s = Screen{cols: s.cols, rows: s.rows, page: newPage(s.cols, s.rows), state: (*Screen).ground}
}

func newPage(cols, rows int) page {
	p := page{bottom: rows - 1, cells: make([][]Cell, rows), wrapped: make([]bool, rows)}
	for y := range rows {
		p.cells[y] = make([]Cell, cols)
	}
	return p
}

// Doubt says that the screen is not known, such as when its first output was missed.
func (s *Screen) Doubt() { s.unsureText, s.unsureX, s.unsureY = true, true, true }

// Sure reports whether the screen is what a real terminal shows.
func (s *Screen) Sure() bool {
	return !s.broken && !s.unsureText && !s.unsureX && !s.unsureY
}

// Scrolled reports whether any row has scrolled off the top of the current screen.
func (s *Screen) Scrolled() bool { return s.scrolled }

// Cursor is the cursor's place, and whether it is shown.
func (s *Screen) Cursor() (col, row int, shown bool) { return s.x, s.y, !s.hidden }

// Row is a copy of a row's cells.
func (s *Screen) Row(row int) []Cell { return slices.Clone(s.cells[row]) }

// Rows is the text of all rows, without the spaces at their ends.
func (s *Screen) Rows() []string {
	rows := make([]string, len(s.cells))
	for i, cells := range s.cells {
		var b strings.Builder
		for x, c := range cells {
			switch {
			case c.Text != "":
				b.WriteString(c.Text)
			case x == 0 || !wide(cells[x-1].Text):
				b.WriteByte(' ')
			}
		}
		rows[i] = strings.TrimRight(b.String(), " ")
	}
	return rows
}

// Resize gives the screen another size. Terminals differ in what they do with text that no longer fits,
// and bring back text that has scrolled away.
func (s *Screen) Resize(cols, rows int) {
	if cols <= 0 || rows <= 0 {
		return
	}
	cols, rows = min(cols, maxSide), min(rows, maxSide)
	if cols == s.cols && rows == s.rows {
		return
	}
	s.page.resize(cols, rows, s.main != nil)
	if s.main != nil {
		s.main.resize(cols, rows, false)
	}
	s.cols, s.rows = cols, rows
}

func (p *page) resize(cols, rows int, alt bool) {
	for y, line := range p.cells {
		if len(line) < cols {
			if p.wrapped[y] || (y == p.y && p.wraps) { // it may go on in the next row
				p.unsureText, p.unsureX, p.unsureY = true, true, true
			}
			p.cells[y] = append(line, make([]Cell, cols-len(line))...)
			continue
		}
		if slices.ContainsFunc(line[cols:], Cell.shows) {
			p.unsureText, p.unsureX, p.unsureY = true, true, true
		}
		p.cells[y] = line[:cols:cols]
	}
	if !alt && rows > len(p.cells) && p.scrolled {
		p.unsureText, p.unsureX, p.unsureY = true, true, true
	}
	for len(p.cells) < rows {
		p.cells = append(p.cells, make([]Cell, cols))
		p.wrapped = append(p.wrapped, false)
	}
	for len(p.cells) > rows { // empty rows below the cursor go first
		if last := len(p.cells) - 1; p.y < last && !slices.ContainsFunc(p.cells[last], Cell.shows) {
			p.cells = p.cells[:last]
			p.wrapped = p.wrapped[:last]
			continue
		}
		p.cells, p.wrapped, p.scrolled = p.cells[1:], p.wrapped[1:], true
		p.y = max(0, p.y-1)
	}
	p.x, p.wraps = min(p.x, cols-1), false
	p.top, p.bottom = 0, rows-1
}

// Write takes the program's output, in pieces of any size.
func (s *Screen) Write(data []byte) {
	if len(s.partly) > 0 {
		data = append(s.partly, data...)
		s.partly = nil
	}
	for len(data) > 0 {
		if !utf8.FullRune(data) {
			s.partly = slices.Clone(data)
			return
		}
		r, size := utf8.DecodeRune(data)
		data = data[size:]
		s.state(s, r)
	}
}

func (s *Screen) ground(r rune) {
	switch {
	case s.control(r):
	case r >= 0x80 && r < 0xa0:
		s.Doubt()
	default:
		s.print(r)
	}
}

// control handles what also counts in the middle of a sequence.
func (s *Screen) control(r rune) bool {
	if r >= 0x20 && r != 0x7f {
		return false
	}
	switch r {
	case 0x1b:
		s.state, s.seq = (*Screen).escape, nil
	case 0x18, 0x1a:
		s.state = (*Screen).ground
	case '\r':
		s.x, s.wraps, s.unsureX = 0, false, false
	case '\n', 0x0b, 0x0c:
		s.lineFeed()
	case '\b':
		s.x, s.wraps = max(0, s.x-1), false
	case '\t':
		s.tab(1)
	case 0x0e, 0x0f: // another character set
		s.broken = s.broken || r == 0x0e
	}
	return true
}

const lineDrawing = "jklmnqtuvwx"

var lines = []rune("┘┐┌└┼─├┤┴┬│")

func (s *Screen) print(r rune) {
	if unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf) {
		return // it belongs to the character before it
	}
	if s.graphics && r >= 0x60 {
		i := strings.IndexRune(lineDrawing, r)
		if i < 0 {
			i = strings.IndexRune(lineDrawing, 'q')
		}
		r = lines[i]
	}
	s.put(string(r))
}

func (s *Screen) put(text string) {
	width := 1
	if wide(text) {
		width = 2
	}
	if s.wraps || s.x+width > s.cols {
		if s.noWrap {
			s.x = max(0, s.cols-width)
		} else {
			s.wrapped[s.y] = true
			s.x = 0
			s.lineFeed()
		}
	}
	s.wraps = false
	line := s.cells[s.y]
	if s.x > 0 && wide(line[s.x-1].Text) {
		line[s.x-1].Text = " "
	}
	for i := range min(width, s.cols) {
		line[s.x+i] = Cell{Reverse: s.reverse}
	}
	line[s.x].Text, s.last = text, text
	if s.x += width; s.x >= s.cols {
		s.x, s.wraps = s.cols-1, true
	}
}

// wide reports whether a character takes two places.
func wide(text string) bool {
	r, _ := utf8.DecodeRuneInString(text)
	return r >= 0x1100 && (r <= 0x115f || r >= 0x2e80 && r <= 0xa4cf || r >= 0xac00 && r <= 0xd7a3 ||
		r >= 0xf900 && r <= 0xfaff || r >= 0xfe30 && r <= 0xfe6f || r >= 0xff00 && r <= 0xff60 ||
		r >= 0xffe0 && r <= 0xffe6 || r >= 0x1f300 && r <= 0x1faff || r >= 0x20000 && r <= 0x3fffd)
}

func (s *Screen) lineFeed() {
	s.wraps = false
	switch {
	case s.y == s.bottom:
		s.scroll(s.top, 1)
	case s.y < s.rows-1:
		s.y++
	}
}

// scroll moves the rows from top to the region's end up by n, or down.
func (s *Screen) scroll(top, n int) {
	region := s.cells[top : s.bottom+1]
	wrapped := s.wrapped[top : s.bottom+1]
	s.scrolled = s.scrolled || n > 0 && top == 0
	for range min(max(n, -n), len(region)) {
		empty := make([]Cell, s.cols)
		if n > 0 {
			copy(region, region[1:])
			region[len(region)-1] = empty
			copy(wrapped, wrapped[1:])
			wrapped[len(wrapped)-1] = false
		} else {
			copy(region[1:], region)
			region[0] = empty
			copy(wrapped[1:], wrapped)
			wrapped[0] = false
		}
	}
}

func (s *Screen) tab(n int) {
	s.wraps = false
	for ; n > 0; n-- {
		s.x = min(s.cols-1, (s.x/8+1)*8)
	}
	for ; n < 0; n++ {
		s.x = max(0, (s.x-1)/8*8)
	}
}

func (s *Screen) escape(r rune) {
	if s.control(r) {
		return
	}
	if len(s.seq) > 0 { // the end of ESC and an intermediate
		s.state = (*Screen).ground
		switch string(s.seq) + string(r) {
		case "(B", ")B", "*B", "+B", ")0", "*0", "+0", "%G": // only the first set is in use
			if s.seq[0] == '(' {
				s.graphics = false
			}
		case "(0":
			s.graphics = true
		default:
			s.broken = true
		}
		return
	}
	s.state = (*Screen).ground
	switch r {
	case '[':
		s.state = (*Screen).csi
	case ']', 'P', 'X', '^', '_':
		s.state, s.seq = (*Screen).text, []rune{r}
	case '(', ')', '*', '+', '%', '#', ' ', '-', '.', '/':
		s.state, s.seq = (*Screen).escape, []rune{r}
	case '7':
		s.save()
	case '8':
		s.restore()
	case 'D':
		s.lineFeed()
	case 'E':
		s.x = 0
		s.lineFeed()
	case 'M':
		if s.y == s.top {
			s.scroll(s.top, -1)
		} else {
			s.y = max(0, s.y-1)
		}
		s.wraps = false
	case 'c':
		s.reset()
	case '=', '>', '\\':
	default:
		s.broken = true
	}
}

// text skips a title, a link or another text that is not shown.
func (s *Screen) text(r rune) {
	switch {
	case r == 0x1b:
		s.state, s.seq = (*Screen).escape, nil // a backslash follows
	case r == 0x18, r == 0x1a, r == 0x07 && s.seq[0] == ']':
		s.state = (*Screen).ground
	}
}

func (s *Screen) save() {
	s.saved.x, s.saved.y, s.saved.reverse, s.saved.graphics = s.x, s.y, s.reverse, s.graphics
}

func (s *Screen) restore() {
	s.moveTo(s.saved.x, s.saved.y)
	s.reverse, s.graphics = s.saved.reverse, s.saved.graphics
}

func (s *Screen) moveTo(x, y int) {
	s.x, s.y, s.wraps = min(max(x, 0), s.cols-1), min(max(y, 0), s.rows-1), false
}

func (s *Screen) csi(r rune) {
	if s.control(r) {
		return
	}
	if r < 0x40 {
		if s.seq = append(s.seq, r); len(s.seq) > 256 {
			s.state = (*Screen).ground
			s.Doubt()
		}
		return
	}
	s.state = (*Screen).ground
	seq := string(s.seq)
	private := ""
	if seq != "" && strings.ContainsRune("?<=>", s.seq[0]) {
		private, seq = seq[:1], seq[1:]
	}
	end := strings.IndexFunc(seq, func(r rune) bool { return r < '0' })
	between := ""
	if end >= 0 {
		seq, between = seq[:end], seq[end:]
	}
	args := numbers(seq)
	switch {
	case between != "":
		// The cursor's form, a question for a mode, and a soft reset are known.
		switch between + string(r) {
		case " q", "$p":
		case "!p":
			s.top, s.bottom, s.hidden, s.reverse, s.graphics, s.noWrap = 0, s.rows-1, false, false, false, false
		default:
			s.broken = true
		}
	case private == "?":
		s.privately(r, args)
	case private != "": // the keyboard, and questions for the terminal's version
	default:
		s.draw(r, args, seq)
	}
}

// numbers are a sequence's parameters. A colon joins parts of one, of which the first counts.
func numbers(seq string) []int {
	var args []int
	for part := range strings.SplitSeq(seq, ";") {
		part, _, _ = strings.Cut(part, ":")
		n, _ := strconv.Atoi(part)
		args = append(args, min(max(n, 0), 1<<16))
	}
	return args
}

func (s *Screen) privately(r rune, args []int) {
	switch r {
	case 'h', 'l':
		for _, mode := range args {
			s.mode(mode, r == 'h')
		}
	case 'J':
		s.eraseRows(args[0])
	case 'K':
		s.eraseLine(args[0])
	case 'n', 'u', 'c': // questions
	case 'W':
		if len(args) == 1 && args[0] == 5 {
			return // DECST8C: tab stops at every 8 columns, which tab() already uses
		}
		s.broken = true
	default:
		s.broken = true
	}
}

func (s *Screen) mode(mode int, on bool) {
	switch mode {
	case 7:
		s.noWrap = !on
	case 25:
		s.hidden = !on
	case 47, 1047, 1049:
		switch {
		case on && s.main == nil:
			if mode == 1049 {
				s.save()
			}
			main := s.page
			s.main, s.page = &main, newPage(s.cols, s.rows)
			s.x, s.y, s.unsureX, s.unsureY = main.x, main.y, main.unsureX, main.unsureY
		case !on && s.main != nil:
			x, y := s.x, s.y
			s.page, s.main = *s.main, nil
			if mode == 1049 {
				s.restore()
			} else {
				s.moveTo(x, y)
			}
		}
	case 1, 5, 9, 12, 66, 1000, 1001, 1002, 1003, 1004, 1005, 1006, 1007, 1015, 1016, 1034, 1035, 1036, 1039,
		2004, 2026, 2027, 2031, 2048:
		// They change keys, the mouse, colours or when the terminal draws.
	default:
		s.broken = s.broken || on
	}
}

func (s *Screen) draw(r rune, args []int, seq string) {
	n := max(1, args[0])
	second := 1
	if len(args) > 1 {
		second = max(1, args[1])
	}
	switch r {
	case 'A', 'F':
		limit := 0
		if s.y >= s.top {
			limit = s.top
		}
		s.moveTo(s.x, max(limit, s.y-n))
	case 'B', 'E', 'e':
		limit := s.rows - 1
		if s.y <= s.bottom {
			limit = s.bottom
		}
		s.moveTo(s.x, min(limit, s.y+n))
	case 'C', 'a':
		s.moveTo(s.x+n, s.y)
	case 'D':
		s.moveTo(s.x-n, s.y)
	case 'G', '`':
		s.moveTo(n-1, s.y)
		s.unsureX = false
	case 'd':
		s.moveTo(s.x, n-1)
		s.unsureY = false
	case 'H', 'f':
		s.moveTo(second-1, n-1)
		s.unsureX, s.unsureY = false, false
	case 'I':
		s.tab(n)
	case 'Z':
		s.tab(-n)
	case 'J':
		s.eraseRows(args[0])
	case 'K':
		s.eraseLine(args[0])
	case 'L', 'M':
		if s.y >= s.top && s.y <= s.bottom {
			if r == 'L' {
				n = -n
			}
			scrolled := s.scrolled
			s.scroll(s.y, n)
			s.scrolled, s.x, s.wraps = scrolled, 0, false
		}
	case 'S':
		s.scroll(s.top, n)
	case 'T':
		if len(args) > 1 {
			s.broken = true // the mouse's highlight
			return
		}
		s.scroll(s.top, -n)
	case '@', 'P', 'X':
		line := s.cells[s.y]
		n = min(n, s.cols-s.x)
		switch r {
		case '@':
			copy(line[s.x+n:], line[s.x:])
		case 'P':
			copy(line[s.x:], line[s.x+n:])
			clear(line[s.cols-n:])
		}
		if r != 'P' {
			clear(line[s.x : s.x+n])
		}
		s.wraps = false
	case 'b':
		for range min(n, s.cols*s.rows) {
			if s.last != "" {
				s.put(s.last)
			}
		}
	case 'm':
		s.colour(seq)
	case 'r':
		top, bottom := n-1, s.rows-1
		if len(args) > 1 && args[1] > 0 {
			bottom = min(bottom, args[1]-1)
		}
		if top < bottom {
			s.top, s.bottom = top, bottom
			s.moveTo(0, 0)
		}
	case 's':
		s.save()
	case 'u':
		s.restore()
	case 'n', 'c', 't', 'q': // questions, the window and the keyboard's lights
	default:
		s.broken = true
	}
	if r == 'E' || r == 'F' {
		s.x = 0
	}
}

func (s *Screen) colour(seq string) {
	parts := strings.Split(seq, ";")
	for i := 0; i < len(parts); i++ {
		switch parts[i] {
		case "", "0", "00":
			s.reverse = false
		case "7", "07":
			s.reverse = true
		case "27":
			s.reverse = false
		case "38", "48", "58": // a colour's own numbers follow
			if i+1 < len(parts) && parts[i+1] == "5" {
				i += 2
			} else if i+1 < len(parts) && parts[i+1] == "2" {
				i += 4
			}
		}
	}
}

func (s *Screen) eraseLine(how int) {
	line := s.cells[s.y]
	switch how {
	case 0:
		clear(line[s.x:])
		s.wrapped[s.y] = false
	case 1:
		clear(line[:s.x+1])
	case 2:
		clear(line)
		s.wrapped[s.y] = false
	}
	s.wraps = false
}

func (s *Screen) eraseRows(how int) {
	switch how {
	case 0:
		if s.x == 0 && s.y == 0 && !s.unsureX && !s.unsureY {
			s.unsureText = false
		}
		s.eraseLine(0)
		s.empty(s.y+1, s.rows)
	case 1:
		s.eraseLine(1)
		s.empty(0, s.y)
	case 2:
		s.empty(0, s.rows)
		s.unsureText = false
	case 3:
		s.scrolled = false
	}
}

func (s *Screen) empty(from, to int) {
	for y := from; y < to; y++ {
		clear(s.cells[y])
		s.wrapped[y] = false
	}
}
