package commands

import "unicode/utf8"

const maxTitleBytes = 256

type titleParseState uint8

const (
	titleStateNormal titleParseState = iota
	titleStateEsc
	titleStateParam
	titleStatePayload
	titleStatePayloadEsc
	titleStateIgnore
	titleStateIgnoreEsc
)

// titleTracker is a bounded streaming OSC 0/2 terminal title parser.
// It handles BEL (\x07) and 7-bit ST (\x1b\\) terminators across chunk boundaries
// without treating UTF-8 continuation byte 0x9c as C1 ST.
type titleTracker struct {
	state    titleParseState
	param    [4]byte
	paramLen int
	buf      []byte
	capped   bool
}

// Write feeds terminal output bytes into the parser, invoking onTitle for each
// completed OSC 0 or OSC 2 title sequence.
func (t *titleTracker) Write(chunk []byte, onTitle func(string)) {
	for _, b := range chunk {
		switch t.state {
		case titleStateNormal:
			if b == 0x1b {
				t.state = titleStateEsc
			}

		case titleStateEsc:
			switch b {
			case ']':
				t.paramLen = 0
				t.state = titleStateParam
			case 0x1b:
				// stay in ESC
			default:
				t.state = titleStateNormal
			}

		case titleStateParam:
			switch {
			case b >= '0' && b <= '9':
				if t.paramLen < len(t.param) {
					t.param[t.paramLen] = b
					t.paramLen++
				} else {
					// Parameter too long to be 0 or 2; remember overflow so ';' ignores it.
					t.param[0] = 'x'
				}
			case b == ';':
				if t.paramLen == 1 && (t.param[0] == '0' || t.param[0] == '2') {
					t.buf = t.buf[:0]
					t.capped = false
					t.state = titleStatePayload
				} else {
					t.state = titleStateIgnore
				}
			case b == 0x1b:
				t.state = titleStateEsc
			default:
				t.state = titleStateNormal
			}

		case titleStatePayload:
			switch b {
			case 0x07:
				t.emit(onTitle)
				t.state = titleStateNormal
			case 0x1b:
				t.state = titleStatePayloadEsc
			case 0x18, 0x1a:
				t.buf = t.buf[:0]
				t.capped = false
				t.state = titleStateNormal
			default:
				if len(t.buf) < maxTitleBytes {
					t.buf = append(t.buf, b)
				} else {
					t.capped = true
				}
			}

		case titleStatePayloadEsc:
			switch b {
			case '\\':
				t.emit(onTitle)
				t.state = titleStateNormal
			case ']':
				t.buf = t.buf[:0]
				t.capped = false
				t.paramLen = 0
				t.state = titleStateParam
			case 0x1b:
				t.buf = t.buf[:0]
				t.capped = false
				t.state = titleStateEsc
			default:
				t.buf = t.buf[:0]
				t.capped = false
				t.state = titleStateNormal
			}

		case titleStateIgnore:
			switch b {
			case 0x07, 0x18, 0x1a:
				t.state = titleStateNormal
			case 0x1b:
				t.state = titleStateIgnoreEsc
			}

		case titleStateIgnoreEsc:
			switch b {
			case '\\':
				t.state = titleStateNormal
			case ']':
				t.paramLen = 0
				t.state = titleStateParam
			case 0x1b:
				t.state = titleStateEsc
			default:
				t.state = titleStateNormal
			}
		}
	}
}

func (t *titleTracker) emit(onTitle func(string)) {
	raw := t.buf
	if t.capped {
		raw = trimTrailingIncompleteUTF8(raw)
	}
	title := string(raw)
	t.buf = t.buf[:0]
	t.capped = false
	if onTitle != nil {
		onTitle(title)
	}
}

func trimTrailingIncompleteUTF8(b []byte) []byte {
	for n := 0; n < utf8.UTFMax && len(b) > 0; n++ {
		if utf8.Valid(b) {
			return b
		}
		// Only trim an incomplete trailing rune, never corrupt valid prefix bytes.
		last := b[len(b)-1]
		if last < 0x80 {
			return b
		}
		b = b[:len(b)-1]
		if last >= 0xc0 {
			// Removed the leading byte of the truncated multi-byte rune.
			return b
		}
	}
	return b
}
