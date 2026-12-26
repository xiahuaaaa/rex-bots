package tui

import (
	"strings"
)

const maxShellHighlightBytes = 1024

// highlightShellPreview renders a permission command preview (e.g. "run_command: npm ci && go test ./...")
// with zero-dependency 24-bit TrueColor shell lexical highlighting.
// Plain text is sanitized and width-truncated BEFORE styling so ANSI escape
// sequences are never torn and input work is strictly bounded.
func highlightShellPreview(raw string, maxCols int, th Theme) string {
	clean := sanitizeSingleLineTerminalText(raw)
	if clean == "" {
		return ""
	}
	if len(clean) > maxShellHighlightBytes {
		clean = clean[:maxShellHighlightBytes]
	}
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
// - executable command tokens at start and after ';', '|', '&&', '||' (skipping leading VAR=val)
// - shell operators & redirections ('|', '||', '&&', ';', '>', '>>', '<', '2>&1', '&>')
// - single/double-quoted strings
func highlightShellCommand(cmd string, th Theme) string {
	if cmd == "" {
		return ""
	}
	if len(cmd) > maxShellHighlightBytes {
		cmd = cmd[:maxShellHighlightBytes]
	}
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
		// Control operators: &&, ||, ;, |
		if (c == '&' && i+1 < n && cmd[i+1] == '&') || (c == '|' && i+1 < n && cmd[i+1] == '|') {
			out.WriteString(th.HandedTag.Render(cmd[i : i+2]))
			i += 2
			expectCmd = true
			continue
		}
		if c == ';' || c == '|' {
			out.WriteString(th.HandedTag.Render(cmd[i : i+1]))
			i++
			expectCmd = true
			continue
		}
		// Redirections: 2>&1, 1>&2, &>, >>, >, <, 2>, 2>>
		if redirLen := matchShellRedir(cmd, i); redirLen > 0 {
			out.WriteString(th.HandedTag.Render(cmd[i : i+redirLen]))
			i += redirLen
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
		// Regular word token (stop before whitespace, operators, or redirections).
		start := i
		for i < n && !isShellDelim(cmd, i) {
			if cmd[i] == '\\' && i+1 < n {
				i += 2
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
	return c == ' ' || c == '\t' || c == ';' || c == '|' || c == '>' || c == '<' ||
		(c == '&' && i+1 < len(s) && (s[i+1] == '&' || s[i+1] == '>'))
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
