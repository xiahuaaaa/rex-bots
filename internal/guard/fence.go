package guard

import "strings"

// FenceOptions controls optional escaping inside FenceQuotedTextWithOptions.
type FenceOptions struct {
	// EscapeCodexDollar escapes '$' as '\$' so untrusted content cannot trigger
	// Codex CLI skill or variable expansions.
	EscapeCodexDollar bool
}

// FenceQuotedText wraps untrusted external text in a dynamically sized angle-bracket
// fence whose closing delimiter uses (longest consecutive '>' run in content) + 1
// characters, preventing delimiter breakout by construction.
func FenceQuotedText(label, content string) string {
	return FenceQuotedTextWithOptions(label, content, FenceOptions{})
}

// FenceQuotedTextWithOptions wraps untrusted text with optional escaping controls.
func FenceQuotedTextWithOptions(label, content string, opts FenceOptions) string {
	cleanLabel := sanitizeFenceLabel(label)
	body := content
	if opts.EscapeCodexDollar {
		body = strings.ReplaceAll(body, "$", `\$`)
	}

	fenceLen := longestConsecutiveRune(body, '>') + 1
	openLeft := strings.Repeat("<", fenceLen)
	closeRight := strings.Repeat(">", fenceLen)

	openTag := openLeft + cleanLabel + closeRight
	closeTag := openLeft + "/" + cleanLabel + closeRight

	if body == "" {
		return openTag + "\n" + closeTag
	}
	if strings.HasSuffix(body, "\n") {
		return openTag + "\n" + body + closeTag
	}
	return openTag + "\n" + body + "\n" + closeTag
}

func sanitizeFenceLabel(label string) string {
	var sb strings.Builder
	for _, r := range strings.TrimSpace(label) {
		switch r {
		case '<', '>', '/', '\\', '\r', '\n', '$':
			continue
		default:
			sb.WriteRune(r)
		}
	}
	out := strings.TrimSpace(sb.String())
	if out == "" {
		return "untrusted"
	}
	return out
}

func longestConsecutiveRune(s string, target rune) int {
	maxRun := 0
	cur := 0
	for _, r := range s {
		if r == target {
			cur++
			if cur > maxRun {
				maxRun = cur
			}
		} else {
			cur = 0
		}
	}
	return maxRun
}
