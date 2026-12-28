package guard

import (
	"regexp"
	"strings"
)

var (
	// ANSI/VT100/ECMA-48 escape sequence patterns:
	// - OSC (7-bit ESC ] ... BEL/ST, 8-bit 0x9D ... BEL/ST/0x9C, including unterminated)
	// - APC/DCS/PM/SOS (7-bit ESC [_P^X] ... ST, 8-bit 0x9F/0x90/0x9E/0x98 ... ST/0x9C, including unterminated)
	// - CSI (7-bit ESC [ ... final, 8-bit 0x9B ... final)
	// - Other 2-byte ESC sequences and stray ESC bytes
	reOSC7 = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)?`)
	reOSC8 = regexp.MustCompile(`\x{009d}[^\x07\x1b\x{009c}]*(?:\x07|\x1b\\|\x{009c})?`)
	reAPC7 = regexp.MustCompile(`\x1b[_P^X][^\x07\x1b]*(?:\x07|\x1b\\)?`)
	reAPC8 = regexp.MustCompile(`[\x{009f}\x{0090}\x{009e}\x{0098}][^\x07\x1b\x{009c}]*(?:\x07|\x1b\\|\x{009c})?`)
	reCSI7 = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
	reCSI8 = regexp.MustCompile(`\x{009b}[0-?]*[ -/]*[@-~]`)
	reESC2 = regexp.MustCompile(`\x1b[@-Z\\\-_]`)
)

// SanitizeTerminalText strips ANSI/CSI, OSC, APC/DCS/PM/SOS escape sequences,
// stray C0/C1 control characters (preserving tabs and newlines), and Unicode
// bidirectional override/isolate characters (U+202A-U+202E, U+2066-U+2069)
// so untrusted paths, command previews, approval titles, and hook reasons
// cannot spoof or corrupt terminal UI output.
func SanitizeTerminalText(s string) string {
	if s == "" {
		return ""
	}
	cleaned := s
	cleaned = reOSC7.ReplaceAllString(cleaned, "")
	cleaned = reOSC8.ReplaceAllString(cleaned, "")
	cleaned = reAPC7.ReplaceAllString(cleaned, "")
	cleaned = reAPC8.ReplaceAllString(cleaned, "")
	cleaned = reCSI7.ReplaceAllString(cleaned, "")
	cleaned = reCSI8.ReplaceAllString(cleaned, "")
	cleaned = reESC2.ReplaceAllString(cleaned, "")

	var sb strings.Builder
	sb.Grow(len(cleaned))
	for _, r := range cleaned {
		if isUnsafeTerminalRune(r) {
			continue
		}
		sb.WriteRune(r)
	}
	return sb.String()
}

// SanitizeApprovalTitle sanitizes an approval dialog title for safe terminal display.
func SanitizeApprovalTitle(title string) string {
	return SanitizeTerminalText(title)
}

// SanitizeCommandPreview sanitizes a shell command preview for safe terminal display.
func SanitizeCommandPreview(cmd string) string {
	return SanitizeTerminalText(cmd)
}

func isUnsafeTerminalRune(r rune) bool {
	// Preserve horizontal tab and newline; strip all other C0 controls (including ESC 0x1B, CR 0x0D) and DEL.
	if r < 0x20 {
		return r != '\t' && r != '\n'
	}
	if r == 0x7f {
		return true
	}
	// Strip C1 control characters (U+0080-U+009F).
	if r >= 0x80 && r <= 0x9f {
		return true
	}
	// Strip Unicode Bidi override & isolate characters (Trojan Source / spoofing protection).
	if (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) {
		return true
	}
	return false
}
