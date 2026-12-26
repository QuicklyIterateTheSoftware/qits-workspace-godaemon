package codingagents

import (
	"regexp"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/termscreen"
)

// AgyScreen is what a look at an Antigravity terminal found. It is a code of ours, never the screen's
// text: that has the person's address.
type AgyScreen string

const (
	AgyAtPrompt       AgyScreen = "AT_PROMPT"
	AgyScreenUnsure   AgyScreen = "SCREEN_UNSURE"    // a control that termscreen does not draw, or a resize
	AgyNoBanner       AgyScreen = "NO_BANNER"        // also when it has scrolled away
	AgyOtherBanner    AgyScreen = "OTHER_BANNER"     // its lines are not the known ones, or too long for the window
	AgyOtherText      AgyScreen = "OTHER_TEXT"       // such as a dialog
	AgyNoInputLine    AgyScreen = "NO_INPUT_LINE"    //
	AgyInputNotEmpty  AgyScreen = "INPUT_NOT_EMPTY"  // also an option of a menu
	AgyCursorNotThere AgyScreen = "CURSOR_NOT_THERE" // or it blinks
)

var (
	agyBannerVersion = regexp.MustCompile(`^Antigravity CLI v?\d+(\.\d+)+[-+.0-9A-Za-z]*$`)
	agyBannerAccount = regexp.MustCompile(`^[^\s@]+@[^\s@]+ \([^()]+\)$`)
	agyBannerModel   = regexp.MustCompile(`^\p{L}[^?:]*$`)
	agyRemoteAnswer  = regexp.MustCompile(`^ +[⎿└╰] *(\S.*)$`)
	agyOption        = regexp.MustCompile(`^(\W|\w{1,2}[.):] )|\?(\s|$)|\b[yY](es)?/[nN]`)
)

// agyRemoteAnswerRows is how long the answer to /remote-control may be.
const agyRemoteAnswerRows = 4

// ReadAgyScreen reports whether a signed-in Antigravity CLI that was started in directory shows its
// empty input line, and nothing else that could take an Enter (qits-5269). The rule is what a person saw
// of 1.6.4: a banner of four lines (name and version, the account with its plan, the model, the
// directory) with a logo on its left, and below it a line that begins with ">". No other text may
// stand on the screen, except the command /remote-control with its answer, which that person saw there
// too. How a sign-in or trust dialog looks is not known, so everything else counts as one.
func ReadAgyScreen(screen *termscreen.Screen, directory string) AgyScreen {
	if !screen.Sure() {
		return AgyScreenUnsure
	}
	rows := screen.Rows()
	text := make([]string, len(rows)) // without the logo
	for i, row := range rows {
		text[i] = strings.TrimLeftFunc(row, func(r rune) bool { return r == ' ' || r >= '▀' && r <= '▟' })
	}
	banner := slices.IndexFunc(text, agyBannerVersion.MatchString)
	switch {
	case banner < 0:
		return AgyNoBanner
	case banner+4 >= len(text), !agyBannerAccount.MatchString(text[banner+1]),
		!agyBannerModel.MatchString(text[banner+2]), text[banner+3] != directory:
		return AgyOtherBanner
	case strings.Join(text[:banner], "") != "":
		return AgyOtherText
	}

	at := agyNextRow(rows, text, banner+4)
	if at < len(rows) && rows[at] == "> /remote-control" {
		at = agyAfterAnswer(rows, text, at+1)
	}
	switch {
	case at >= len(rows):
		return AgyNoInputLine
	case !strings.HasPrefix(rows[at], ">"):
		return AgyOtherText
	case rows[at] != ">":
		return AgyInputNotEmpty
	case agyNextRow(rows, text, at+1) < len(rows):
		return AgyOtherText
	}

	// A CLI may hide the terminal's cursor and draw its own.
	const inputColumn = 2
	column, row, shown := screen.Cursor()
	if !shown {
		row, column = at, slices.IndexFunc(screen.Row(at), func(c termscreen.Cell) bool { return c.Reverse })
	}
	if row != at || column != inputColumn {
		return AgyCursorNotThere
	}
	return AgyAtPrompt
}

// agyNextRow is the first row from at on that has more than the logo or a ruled line.
func agyNextRow(rows, text []string, at int) int {
	for at < len(rows) && (text[at] == "" || strings.Trim(rows[at], "─━ ") == "") {
		at++
	}
	return at
}

// agyAfterAnswer is the first row after the answer to a command that begins in row at. It is at itself
// when that is no such answer, or one that may ask something.
func agyAfterAnswer(rows, text []string, at int) int {
	if at >= len(rows) {
		return at
	}
	first := agyRemoteAnswer.FindStringSubmatch(rows[at])
	if first == nil || agyOption.MatchString(first[1]) {
		return at
	}
	end := at + 1
	for ; end < len(rows) && strings.HasPrefix(rows[end], "  "); end++ {
		if end-at >= agyRemoteAnswerRows || agyOption.MatchString(strings.TrimSpace(rows[end])) {
			return at
		}
	}
	return agyNextRow(rows, text, end)
}
