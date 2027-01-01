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
	agyMenuChoice    = regexp.MustCompile(`^(\d+[.):] |[yY](es)?/[nN]\b)`)
	agyStartupDialog = regexp.MustCompile(`(?i)(` +
		`^welcome to the antigravity cli\b.*not signed in|` +
		`^you are (currently )?not signed in\b|` +
		`^sign in\b|` +
		`^select login method\b|` +
		`^([>❯]\s*)?(\d+\.\s*)?continue with google\b|` +
		`^([>❯]\s*)?(\d+\.\s*)?use enterprise sso\b|` +
		`^(paste|enter)\s+(the\s+|your\s+)?(authorization\s+|verification\s+)?(code|token|api key|password)\b|` +
		`^trust this folder\b|` +
		`^do you trust\b|` +
		`^terms of service\b|` +
		`^accept\b.*terms\b|` +
		`^(select|choose)\s+(a\s+|your\s+)?(color\s+)?theme\b|` +
		`↑/↓.*navigate|` +
		`enter\s+select\b` +
		`)`)
	agyConfirmPrompt = regexp.MustCompile(`(?i)(` +
		`\b[yY](es)?/[nN](o)?\b|` +
		`\[[yY]/[nN]\]|` +
		`press\s+enter\b|` +
		`^(allow|approve|confirm|accept|trust|proceed|continue)\b.*\?$` +
		`)`)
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
	return readAgyScreen(screen, directory, false)
}

// ReadAgyResumedScreen is ReadAgyScreen for a session resumed with --conversation (qits-6146).
// Prior conversation turns may sit between the banner and the input line, or have scrolled the
// banner off the screen; startup, auth, onboarding, trust, permission, and confirmation dialogs,
// menus, unsent text, and streaming output are still refused.
func ReadAgyResumedScreen(screen *termscreen.Screen, directory string) AgyScreen {
	return readAgyScreen(screen, directory, true)
}

func readAgyScreen(screen *termscreen.Screen, directory string, resumed bool) AgyScreen {
	if !screen.Sure() {
		return AgyScreenUnsure
	}
	rows := screen.Rows()
	text := make([]string, len(rows)) // without the logo
	for i, row := range rows {
		text[i] = strings.TrimLeftFunc(row, func(r rune) bool { return r == ' ' || r >= '▀' && r <= '▟' })
	}
	banner := slices.IndexFunc(text, agyBannerVersion.MatchString)
	if banner >= 0 {
		switch {
		case banner+4 >= len(text), !agyBannerAccount.MatchString(text[banner+1]),
			!agyBannerModel.MatchString(text[banner+2]), text[banner+3] != directory:
			return AgyOtherBanner
		case strings.Join(text[:banner], "") != "":
			return AgyOtherText
		}
	} else if !resumed {
		return AgyNoBanner
	}

	if !resumed {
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
		if !agyCursorAtPrompt(screen, at) {
			return AgyCursorNotThere
		}
		return AgyAtPrompt
	}

	return readAgyResumedBody(screen, rows, text, banner)
}

func readAgyResumedBody(screen *termscreen.Screen, rows, text []string, banner int) AgyScreen {
	at := agyLastRow(rows, text, len(rows)-1)
	if at < 0 {
		return AgyNoBanner
	}
	if banner >= 0 && at < banner+4 {
		return AgyNoInputLine
	}
	switch {
	case !strings.HasPrefix(rows[at], ">"):
		return AgyOtherText
	case rows[at] != ">":
		return AgyInputNotEmpty
	}

	start := 0
	if banner >= 0 {
		start = banner + 4
	}
	first := agyNextRow(rows, text, start)

	if banner >= 0 {
		if first < at && rows[first] == "> /remote-control" {
			after := agyAfterAnswer(rows, text, first+1)
			if after == first+1 {
				return AgyOtherText
			}
			first = after
		}
		if first < at {
			if !agyResumedStartLine(rows[first]) || agyHasDialogAbove(rows, text, first, at) {
				return AgyOtherText
			}
		}
	} else {
		if first >= at {
			return AgyNoBanner
		}
		if agyHasDialogAbove(rows, text, first, at) {
			return AgyOtherText
		}
		if !agyHasResumedHistory(screen, rows, text, first, at) {
			return AgyNoBanner
		}
	}

	if !agyCursorAtPrompt(screen, at) {
		return AgyCursorNotThere
	}
	return AgyAtPrompt
}

// agyCursorAtPrompt checks that the terminal cursor (or a drawn reverse-video cursor) stands at the
// prompt input column of row at.
func agyCursorAtPrompt(screen *termscreen.Screen, at int) bool {
	// A CLI may hide the terminal's cursor and draw its own.
	const inputColumn = 2
	column, row, shown := screen.Cursor()
	if !shown {
		row, column = at, slices.IndexFunc(screen.Row(at), func(c termscreen.Cell) bool { return c.Reverse })
	}
	return row == at && column == inputColumn
}

// agyIsBlankOrRule reports whether row i has nothing beyond the logo or a ruled line.
func agyIsBlankOrRule(rows, text []string, i int) bool {
	return text[i] == "" || strings.Trim(rows[i], "─━ ") == ""
}

// agyIsRule reports whether row is a horizontal ruled line of at least 10 box-drawing dashes.
func agyIsRule(row string) bool {
	trimmed := strings.TrimSpace(row)
	return len([]rune(trimmed)) >= 10 && strings.Trim(trimmed, "─━") == ""
}

// agyNextRow is the first row from at on that has more than the logo or a ruled line.
func agyNextRow(rows, text []string, at int) int {
	for at < len(rows) && agyIsBlankOrRule(rows, text, at) {
		at++
	}
	return at
}

// agyLastRow is the last row at or before at that has more than the logo or a ruled line, or -1.
func agyLastRow(rows, text []string, at int) int {
	for at >= 0 && agyIsBlankOrRule(rows, text, at) {
		at--
	}
	return at
}

func agyResumedStartLine(row string) bool {
	if strings.HasPrefix(row, "> ") {
		body := strings.TrimSpace(row[2:])
		return body != "" && !agyMenuChoice.MatchString(body)
	}
	return strings.HasPrefix(strings.TrimSpace(row), "Resuming conversation")
}

func agyHasDialogAbove(rows, text []string, first, at int) bool {
	for i := first; i < at; i++ {
		if agyIsBlankOrRule(rows, text, i) {
			continue
		}
		if agyStartupDialog.MatchString(strings.TrimSpace(text[i])) ||
			agyStartupDialog.MatchString(strings.TrimSpace(rows[i])) {
			return true
		}
	}
	if prev := agyLastRow(rows, text, at-1); prev >= first {
		if agyConfirmPrompt.MatchString(strings.TrimSpace(rows[prev])) {
			return true
		}
	}
	return false
}

// agyHasResumedHistory reports whether rows[first:at] (with the banner scrolled off) shows prior
// resumed conversation content rather than an unknown standalone prompt.
func agyHasResumedHistory(screen *termscreen.Screen, rows, text []string, first, at int) bool {
	nonEmpty := 0
	for i := first; i < at; i++ {
		if agyIsBlankOrRule(rows, text, i) {
			continue
		}
		nonEmpty++
		if strings.HasPrefix(rows[i], "> ") {
			body := strings.TrimSpace(rows[i][2:])
			if body != "" && !agyMenuChoice.MatchString(body) && agyNextRow(rows, text, i+1) < at {
				return true
			}
		}
	}
	if nonEmpty == 0 {
		return false
	}
	if (at > 0 && agyIsRule(rows[at-1])) || (at+1 < len(rows) && agyIsRule(rows[at+1])) {
		return true
	}
	prev := agyLastRow(rows, text, at-1)
	if prev >= first && strings.HasSuffix(strings.TrimSpace(rows[prev]), ":") {
		return false
	}
	return (screen.Scrolled() && nonEmpty >= 3) || (first == 0 && nonEmpty >= 4)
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
