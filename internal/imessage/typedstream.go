package imessage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

var (
	// ErrInvalidTypedStream is returned when an attributedBody blob does not match
	// Apple's NSArchiver typedstream layout for NSString.
	ErrInvalidTypedStream = errors.New("imessage: invalid typedstream attributedBody")
)

const objectReplacementRune = '\uFFFC'

// DecodeAttributedBody decodes the UTF-8 message text stored in macOS Messages'
// `message.attributedBody` BLOB (Apple NSArchiver `streamtyped` format).
//
// Supported length encodings immediately following the `\x01+` NSString marker:
//   - < 0x80: 1-byte unsigned length
//   - 0x81:   uint16 little-endian
//   - 0x82:   uint32 little-endian
//   - 0x83:   uint64 little-endian
//
// Embedded U+FFFC attachment replacement characters are stripped from the result.
func DecodeAttributedBody(blob []byte) (string, error) {
	if len(blob) == 0 {
		return "", fmt.Errorf("%w: empty blob", ErrInvalidTypedStream)
	}
	headerWindow := blob
	if len(headerWindow) > 32 {
		headerWindow = headerWindow[:32]
	}
	if !bytes.Contains(headerWindow, []byte("streamtyped")) {
		return "", fmt.Errorf("%w: missing streamtyped header", ErrInvalidTypedStream)
	}

	nsIdx := bytes.Index(blob, []byte("NSString"))
	if nsIdx < 0 {
		return "", fmt.Errorf("%w: missing NSString marker", ErrInvalidTypedStream)
	}

	searchEnd := nsIdx + 64
	if searchEnd > len(blob) {
		searchEnd = len(blob)
	}
	window := blob[nsIdx:searchEnd]

	var lenPos int
	if rel := bytes.Index(window, []byte{0x01, '+'}); rel >= 0 {
		lenPos = nsIdx + rel + 2
	} else if rel := bytes.IndexByte(window, '+'); rel >= 0 {
		lenPos = nsIdx + rel + 1
	} else {
		return "", fmt.Errorf("%w: missing string length marker", ErrInvalidTypedStream)
	}

	if lenPos >= len(blob) {
		return "", fmt.Errorf("%w: truncated length byte", ErrInvalidTypedStream)
	}

	b0 := blob[lenPos]
	var (
		length uint64
		start  int
	)
	switch {
	case b0 < 0x80:
		length = uint64(b0)
		start = lenPos + 1
	case b0 == 0x81:
		if lenPos+3 > len(blob) {
			return "", fmt.Errorf("%w: truncated uint16 length", ErrInvalidTypedStream)
		}
		length = uint64(binary.LittleEndian.Uint16(blob[lenPos+1 : lenPos+3]))
		start = lenPos + 3
	case b0 == 0x82:
		if lenPos+5 > len(blob) {
			return "", fmt.Errorf("%w: truncated uint32 length", ErrInvalidTypedStream)
		}
		length = uint64(binary.LittleEndian.Uint32(blob[lenPos+1 : lenPos+5]))
		start = lenPos + 5
	case b0 == 0x83:
		if lenPos+9 > len(blob) {
			return "", fmt.Errorf("%w: truncated uint64 length", ErrInvalidTypedStream)
		}
		length = binary.LittleEndian.Uint64(blob[lenPos+1 : lenPos+9])
		start = lenPos + 9
	default:
		return "", fmt.Errorf("%w: unsupported length tag 0x%02x", ErrInvalidTypedStream, b0)
	}

	if length > uint64(len(blob)-start) {
		return "", fmt.Errorf("%w: length %d exceeds remaining %d bytes", ErrInvalidTypedStream, length, len(blob)-start)
	}
	raw := blob[start : start+int(length)]
	if !utf8.Valid(raw) {
		return "", fmt.Errorf("%w: invalid UTF-8 payload", ErrInvalidTypedStream)
	}

	return cleanMessageText(string(raw)), nil
}

// cleanMessageText strips U+FFFC attachment placeholders and surrounding whitespace.
func cleanMessageText(s string) string {
	if s == "" {
		return ""
	}
	cleaned := strings.Map(func(r rune) rune {
		if r == objectReplacementRune {
			return -1
		}
		return r
	}, s)
	return strings.TrimSpace(cleaned)
}

// ExtractTargetGUID normalizes an iMessage associated_message_guid or reply_to_guid
// by stripping part-index prefixes like "p:0/" or "bp:".
func ExtractTargetGUID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "p:") {
		if slash := strings.IndexByte(s, '/'); slash >= 0 && slash+1 < len(s) {
			digits := s[2:slash]
			if digits != "" && isAllASCII(digits) {
				s = s[slash+1:]
			}
		}
	}
	s = strings.TrimPrefix(s, "bp:")
	return strings.TrimSpace(s)
}

func isAllASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
