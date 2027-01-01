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

func TestReadAgyResumedScreen(t *testing.T) {
	inline := func(lines ...string) string { return strings.Join(lines, "\r\n") }
	banner := inline(agyTestBanner...)
	with := func(old, new string) string { return strings.Replace(banner, old, new, 1) + "\r\n\r\n> " }
	rule := strings.Repeat("─", 80)

	var longTurns strings.Builder
	longTurns.WriteString(banner)
	for i := range 15 {
		longTurns.WriteString("\r\n\r\n> prompt ")
		longTurns.WriteString(strings.Repeat("x", i+1))
		longTurns.WriteString("\r\n  Answer line one.\r\n  Answer line two.")
	}
	scrolled := longTurns.String() + "\r\n\r\n" + rule + "\r\n> \r\n" + rule + "\x1b[1A\x1b[3G"

	var longAnswerOnly strings.Builder
	longAnswerOnly.WriteString(banner + "\r\n\r\n> explain everything")
	for range 25 {
		longAnswerOnly.WriteString("\r\n  Detailed explanation line.")
	}
	scrolledAnswer := longAnswerOnly.String() + "\r\n\r\n> "

	altInit := "\x1b[?2026$p\x1b[?2027$p\x1b]7501;?\x07\x1b]11;?\x07\x1b[>4m\x1b[?1049h\x1b[?25l\x1b[?5W\x1b[?2004h\x1b[>4;2m\x1b[>5u\x1b[?u\x1b[H\x1b[2J"

	for name, tc := range map[string]struct {
		out  string
		want AgyScreen
	}{
		// Accepted resumed idle prompt layouts.
		"zero-turn resumed with banner":            {banner + "\r\n\r\n> ", AgyAtPrompt},
		"banner and prior turn":                    {banner + "\r\n\r\n> hello\r\n  Hello!\r\n\r\n> ", AgyAtPrompt},
		"banner, remote-control, and prior turn":   {banner + "\r\n\r\n> /remote-control\r\n  ⎿ Remote control is on\r\n\r\n> hello\r\n  Hello!\r\n\r\n> ", AgyAtPrompt},
		"banner scrolled away with prior turns":    {scrolled, AgyAtPrompt},
		"banner scrolled away, long answer only":   {scrolledAnswer, AgyAtPrompt},
		"alt screen with DECST8C and prior turns":  {altInit + "> hello\r\n  All 12 tests passed. Would you like me to commit?\r\n\r\n" + rule + "\r\n> \x1b[7m \x1b[0m\r\n" + rule, AgyAtPrompt},
		"resumed conversation discussing dialogs":  {altInit + "> fix qits-6146\r\n  Updated ReadAgyResumedScreen to refuse Sign in and Trust this folder dialogs.\r\n\r\n" + rule + "\r\n> \r\n" + rule + "\x1b[1A\x1b[3G\x1b[?25h", AgyAtPrompt},
		"resumed history with ruled box no > line": {altInit + "  Final summary line.\r\n\r\n" + rule + "\r\n> \r\n" + rule + "\x1b[1A\x1b[3G\x1b[?25h", AgyAtPrompt},

		// Strictly refused: empty, bare prompt, startup/auth/onboarding/trust/permission dialogs, menus, drafts, streaming.
		"nothing":                          {"", AgyNoBanner},
		"bare prompt without history":      {"> ", AgyNoBanner},
		"banner scrolled by blanks only":   {banner + strings.Repeat("\r\n", 24) + "> ", AgyNoBanner},
		"unknown standalone input prompt":  {"Enter your workspace slug:\r\n> ", AgyNoBanner},
		"real agy 1.6.4 sign-in dialog":    {altInit + "\n Welcome to the Antigravity CLI. You are currently not signed in.\r\n\n Select login method:\r\n > 1. Continue with Google\r\n   2. Use enterprise SSO\r\n\n   ↑/↓ Navigate · enter Select", AgyOtherText},
		"sign-in dialog ending with >":     {"Welcome to the Antigravity CLI. You are currently not signed in.\r\n\r\nPaste the authorization code (or full callback URL) and press Enter:\r\n> ", AgyOtherText},
		"sign-in above banner":             {"Sign in to go on\r\n" + banner + "\r\n\r\n> ", AgyOtherText},
		"trust folder menu":                {"Trust this folder?\r\n> 1. Yes, I trust this folder\r\n  2. No", AgyOtherText},
		"trust folder prompt ending with >": {"Trust this folder?\r\n> ", AgyOtherText},
		"do you trust project prompt":      {"Do you trust the contents of this project?\r\n> ", AgyOtherText},
		"trust folder below banner":        {banner + "\r\n\r\nTrust this folder?\r\n> ", AgyOtherText},
		"paste code below banner":          {banner + "\r\n\r\nPaste the code\r\n> ", AgyOtherText},
		"terms of service dialog":          {"Terms of Service & Data Use\r\n\r\nAccept? (y/n)\r\n> ", AgyOtherText},
		"theme onboarding prompt":          {"Choose a color theme\r\n> 1. Dark\r\n  2. Light", AgyOtherText},
		"permission confirmation y/n":      {banner + "\r\n\r\n> run tests\r\n  Allow bash command? [y/N]\r\n> ", AgyOtherText},
		"approval question above >":        {banner + "\r\n\r\n> run tests\r\n  Approve this action?\r\n> ", AgyOtherText},
		"remote-control asks":              {banner + "\r\n\r\n> /remote-control\r\n  ⎿ Turn it on? (y/n)\r\n\r\n> ", AgyOtherText},
		"signed-out banner":                {with("someone@example.test (Google AI Ultra)", "Not signed in"), AgyOtherBanner},
		"wrong directory banner":           {with(agyTestDirectory, "/workspace"), AgyOtherBanner},
		"dialog overlaid on banner":        {banner + "\r\n\r\n> \x1b7\x1b[2;4H┌ Sign in ┐\x1b8", AgyOtherBanner},
		"unsent text in resumed input":     {scrolled + "fix th", AgyInputNotEmpty},
		"slash menu in resumed input":      {longTurns.String() + "\r\n\r\n> /\r\n  /help\r\n  /model\x1b[2A\x1b[4G", AgyOtherText},
		"streaming output without prompt":  {longTurns.String() + "\r\n\r\n  Thinking...", AgyOtherText},
		"working status below prompt":      {longTurns.String() + "\r\n\r\n> \r\n  Working...\x1b[1A\x1b[3G", AgyOtherText},
		"cursor not at input column":       {scrolled + "\x1b[H", AgyCursorNotThere},
		"hidden cursor with no drawn box":  {longTurns.String() + "\r\n\r\n> \x1b[?25l", AgyCursorNotThere},
		"unknown control mode":             {scrolled + "\x1b[?6h", AgyScreenUnsure},
	} {
		t.Run(name, func(t *testing.T) {
			if got := ReadAgyResumedScreen(agyScreenOf(80, 24, tc.out), agyTestDirectory); got != tc.want {
				t.Errorf("%s, want %s", got, tc.want)
			}
		})
	}
}

func TestReadAgyResumedScreenSurvivesViewerAttachResize(t *testing.T) {
	rule := strings.Repeat("─", 80)
	history := strings.Repeat("  Prior conversation output line.\r\n", 26)
	repaint := func(cols int) string {
		r := strings.Repeat("─", cols)
		return "\x1b[H\x1b[2J> earlier prompt\r\n  Earlier reply.\r\n\r\n" + r + "\r\n> \r\n" + r + "\x1b[1A\x1b[3G\x1b[?25h"
	}

	t.Run("main screen attach resize and repaint", func(t *testing.T) {
		s := agyScreenOf(80, 24, history+rule+"\r\n> \r\n"+rule+"\x1b[1A\x1b[3G")
		if got := ReadAgyResumedScreen(s, agyTestDirectory); got != AgyAtPrompt {
			t.Fatalf("before resize: %s", got)
		}
		// Viewer attaches: (width, height-1) then (width, height).
		s.Resize(100, 29)
		s.Write([]byte(repaint(100)))
		if got := ReadAgyResumedScreen(s, agyTestDirectory); got != AgyAtPrompt {
			t.Fatalf("after (w, h-1) repaint: %s", got)
		}
		s.Resize(100, 30)
		s.Write([]byte(repaint(100)))
		if got := ReadAgyResumedScreen(s, agyTestDirectory); got != AgyAtPrompt {
			t.Fatalf("after (w, h) repaint: %s", got)
		}
	})

	t.Run("alt screen attach resize even without second repaint", func(t *testing.T) {
		s := agyScreenOf(80, 24, "\x1b[?1049h\x1b[?5W"+repaint(80))
		if got := ReadAgyResumedScreen(s, agyTestDirectory); got != AgyAtPrompt {
			t.Fatalf("initial alt screen: %s", got)
		}
		s.Resize(100, 29)
		s.Write([]byte(repaint(100)))
		s.Resize(100, 30)
		if got := ReadAgyResumedScreen(s, agyTestDirectory); got != AgyAtPrompt {
			t.Fatalf("after (w, h-1)->(w, h) on alt screen: %s", got)
		}
	})
}
