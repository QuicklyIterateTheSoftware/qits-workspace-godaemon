package termscreen

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

func shown(s *Screen) string { return strings.TrimRight(strings.Join(s.Rows(), "\n"), "\n") }

func TestWhatControlsDraw(t *testing.T) {
	for name, tc := range map[string]struct{ out, want string }{
		"lines":              {"a\r\nb", "a\nb"},
		"colours":            {"\x1b[1;38;5;7ma\x1b[38;2;7;7;7mb\x1b[0m", "ab"},
		"a title":            {"\x1b]0;title\x07a\x1b]8;;http://x\x1b\\b\x1b]8;;\x1b\\", "ab"},
		"absolute":           {"\x1b[2;3Hx\x1b[Hy", "y\n  x"},
		"relative":           {"abc\x1b[2D\x1b[Bx\x1b[Ay\x1b[Gz", "zby\n x"},
		"column and row":     {"\x1b[3dx\x1b[5Gy\r\x1b[2`z", "\n\nxz  y"},
		"a line drawn anew":  {"old text\r\x1b[Knew", "new"},
		"the way back":       {"old text\x1b[1K\x1b[2J.", "        ."},
		"erased below":       {"a\r\nb\r\nc\x1b[2;1H\x1b[J", "a"},
		"erased above":       {"a\r\nb\r\nc\x1b[2;1H\x1b[1J", "\n\nc"},
		"rewritten in place": {"a\r\nb\x1b[1A\r\x1b[2Kx\r\n\x1b[2Ky", "x\ny"},
		"wrapped":            {"0123456789ab", "0123456789\nab"},
		"wrapped late":       {"0123456789\r\nab", "0123456789\nab"},
		"not wrapped":        {"\x1b[?7l0123456789ab", "012345678b"},
		"scrolled":           {"1\r\n2\r\n3\r\n4\r\n5", "2\n3\n4\n5"},
		"a region":           {"1\r\n2\r\n3\r\n4\x1b[2;3r\x1b[3;1H\nx", "1\n3\nx\n4"},
		"scrolled back":      {"1\r\n2\x1b[H\x1bMx", "x\n1\n2"},
		"lines moved":        {"1\r\n2\r\n3\x1b[2;1H\x1b[Lx\x1b[1;1H\x1b[M", "x\n2\n3"},
		"characters moved":   {"abcd\r\x1b[2P\x1b[@x\x1b[C\x1b[X", "xc"},
		"repeated":           {"-\x1b[3b", "----"},
		"tabs":               {"a\tb\x1b[Zc", "a       c"},
		"wide":               {"日本x", "日本x"},
		"accents":            {"éx", "ex"},
		"drawn lines":        {"\x1b(0lqk\x1b(Bq", "┌─┐q"},
		"another screen":     {"a\x1b[?1049h\x1b[2J\x1b[Hb\x1b[?1049lc", "ac"},
		"on another screen":  {"a\x1b[?1049h\x1b[2J\x1b[Hb", "b"},
		"kept place":         {"a\x1b7\x1b[4;4Hb\x1b8c", "ac\n\n\n   b"},
		"reset":              {"\x1b[?69ha\x1bcb", "b"},
		"questions":          {"\x1b[c\x1b[6n\x1b[>c\x1b[?2026$p\x1b[?u\x1b[>1u\x1b[2 qa", "a"},
		"tab stops every 8":  {"\x1b[?5Wa\tb", "a       b"},
	} {
		t.Run(name, func(t *testing.T) {
			whole := New(10, 4)
			whole.Write([]byte(tc.out))
			pieces := New(10, 4)
			for i := range len(tc.out) {
				pieces.Write([]byte(tc.out[i : i+1]))
			}
			if got := shown(whole); got != tc.want || !whole.Sure() {
				t.Errorf("%q, want %q; sure: %v", got, tc.want, whole.Sure())
			}
			if got := shown(pieces); got != tc.want {
				t.Errorf("in pieces %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCursorAndReverse(t *testing.T) {
	s := New(10, 4)
	s.Write([]byte("> \x1b[?25l\x1b[7m \x1b[27m\x1b[1D"))
	x, y, shown := s.Cursor()
	reverse := slices.IndexFunc(s.Row(0), func(c Cell) bool { return c.Reverse })
	if x != 2 || y != 0 || shown || reverse != 2 {
		t.Fatal(x, y, shown, reverse)
	}
}

func TestWhenTheScreenIsNotSure(t *testing.T) {
	const redraw = "\x1b[H\x1b[2Jx"
	size := func(cols, rows int) func(*Screen) { return func(s *Screen) { s.Resize(cols, rows) } }
	out := func(text string) func(*Screen) { return func(s *Screen) { s.Write([]byte(text)) } }
	for name, tc := range map[string]struct {
		first        string
		do           func(*Screen)
		sure, redone bool
	}{
		"a mode not known":        {"a", out("\x1b[4h"), false, false},
		"a private one":           {"a", out("\x1b[?6h"), false, false},
		"a control not known":     {"a", out("\x1b[5$x"), false, false},
		"wider":                   {"a", size(20, 4), true, true},
		"wider, a full line":      {"0123456789", size(20, 4), false, true},
		"narrower":                {"abc", size(5, 4), true, true},
		"narrower than its text":  {"abc", size(2, 4), false, true},
		"higher":                  {"abc", size(10, 9), true, true},
		"higher, text scrolled":   {"1\r\n2\r\n3\r\n4\r\n5", size(10, 9), false, true},
		"lower":                   {"abc", size(10, 2), true, true},
		"doubted":                 {"abc", (*Screen).Doubt, false, true},
		"the same size":           {"0123456789", size(10, 4), true, true},
		"wider, non-wrapped line": {"0123456789\r\nx", size(20, 4), true, true},
		"wider, wrapped line":     {"0123456789x", size(20, 4), false, true},
		"text drawn, no place":    {"abc", func(s *Screen) { s.Doubt(); s.Write([]byte("\x1b[2J")) }, false, true},
		"placed, text not erased": {"abc", func(s *Screen) { s.Doubt(); s.Write([]byte("\x1b[H")) }, false, true},
		"vpa and cha clear place": {"abc", func(s *Screen) { s.Doubt(); s.Write([]byte("\x1b[1d\x1b[1G\x1b[Jx")) }, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			s := New(10, 4)
			s.Write([]byte(tc.first))
			tc.do(s)
			if s.Sure() != tc.sure {
				t.Errorf("sure: %v", s.Sure())
			}
			s.Write([]byte(redraw))
			if s.Sure() != tc.redone || shown(s) != "x" {
				t.Errorf("drawn anew: sure %v, %q", s.Sure(), shown(s))
			}
		})
	}
}

// Viewer attach sends (width, height-1) then (width, height) to trigger a repaint (qits-6146).
func TestViewerAttachResizeResilience(t *testing.T) {
	t.Run("alt screen height bounce stays sure", func(t *testing.T) {
		s := New(80, 24)
		s.Write([]byte("\x1b[?1049h\x1b[?25l\x1b[?5W\x1b[H\x1b[2J"))
		for i := range 24 {
			if i > 0 {
				s.Write([]byte("\r\n"))
			}
			s.Write([]byte("turn line"))
		}
		if !s.Sure() {
			t.Fatal("expected sure after initial alt-screen draw with DECST8C")
		}
		s.Resize(80, 23)
		s.Resize(80, 24)
		if !s.Sure() {
			t.Fatal("alt screen should not become unsure on height growth")
		}
	})

	t.Run("main screen scrolled recovers on repaint after (w,h-1)->(w,h)", func(t *testing.T) {
		s := New(80, 24)
		for range 30 {
			s.Write([]byte("history line\r\n"))
		}
		s.Write([]byte("> "))
		if !s.Scrolled() || !s.Sure() {
			t.Fatalf("scrolled=%v sure=%v", s.Scrolled(), s.Sure())
		}
		s.Resize(100, 29)
		if s.Sure() {
			t.Fatal("expected unsure after height growth with main-screen scrollback")
		}
		s.Write([]byte("\x1b[H\x1b[2Jhistory\r\n> "))
		if !s.Sure() {
			t.Fatal("expected sure after first repaint")
		}
		s.Resize(100, 30)
		s.Write([]byte("\x1b[H\x1b[2Jhistory\r\n> "))
		if !s.Sure() {
			t.Fatal("expected sure after second repaint")
		}
	})
}

// The daemon draws whatever a program writes, so nothing may make it panic.
func TestAnyOutputIsDrawn(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	parts := []string{"\x1b", "[", "?", ";", "日", "a", "\n", "\t", "\b", "\r", " ", "$", "\x9b", "\xff", "(", "0", "\x1b7", "\x1b8", "\x1bM", "\x1bc", "\x1b[?1049h", "\x1b[?1049l", "\x1b[?7l"}
	for _, final := range "ABCDEFGHIJKLMPSTXZ@`abdefhlmrsu" {
		parts = append(parts, "\x1b["+string(final), "\x1b[3"+string(final), "\x1b[2;3"+string(final), "\x1b[99999999;0"+string(final))
	}
	for range 300 {
		s := New(1+random.IntN(6), 1+random.IntN(4))
		for range 300 {
			s.Write([]byte(parts[random.IntN(len(parts))]))
			if random.IntN(20) == 0 {
				s.Resize(random.IntN(7), random.IntN(5))
			}
			x, y, _ := s.Cursor()
			if rows := s.Rows(); y >= len(rows) || x >= len(s.Row(y)) {
				t.Fatalf("the cursor is at %d, %d of %d rows", x, y, len(rows))
			}
		}
	}
}
