package codingagents

import (
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/termscreen"
)

// The screen is made up from what a person saw of Antigravity CLI 1.6.4, and the account is invented.
// Its bytes are not recorded, and its sign-in and trust dialogs were never seen: those here are stand-ins.

const agyTestDirectory = "/workspace/agents/adhoc-one/qits-qits"

var agyTestBanner = []string{
	"  ▄▀▀▄   Antigravity CLI 1.6.4",
	" ▄▀  ▀▄  someone@example.test (Google AI Ultra)",
	"▄▀    ▀▄ Claude Sonnet 5.5 (Medium)",
	"         " + agyTestDirectory,
}

func agyScreenOf(cols, rows int, out string) *termscreen.Screen {
	s := termscreen.New(cols, rows)
	s.Write([]byte(out))
	return s
}

func TestReadAgyScreen(t *testing.T) {
	inline := func(lines ...string) string { return strings.Join(lines, "\r\n") }
	banner := inline(agyTestBanner...)
	with := func(old, new string) string { return strings.Replace(banner, old, new, 1) + "\r\n\r\n> " }
	rule := strings.Repeat("─", 80)
	full := "\x1b[?1049h\x1b[?25l\x1b[2J\x1b[H"
	for i, line := range agyTestBanner {
		full += "\x1b[" + string(rune('1'+i)) + ";1H\x1b[36m" + strings.Replace(line, "Anti", "\x1b[0;1mAnti", 1) + "\x1b[0m"
	}
	for name, tc := range map[string]struct {
		out  string
		want AgyScreen
	}{
		"inline":                     {banner + "\r\n\r\n> ", AgyAtPrompt},
		"with ruled lines":           {banner + "\r\n" + rule + "\r\n> \r\n" + rule + "\x1b[1A\x1b[3G", AgyAtPrompt},
		"full screen":                {full + "\x1b[6;1H\x1b[2m>\x1b[0m \x1b[?25h", AgyAtPrompt},
		"a drawn cursor":             {full + "\x1b[6;1H> \x1b[7m \x1b[0m\x1b[9;1H", AgyAtPrompt},
		"text that was erased":       {banner + "\r\n\r\n> hallo\b\b\b\b\b\x1b[K", AgyAtPrompt},
		"another plan and version":   {strings.NewReplacer("1.6.4", "2.0.0-rc.1", "Google AI Ultra", "Free").Replace(banner) + "\r\n\r\n> ", AgyAtPrompt},
		"a model without its effort": {with(" (Medium)", ""), AgyAtPrompt},
		"after /remote-control":      {banner + "\r\n\r\n> /remote-control\r\n  ⎿ Remote control is on\r\n    https://example.test/a\r\n\r\n> ", AgyAtPrompt},

		"nothing":                        {"", AgyNoBanner},
		"a prompt without the banner":    {"> ", AgyNoBanner},
		"a sign-in before the banner":    {"Sign in to go on\r\n> 1. With a browser\r\n  2. With a key", AgyNoBanner},
		"a sign-in above the banner":     {"Sign in to go on\r\n" + banner + "\r\n\r\n> ", AgyOtherText},
		"a trust question below it":      {banner + "\r\n\r\nTrust this folder?\r\n> 1. Yes\r\n  2. No", AgyOtherText},
		"a menu of the banner":           {banner + "\r\n\r\n> Yes\r\n  No", AgyInputNotEmpty},
		"a menu with an empty option":    {banner + "\r\n\r\n> \r\n  No\x1b[1A\x1b[3G", AgyOtherText},
		"an indented menu":               {banner + "\r\n\r\n  > \x1b[1D", AgyOtherText},
		"another pointer":                {banner + "\r\n\r\n❯ Yes\r\n  No", AgyOtherText},
		"a code is asked for":            {banner + "\r\n\r\nPaste the code\r\n> ", AgyOtherText},
		"a question below the input":     {banner + "\r\n\r\n> \r\nTrust this folder? (y/n)\x1b[1A\x1b[3G", AgyOtherText},
		"a dialog over the banner":       {banner + "\r\n\r\n> \x1b7\x1b[2;4H┌ Sign in ┐\x1b8", AgyOtherBanner},
		"a dialog's frame around it":     {strings.ReplaceAll(banner, "\r\n", " │\r\n") + "\r\n\r\n> ", AgyNoBanner},
		"a sign-in in place of the user": {with("someone@example.test (Google AI Ultra)", "Not signed in"), AgyOtherBanner},
		"no plan":                        {with(" (Google AI Ultra)", ""), AgyOtherBanner},
		"a question for the model":       {with("Claude Sonnet 5.5 (Medium)", "Which model?"), AgyOtherBanner},
		"another directory":              {with(agyTestDirectory, "/workspace"), AgyOtherBanner},
		"a shortened directory":          {with("agents/adhoc-one", "…"), AgyOtherBanner},
		"no input line":                  {banner, AgyNoInputLine},
		"half-typed text":                {banner + "\r\n\r\n> fix th", AgyInputNotEmpty},
		"a hint in the input line":       {banner + "\r\n\r\n> \x1b[2mType a message\x1b[0m\x1b[3G", AgyInputNotEmpty},
		"a slash command's menu":         {banner + "\r\n\r\n> /\r\n  /help\r\n  /model\x1b[2A\x1b[4G", AgyInputNotEmpty},
		"a turn before":                  {banner + "\r\n\r\n> hello\r\n  Hello!\r\n\r\n> ", AgyInputNotEmpty},
		"/remote-control, half-way":      {banner + "\r\n\r\n> /remote-control", AgyOtherText},
		"/remote-control asks":           {banner + "\r\n\r\n> /remote-control\r\n  ⎿ Turn it on? (y/n)\r\n\r\n> ", AgyOtherText},
		"/remote-control has a menu":     {banner + "\r\n\r\n> /remote-control\r\n  ⎿ Pick one\r\n  > on\r\n    off\r\n\r\n> ", AgyOtherText},
		"/remote-control says a lot":     {banner + "\r\n\r\n> /remote-control\r\n  ⎿ a" + strings.Repeat("\r\n    more", 4) + "\r\n\r\n> ", AgyOtherText},
		"the cursor is elsewhere":        {banner + "\r\n\r\n> \x1b[H", AgyCursorNotThere},
		"no cursor":                      {banner + "\r\n\r\n> \x1b[?25l", AgyCursorNotThere},
		"a highlighted line":             {banner + "\r\n\r\n\x1b[?25l\x1b[7m>  \x1b[0m", AgyCursorNotThere},
		"a control that is not known":    {banner + "\r\n\r\n> \x1b[?6h", AgyScreenUnsure},
		"the banner scrolled away":       {banner + strings.Repeat("\r\n", 24) + "> ", AgyNoBanner},
	} {
		t.Run(name, func(t *testing.T) {
			if got := ReadAgyScreen(agyScreenOf(80, 24, tc.out), agyTestDirectory); got != tc.want {
				t.Errorf("%s, want %s", got, tc.want)
			}
		})
	}
}

// What a window that is too narrow, or too low, does to the banner is held. Drawn anew, it is seen.
func TestReadAgyScreenInAnotherWindow(t *testing.T) {
	out := strings.Join(agyTestBanner, "\r\n") + "\r\n\r\n> "
	for name, tc := range map[string]struct {
		cols, rows int
		want       AgyScreen
	}{
		"narrow": {40, 24, AgyOtherBanner},
		"low":    {80, 5, AgyNoBanner},
		"wide":   {200, 60, AgyAtPrompt},
	} {
		if got := ReadAgyScreen(agyScreenOf(tc.cols, tc.rows, out), agyTestDirectory); got != tc.want {
			t.Errorf("%s: %s, want %s", name, got, tc.want)
		}
	}

	s := agyScreenOf(80, 24, out)
	for _, step := range []struct {
		cols int
		out  string
		want AgyScreen
	}{
		{120, "", AgyAtPrompt},
		{40, "", AgyScreenUnsure},
		{120, "", AgyScreenUnsure},
		{120, "\x1b[H\x1b[2J" + out, AgyAtPrompt},
	} {
		s.Resize(step.cols, 24)
		s.Write([]byte(step.out))
		if got := ReadAgyScreen(s, agyTestDirectory); got != step.want {
			t.Errorf("%d columns: %s, want %s", step.cols, got, step.want)
		}
	}
}
