package rexbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

const terminalCreatorName = "com.superlogical.terminal"

// PTYGuardCheck identifies one of the four atomic pre-delivery PTY checks.
type PTYGuardCheck string

const (
	CheckBlockExists    PTYGuardCheck = "block_exists"
	CheckExpectedAgent  PTYGuardCheck = "expected_agent"
	CheckNotShellPrompt PTYGuardCheck = "not_shell_prompt"
	CheckNoDraft        PTYGuardCheck = "no_draft"
)

// PTYGuardError is returned when any pre-delivery guard check fails.
type PTYGuardError struct {
	Check  PTYGuardCheck
	Reason string
	Report PTYGuardReport
}

func (e *PTYGuardError) Error() string {
	return fmt.Sprintf("rexbridge: pty guard failed [%s]: %s", e.Check, e.Reason)
}

// TerminalProcessInfo mirrors one process entry from com.superlogical.terminal.process.
type TerminalProcessInfo struct {
	PID         int    `json:"pid"`
	UserID      int    `json:"user_id"`
	User        string `json:"user,omitempty"`
	Name        string `json:"name"`
	Argv0       string `json:"argv0,omitempty"`
	Path        string `json:"path,omitempty"`
	InvokedPath string `json:"invoked_path,omitempty"`
	Script      string `json:"script,omitempty"`
	CWD         string `json:"cwd,omitempty"`
}

// TerminalLastExit mirrors last_exit from com.superlogical.terminal.process.
type TerminalLastExit struct {
	ExitCode int    `json:"exit_code"`
	Error    string `json:"error,omitempty"`
}

// TerminalProcessSnapshot mirrors the output of com.superlogical.terminal.process.
type TerminalProcessSnapshot struct {
	Child      *TerminalProcessInfo  `json:"child,omitempty"`
	Foreground *TerminalProcessInfo  `json:"foreground,omitempty"`
	Ancestors  []TerminalProcessInfo `json:"ancestors,omitempty"`
	LastExit   *TerminalLastExit     `json:"last_exit,omitempty"`
}

// PTYDeliveryCheckRequest specifies the target terminal block and expected agent.
type PTYDeliveryCheckRequest struct {
	SessionID     string
	BlockID       string
	ExpectedAgent string // e.g. "agy", "claude", "codex"
}

// PTYDeliverRequest specifies a guarded atomic PTY text delivery.
type PTYDeliverRequest struct {
	SessionID     string
	BlockID       string
	ExpectedAgent string
	Text          string
	Submit        bool // true = paste + enter atomically via com.superlogical.terminal.input
}

// PTYGuardCheckResult records the outcome of a single guard check.
type PTYGuardCheckResult struct {
	Check  PTYGuardCheck
	Passed bool
	Detail string
}

// PTYGuardReport aggregates all four atomic pre-delivery checks.
type PTYGuardReport struct {
	Passed      bool
	FailedCheck PTYGuardCheck
	Reason      string
	Checks      []PTYGuardCheckResult
	Block       *BlockInfo
	Foreground  *TerminalProcessInfo
	ScreenTail  string
}

var knownShellNames = map[string]struct{}{
	"sh":    {},
	"bash":  {},
	"zsh":   {},
	"fish":  {},
	"dash":  {},
	"ash":   {},
	"ksh":   {},
	"csh":   {},
	"tcsh":  {},
	"nu":    {},
	"pwsh":  {},
	"login": {},
}

// Common shell prompt patterns on the last non-empty terminal line when an
// agent has exited back to an interactive shell.
var shellPromptPatterns = []*regexp.Regexp{
	regexp.MustCompile(`^[A-Za-z0-9_.-]+@[A-Za-z0-9_.-]+[:\s].*[%$#]\s*$`),
	regexp.MustCompile(`^(~|/[A-Za-z0-9_./-]*)\s+[%$#]\s*$`),
	regexp.MustCompile(`^(bash|zsh|sh)-[0-9.]+\$\s*$`),
	regexp.MustCompile(`^\[[^\]]+@[^\]]+\][%$#]\s*$`),
}

// Agent composer prompt prefixes (e.g. agy / claude / codex input box).
var agentComposerPromptRe = regexp.MustCompile(`^\s*[❯›>]\s*(.*)$`)

// Known empty composer placeholder hints that are NOT user drafts.
var composerPlaceholderHints = []string{
	"ask anything",
	"type a message",
	"send a message",
	"enter a message",
	"write a message",
	"what would you like",
	"try ",
	"press enter",
	"message ",
}

// CheckPTYDeliveryGuard performs all four pre-delivery safety checks without
// writing any bytes to the target terminal:
//  1. Target block exists, is a terminal, and is actively placed (not detached/closed).
//  2. Foreground process is running and matches ExpectedAgent.
//  3. Terminal is NOT sitting at a bare interactive shell prompt.
//  4. Agent composer has no unsent user draft text.
func (b *Bridge) CheckPTYDeliveryGuard(ctx context.Context, req PTYDeliveryCheckRequest) (PTYGuardReport, error) {
	if strings.TrimSpace(req.SessionID) == "" || strings.TrimSpace(req.BlockID) == "" {
		return PTYGuardReport{}, errors.New("rexbridge: session_id and block_id are required for PTY guard")
	}
	if strings.TrimSpace(req.ExpectedAgent) == "" {
		return PTYGuardReport{}, errors.New("rexbridge: expected_agent is required for PTY guard")
	}

	report := PTYGuardReport{
		Checks: make([]PTYGuardCheckResult, 0, 4),
	}

	fail := func(check PTYGuardCheck, reason string) (PTYGuardReport, error) {
		report.Passed = false
		report.FailedCheck = check
		report.Reason = reason
		report.Checks = append(report.Checks, PTYGuardCheckResult{
			Check:  check,
			Passed: false,
			Detail: reason,
		})
		return report, &PTYGuardError{
			Check:  check,
			Reason: reason,
			Report: report,
		}
	}

	// Check 1: Block exists, is a terminal, and is placed.
	blk, found, err := b.findBlock(ctx, req.SessionID, req.BlockID)
	if err != nil {
		return fail(CheckBlockExists, fmt.Sprintf("list_blocks failed: %v", err))
	}
	if !found {
		return fail(CheckBlockExists, fmt.Sprintf("block %s not found in session %s", req.BlockID, req.SessionID))
	}
	if blk.CreatorName != "" && blk.CreatorName != terminalCreatorName {
		return fail(CheckBlockExists, fmt.Sprintf("block %s is %q, not a terminal", req.BlockID, blk.CreatorName))
	}
	if blk.Placement != "placed" {
		return fail(CheckBlockExists, fmt.Sprintf("block %s placement is %q (expected placed)", req.BlockID, blk.Placement))
	}
	blkCopy := blk
	report.Block = &blkCopy
	report.Checks = append(report.Checks, PTYGuardCheckResult{
		Check:  CheckBlockExists,
		Passed: true,
		Detail: fmt.Sprintf("block %s is placed", blk.BlockID),
	})

	// Check 2: Foreground process is alive and matches ExpectedAgent.
	procSnap, err := b.inspectTerminalProcess(ctx, req.SessionID, req.BlockID)
	if err != nil {
		return fail(CheckExpectedAgent, fmt.Sprintf("inspect terminal process failed: %v", err))
	}
	if procSnap.LastExit != nil {
		return fail(CheckExpectedAgent, fmt.Sprintf("terminal program already exited (code=%d)", procSnap.LastExit.ExitCode))
	}
	if procSnap.Foreground == nil {
		return fail(CheckExpectedAgent, "no foreground process detected")
	}
	fgCopy := *procSnap.Foreground
	report.Foreground = &fgCopy
	if !processMatchesAgent(procSnap, req.ExpectedAgent) {
		return fail(CheckExpectedAgent, fmt.Sprintf("foreground process %q (argv0=%q, invoked=%q) does not match expected agent %q",
			procSnap.Foreground.Name, procSnap.Foreground.Argv0, procSnap.Foreground.InvokedPath, req.ExpectedAgent))
	}
	report.Checks = append(report.Checks, PTYGuardCheckResult{
		Check:  CheckExpectedAgent,
		Passed: true,
		Detail: fmt.Sprintf("foreground matches %s (pid=%d)", req.ExpectedAgent, procSnap.Foreground.PID),
	})

	// Check 3: Not at an interactive shell prompt (process + active screen).
	if isShellProcess(*procSnap.Foreground) {
		return fail(CheckNotShellPrompt, fmt.Sprintf("foreground process %q is a shell", procSnap.Foreground.Name))
	}
	screen, err := b.readActiveScreen(ctx, req.SessionID, req.BlockID)
	if err != nil {
		return fail(CheckNotShellPrompt, fmt.Sprintf("read active screen failed: %v", err))
	}
	report.ScreenTail = lastNonEmptyLines(screen, 8)
	if promptLine, isShell := detectShellPromptLine(screen); isShell {
		return fail(CheckNotShellPrompt, fmt.Sprintf("screen appears to show shell prompt: %q", promptLine))
	}
	report.Checks = append(report.Checks, PTYGuardCheckResult{
		Check:  CheckNotShellPrompt,
		Passed: true,
		Detail: "foreground and screen are not a shell prompt",
	})

	// Check 4: No unsent user draft in the agent composer.
	if draft, hasDraft := detectUnsentDraft(screen); hasDraft {
		return fail(CheckNoDraft, fmt.Sprintf("unsent draft text detected in composer: %q", draft))
	}
	report.Checks = append(report.Checks, PTYGuardCheckResult{
		Check:  CheckNoDraft,
		Passed: true,
		Detail: "composer has no unsent draft",
	})

	report.Passed = true
	return report, nil
}

// SafeDeliverPTY runs all four pre-delivery checks and, only if all pass,
// delivers req.Text atomically via com.superlogical.terminal.input.
func (b *Bridge) SafeDeliverPTY(ctx context.Context, req PTYDeliverRequest) (PTYGuardReport, error) {
	if strings.TrimSpace(req.Text) == "" {
		return PTYGuardReport{}, errors.New("rexbridge: delivery text must not be empty")
	}
	report, err := b.CheckPTYDeliveryGuard(ctx, PTYDeliveryCheckRequest{
		SessionID:     req.SessionID,
		BlockID:       req.BlockID,
		ExpectedAgent: req.ExpectedAgent,
	})
	if err != nil {
		return report, err
	}
	if b.cfg.DryRun {
		return report, nil
	}

	parts := []map[string]string{{"paste": req.Text}}
	if req.Submit {
		parts = append(parts, map[string]string{"key": "enter"})
	}
	payload := map[string]any{
		"session_id": req.SessionID,
		"block_id":   req.BlockID,
		"args": map[string]any{
			"parts": parts,
		},
	}
	if _, err := b.callRexAPI(ctx, terminalCreatorName+".input", payload); err != nil {
		return report, fmt.Errorf("rexbridge: deliver PTY input: %w", err)
	}
	return report, nil
}

func (b *Bridge) findBlock(ctx context.Context, sessionID, blockID string) (BlockInfo, bool, error) {
	raw, err := b.callRexAPI(ctx, "session.list_blocks", map[string]any{
		"session_id": sessionID,
	})
	if err != nil {
		return BlockInfo{}, false, err
	}
	var res struct {
		Blocks []BlockInfo `json:"blocks"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return BlockInfo{}, false, fmt.Errorf("decode session.list_blocks: %w", err)
	}
	for _, blk := range res.Blocks {
		if blk.BlockID == blockID {
			return blk, true, nil
		}
	}
	return BlockInfo{}, false, nil
}

func (b *Bridge) inspectTerminalProcess(ctx context.Context, sessionID, blockID string) (TerminalProcessSnapshot, error) {
	raw, err := b.callRexAPI(ctx, terminalCreatorName+".process", map[string]any{
		"session_id": sessionID,
		"block_id":   blockID,
		"args":       map[string]any{},
	})
	if err != nil {
		return TerminalProcessSnapshot{}, err
	}
	var snap TerminalProcessSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return TerminalProcessSnapshot{}, fmt.Errorf("decode terminal.process: %w", err)
	}
	return snap, nil
}

func (b *Bridge) readActiveScreen(ctx context.Context, sessionID, blockID string) (string, error) {
	raw, err := b.callRexAPI(ctx, terminalCreatorName+".format", map[string]any{
		"session_id": sessionID,
		"block_id":   blockID,
		"args": map[string]any{
			"format": "text",
			"trim":   true,
			"area": map[string]any{
				"from": map[string]any{"tag": "active", "x": 0, "y": 0},
			},
		},
	})
	if err != nil {
		return "", err
	}
	var res struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", fmt.Errorf("decode terminal.format: %w", err)
	}
	return res.Content, nil
}

// processMatchesAgent matches foreground (and optionally its interpreter/wrapper
// info) against expectedAgent. Inspects invoked_path, argv0, script, path, and
// name because CLIs like Claude report version strings as process name.
func processMatchesAgent(snap TerminalProcessSnapshot, expectedAgent string) bool {
	if snap.Foreground == nil {
		return false
	}
	want := strings.ToLower(strings.TrimSpace(expectedAgent))
	if want == "" {
		return false
	}
	if isShellProcess(*snap.Foreground) {
		return false
	}
	if singleProcessMatches(*snap.Foreground, want) {
		return true
	}
	// Some agents run as a thin wrapper spawning a child binary; check nearest ancestor
	// only if foreground is a known runtime (node/bun/python) running that agent.
	fgBase := normalizeProcBase(snap.Foreground.Name)
	if fgBase == "node" || fgBase == "bun" || fgBase == "deno" || fgBase == "python" || fgBase == "python3" {
		for _, anc := range snap.Ancestors {
			if isShellProcess(anc) {
				break
			}
			if singleProcessMatches(anc, want) {
				return true
			}
		}
	}
	return false
}

func singleProcessMatches(p TerminalProcessInfo, want string) bool {
	candidates := []string{p.InvokedPath, p.Argv0, p.Script, p.Path, p.Name}
	for _, raw := range candidates {
		if raw == "" {
			continue
		}
		base := normalizeProcBase(raw)
		if base == want || strings.HasPrefix(base, want+"-") || strings.HasPrefix(base, want+".") {
			return true
		}
		// Match path segments like .../agy/... or .../claude-code/...
		lowerPath := strings.ToLower(filepath.ToSlash(raw))
		if strings.Contains(lowerPath, "/"+want+"/") || strings.HasSuffix(lowerPath, "/"+want) {
			return true
		}
	}
	return false
}

func isShellProcess(p TerminalProcessInfo) bool {
	for _, raw := range []string{p.InvokedPath, p.Argv0, p.Name} {
		if raw == "" {
			continue
		}
		base := normalizeProcBase(raw)
		if _, ok := knownShellNames[base]; ok {
			return true
		}
		// If the primary identifier is non-shell, stop checking weaker fallbacks.
		return false
	}
	return false
}

func normalizeProcBase(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// Strip leading login-shell dash, e.g. "-zsh".
	s = strings.TrimPrefix(s, "-")
	// If argv0 has flags or whitespace, take the executable token.
	if fields := strings.Fields(s); len(fields) > 0 {
		s = fields[0]
	}
	return strings.ToLower(filepath.Base(s))
}

func nonEmptyLines(screen string) []string {
	rawLines := strings.Split(strings.ReplaceAll(screen, "\r\n", "\n"), "\n")
	var out []string
	for _, l := range rawLines {
		trimmed := strings.TrimRight(l, " \t")
		if strings.TrimSpace(trimmed) != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func lastNonEmptyLines(screen string, n int) string {
	lines := nonEmptyLines(screen)
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func detectShellPromptLine(screen string) (string, bool) {
	lines := nonEmptyLines(screen)
	if len(lines) == 0 {
		return "", false
	}
	last := strings.TrimSpace(lines[len(lines)-1])
	for _, re := range shellPromptPatterns {
		if re.MatchString(last) {
			return last, true
		}
	}
	return "", false
}

// detectUnsentDraft inspects the bottom composer region of the active screen
// for an agent input prompt (`>`, `❯`, `›`) followed by non-placeholder text.
func detectUnsentDraft(screen string) (string, bool) {
	lines := nonEmptyLines(screen)
	if len(lines) == 0 {
		return "", false
	}
	// Inspect up to the last 6 non-empty lines (status bar may sit below composer).
	start := len(lines) - 6
	if start < 0 {
		start = 0
	}
	for i := len(lines) - 1; i >= start; i-- {
		line := lines[i]
		if isBoxBorderLine(line) {
			continue
		}
		m := agentComposerPromptRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		body := strings.TrimSpace(m[1])
		// Strip common trailing box borders or cursor glyphs.
		body = strings.TrimRight(body, "│┃▏▕█▌▎ ")
		body = strings.TrimSpace(body)
		if body == "" {
			return "", false
		}
		if isPlaceholderHint(body) {
			return "", false
		}
		return body, true
	}
	return "", false
}

func isBoxBorderLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return true
	}
	for _, r := range trimmed {
		switch r {
		case '─', '━', '═', '-', '=', '┌', '┐', '└', '┘', '╭', '╮', '╰', '╯', '├', '┤', '┬', '┴', '┼', ' ':
			continue
		default:
			return false
		}
	}
	return true
}

func isPlaceholderHint(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))
	for _, hint := range composerPlaceholderHints {
		if strings.HasPrefix(lower, hint) {
			return true
		}
	}
	return false
}
