package tui

import (
	"strings"
	"unicode/utf8"
)

// sanitizeTerminalText strips complete AND unterminated streaming terminal
// escape sequences (7-bit ESC CSI/OSC/DCS/APC/PM/SOS and 8-bit C1 controls),
// C0/DEL control characters (preserving '\n' and converting '\t' to space),
// Unicode Bidi override/isolate/mark characters (U+202A..U+202E,
// U+2066..U+2069, U+200E, U+200F, U+061C), and zero-width spoofing characters
// (U+200B..U+200D, U+FEFF, U+2060, U+00AD, U+180E).
func sanitizeTerminalText(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))

	i := 0
	n := len(s)
	for i < n {
		c := s[i]

		// 7-bit ESC sequences (complete or unterminated).
		if c == 0x1b {
			i = skipUntrustedESCSequence(s, i)
			continue
		}

		// C0 controls and DEL.
		if c < 0x20 || c == 0x7f {
			switch c {
			case '\n':
				b.WriteByte('\n')
			case '\t':
				b.WriteByte(' ')
			case '\r':
				if i+1 < n && s[i+1] == '\n' {
					// CRLF -> skip '\r', '\n' will be written next.
				} else {
					b.WriteByte('\n')
				}
			}
			i++
			continue
		}

		// ASCII printable fast path.
		if c < 0x80 {
			b.WriteByte(c)
			i++
			continue
		}

		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			// Raw invalid byte: if it is a raw 8-bit C1 introducer (0x80..0x9F),
			// skip any associated control sequence safely.
			if c >= 0x80 && c <= 0x9f {
				i = skipUntrustedC1Sequence(s, i, rune(c), 1)
				continue
			}
			i++
			continue
		}

		// 8-bit C1 control characters (U+0080..U+009F), including CSI/OSC/DCS/APC/PM/SOS.
		if r >= 0x80 && r <= 0x9f {
			i = skipUntrustedC1Sequence(s, i, r, size)
			continue
		}

		// Unicode Bidi overrides/isolates/marks and zero-width spoofing characters.
		if isUnsafeBidiOrZeroWidthRune(r) {
			i += size
			continue
		}

		b.WriteString(s[i : i+size])
		i += size
	}
	return b.String()
}

// sanitizeSingleLineTerminalText sanitizes untrusted text and collapses
// newlines/whitespace into a crisp single line.
func sanitizeSingleLineTerminalText(s string) string {
	clean := sanitizeTerminalText(s)
	if clean == "" {
		return ""
	}
	return strings.Join(strings.Fields(clean), " ")
}

// sanitizeInlineInputChunk sanitizes untrusted/pasted text for single-line
// input fields by stripping escape sequences, C0/DEL controls, and unsafe
// bidi/zero-width runes, converting newlines/tabs to spaces WITHOUT trimming
// leading or trailing spaces on chunk boundaries.
func sanitizeInlineInputChunk(s string) string {
	clean := sanitizeTerminalText(s)
	if clean == "" {
		return ""
	}
	return strings.ReplaceAll(clean, "\n", " ")
}

// skipUntrustedESCSequence skips a 7-bit ESC sequence starting at s[i] == 0x1b.
// Both complete and unterminated sequences are consumed safely.
func skipUntrustedESCSequence(s string, i int) int {
	n := len(s)
	if i+1 >= n {
		return n
	}
	switch s[i+1] {
	case '[': // CSI: ESC [ params(0x30-0x3F)* intermediate(0x20-0x2F)* final(0x40-0x7E)
		return skipCSIBody(s, i+2)
	case ']': // OSC: terminated by BEL (0x07), ST (ESC \), or C1 ST (U+009C)
		return skipStringTerminatedBody(s, i+2, true)
	case 'P', '_', '^', 'X': // DCS, APC, PM, SOS: terminated by ST (ESC \) or C1 ST (U+009C)
		return skipStringTerminatedBody(s, i+2, false)
	case '(', ')', '*', '+', '-', '.', '/': // Character set designation (3-byte)
		if i+3 <= n {
			return i + 3
		}
		return n
	case '#': // DEC line attributes (3-byte)
		if i+3 <= n {
			return i + 3
		}
		return n
	default:
		// Standard 2-byte ESC sequence (e.g. ESC c, ESC 7, ESC =).
		return i + 2
	}
}

// skipUntrustedC1Sequence skips an 8-bit C1 control rune (U+0080..U+009F) and,
// for sequence introducers (CSI/OSC/DCS/APC/PM/SOS), skips the entire payload
// even if unterminated at end-of-string.
func skipUntrustedC1Sequence(s string, i int, r rune, size int) int {
	switch r {
	case 0x9b: // 8-bit CSI
		return skipCSIBody(s, i+size)
	case 0x9d: // 8-bit OSC
		return skipStringTerminatedBody(s, i+size, true)
	case 0x90, 0x9f, 0x9e, 0x98: // 8-bit DCS, APC, PM, SOS
		return skipStringTerminatedBody(s, i+size, false)
	default:
		return i + size
	}
}

func skipCSIBody(s string, j int) int {
	n := len(s)
	for j < n {
		b := s[j]
		if b >= 0x40 && b <= 0x7e {
			return j + 1
		}
		if b >= 0x20 && b <= 0x3f {
			j++
			continue
		}
		// Stop early on newline or any non-CSI byte so an unterminated CSI
		// cannot swallow the start of the next line or subsequent valid text.
		return j
	}
	return n
}

func skipStringTerminatedBody(s string, j int, allowBEL bool) int {
	n := len(s)
	for j < n {
		b := s[j]
		if allowBEL && b == 0x07 {
			return j + 1
		}
		if b == 0x1b {
			if j+1 < n && s[j+1] == '\\' {
				return j + 2
			}
			// Unterminated ESC at end of string.
			if j+1 >= n {
				return n
			}
		}
		if b >= 0x80 {
			r, sz := utf8.DecodeRuneInString(s[j:])
			if r == 0x9c { // 8-bit ST (U+009C)
				return j + sz
			}
			if r == utf8.RuneError && sz == 1 && b == 0x9c {
				return j + 1
			}
			j += sz
			continue
		}
		j++
	}
	return n
}

func isUnsafeBidiOrZeroWidthRune(r rune) bool {
	switch {
	// Bidi embedding/override characters (LRE, RLE, PDF, LRO, RLO).
	case r >= 0x202a && r <= 0x202e:
		return true
	// Bidi isolate characters (LRI, RLI, FSI, PDI).
	case r >= 0x2066 && r <= 0x2069:
		return true
	// Bidi marks (LRM, RLM, ALM).
	case r == 0x200e || r == 0x200f || r == 0x061c:
		return true
	// Zero-width spoofing / invisible joiner characters.
	case r == 0x200b || r == 0x200c || r == 0x200d || r == 0xfeff || r == 0x2060 || r == 0x00ad || r == 0x180e:
		return true
	default:
		return false
	}
}
