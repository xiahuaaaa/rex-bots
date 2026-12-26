package tui

import (
	"strings"
	"unicode/utf8"
)

const maxShellHighlightBytes = 1024

// isShellCommandTool reports whether a permission tool name executes a shell
// command line and should receive shell lexical highlighting.
func isShellCommandTool(toolName string) bool {
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "run_command", "bash", "shell":
		return true
	default:
		return false
	}
}

// truncateUTF8Bytes returns a prefix of s of at most maxBytes bytes, backing up
// to a valid UTF-8 rune start boundary so multi-byte runes are never split.
func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// highlightShellPreview renders a permission command preview (e.g. "run_command: npm ci && go test ./...")
// with zero-dependency 24-bit TrueColor shell lexical highlighting.
// Plain text is sanitized and width-truncated BEFORE styling so ANSI escape
// sequences are never torn and input work is strictly bounded.
func highlightShellPreview(raw string, maxCols int, th Theme) string {
	clean := sanitizeSingleLineTerminalText(raw)
	if clean == "" {
		return ""
	}
	clean = truncateUTF8Bytes(clean, maxShellHighlightBytes)
	if maxCols > 0 {
		clean = truncateWidth(clean, maxCols)
	}

	// Preserve leading "tool_name: " prefix styling separately from the shell command.
	prefix := ""
	cmd := clean
	if colon := strings.Index(clean, ": "); colon > 0 && colon < 32 && !strings.ContainsAny(clean[:colon], " \t/|;&") {
		prefix = clean[:colon+2]
		cmd = clean[colon+2:]
	}

	var b strings.Builder
	b.Grow(len(clean) * 2)
	if prefix != "" {
		b.WriteString(th.Subtext.Render(prefix))
	}
	b.WriteString(highlightShellCommand(cmd, th))
	return b.String()
}

// highlightShellCommand lexes a bounded shell command string and highlights:
// - executable command tokens at start and after ';', '|', '&', '&&', '||' (skipping leading VAR=val)
// - shell operators & redirections ('|', '||', '&', '&&', ';', '>', '>>', '<', '2>&1', '&>')
// - single/double-quoted strings (including embedded quotes inside word tokens)
func highlightShellCommand(cmd string, th Theme) string {
	if cmd == "" {
		return ""
	}
	cmd = truncateUTF8Bytes(cmd, maxShellHighlightBytes)
	var out strings.Builder
	out.Grow(len(cmd) * 2)
	expectCmd := true
	n := len(cmd)
	for i := 0; i < n; {
		c := cmd[i]
		if c == ' ' || c == '\t' {
			start := i
			for i < n && (cmd[i] == ' ' || cmd[i] == '\t') {
				i++
			}
			out.WriteString(cmd[start:i])
			continue
		}
		// Multi-char control operators: &&, ||
		if (c == '&' && i+1 < n && cmd[i+1] == '&') || (c == '|' && i+1 < n && cmd[i+1] == '|') {
			out.WriteString(th.HandedTag.Render(cmd[i : i+2]))
			i += 2
			expectCmd = true
			continue
		}
		// Redirections: 2>&1, 1>&2, &>>, &>, >>, >, <, 2>, 2>> (check before standalone '&')
		if redirLen := matchShellRedir(cmd, i); redirLen > 0 {
			out.WriteString(th.HandedTag.Render(cmd[i : i+redirLen]))
			i += redirLen
			continue
		}
		// Single-char control operators: ;, |, &
		if c == ';' || c == '|' || c == '&' {
			out.WriteString(th.HandedTag.Render(cmd[i : i+1]))
			i++
			expectCmd = true
			continue
		}
		// Quoted string token.
		if c == '\'' || c == '"' {
			start := i
			quote := c
			i++
			for i < n {
				if quote == '"' && cmd[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if cmd[i] == quote {
					i++
					break
				}
				i++
			}
			tok := cmd[start:i]
			if expectCmd {
				out.WriteString(th.WorkingTag.Render(tok))
				expectCmd = false
			} else {
				out.WriteString(th.ReviewTag.Render(tok))
			}
			continue
		}
		// Regular word token (track embedded single/double quotes so delimiters
		// inside quotes like FOO="a;b", -m"fix; test", or --filter="a|b" stay intact).
		start := i
		var quote byte
		for i < n {
			ch := cmd[i]
			if quote != 0 {
				if quote == '"' && ch == '\\' && i+1 < n {
					i += 2
					continue
				}
				if ch == quote {
					quote = 0
				}
				i++
				continue
			}
			if isShellDelim(cmd, i) {
				break
			}
			if ch == '\\' && i+1 < n {
				i += 2
				continue
			}
			if ch == '\'' || ch == '"' {
				quote = ch
				i++
				continue
			}
			i++
		}
		tok := cmd[start:i]
		if expectCmd {
			if isShellEnvAssign(tok) {
				out.WriteString(th.Subtext.Render(tok))
			} else {
				out.WriteString(th.WorkingTag.Render(tok))
				expectCmd = false
			}
		} else if strings.HasPrefix(tok, "-") {
			out.WriteString(th.Subtext.Render(tok))
		} else {
			out.WriteString(th.Text.Render(tok))
		}
	}
	return out.String()
}

func matchShellRedir(s string, i int) int {
	rem := s[i:]
	for _, op := range []string{"2>&1", "1>&2", "&>>", "2>>", "1>>", "&>", "2>", "1>", ">>", "<<", "<&", ">&", ">", "<"} {
		if strings.HasPrefix(rem, op) {
			// Ensure numeric fd prefixes like "2>" aren't matched mid-word; caller only invokes at token start.
			return len(op)
		}
	}
	return 0
}

func isShellDelim(s string, i int) bool {
	c := s[i]
	return c == ' ' || c == '\t' || c == ';' || c == '|' || c == '>' || c == '<' || c == '&'
}

func isShellEnvAssign(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := tok[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_' || (i > 0 && c >= '0' && c <= '9')
		if !ok {
			return false
		}
	}
	return true
}
