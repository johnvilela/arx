package runner

import (
	"unicode"
	"unicode/utf8"
)

// Plain takes out of the output of Docker what a terminal obeys: the control
// characters, but not the new line and the tab, the escape sequences, and the
// bytes that are not UTF-8. It also takes out the characters that change the
// direction of the text, and makes each line separator a new line: the text
// then reads the same in a terminal, in a browser and in every other program.
// A build prints what the repository of somebody else wants, and the admin
// reads it on a page and in a terminal. A sequence or a character can cross
// two calls. The zero value starts in the text.
type Plain struct {
	sequence int    // 0 in the text, 1 after ESC, 2 after ESC [, 3 after ESC ].
	cut      []byte // The start of a character that the last call did not end.
}

// Text returns the text of p.
func (c *Plain) Text(p []byte) []byte {
	if len(c.cut) > 0 {
		p = append(c.cut, p...)
		c.cut = nil
	}
	text := make([]byte, 0, len(p))
	for len(p) > 0 {
		if !utf8.FullRune(p) {
			c.cut = append(c.cut, p...) // A copy: the caller uses its bytes again.
			break
		}
		r, size := utf8.DecodeRune(p)
		switch {
		case r == utf8.RuneError && size == 1: // Not UTF-8: each terminal reads it in its own way.
		case r == 0x1b:
			c.sequence = 1
		case r < ' ' || r >= 0x7f && r <= 0x9f: // A control character ends a sequence.
			c.sequence = 0
			if r == '\n' || r == '\t' {
				text = append(text, p[0])
			}
		case c.sequence == 1: // A byte up to / continues, another one ends.
			switch {
			case r == '[':
				c.sequence = 2
			case r == ']':
				c.sequence = 3
			case r > '/':
				c.sequence = 0
			}
		case c.sequence == 2: // After the parameters, a byte from @ on ends.
			if r >= '@' {
				c.sequence = 0
			}
		case c.sequence == 3: // A title or a link ends with a control character.
		case unicode.Is(unicode.Bidi_Control, r): // It shows the rest of its line in another order.
		case r == '\u2028' || r == '\u2029': // Only some programs break the line here: all must show the same lines.
			text = append(text, '\n')
		default:
			text = append(text, p[:size]...)
		}
		p = p[size:]
	}
	return text
}
