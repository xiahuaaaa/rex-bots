package rexbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const terminalCreatorName = "com.superlogical.terminal"

// PTYGuardCheck identifies one of the atomic pre-delivery PTY checks.
type PTYGuardCheck string

const (
	CheckBlockExists    PTYGuardCheck = "block_exists"
	CheckExpectedAgent  PTYGuardCheck = "expected_agent"
	CheckOSC7501Ready   PTYGuardCheck = "osc7501_ready"
	CheckNotShellPrompt PTYGuardCheck = "not_shell_prompt"
	CheckComposerReady  PTYGuardCheck = "composer_ready"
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

// ChiefDeliveryCheckRequest configures the five-gate fail-closed Chief wakeup guard.
// When SessionID or BlockID is omitted, CheckChiefDeliveryGuard resolves the placed
// `rex-bots-chief` block inside the configured bots session without stealing focus.
type ChiefDeliveryCheckRequest struct {
	SessionID     string
	BlockID       string
	ExpectedAgent string        // defaults to "agy"
	MinIdleGrace  time.Duration // optional override; 0 uses BridgeConfig.ChiefIdleGrace (default 2s)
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

// PTYGuardReport aggregates all atomic pre-delivery checks.
type PTYGuardReport struct {
	Passed        bool
	FailedCheck   PTYGuardCheck
	Reason        string
	Checks        []PTYGuardCheckResult
	SessionID     string
	Block         *BlockInfo
	Foreground    *TerminalProcessInfo
	ProgramStatus *ProgramStatusRecord
	ScreenTail    string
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

// Modal / interactive overlay markers that prove the agent TUI is NOT sitting
// at the top-level idle composer (even if OSC 7501 still reports state=idle).
var modalOverlayMarkers = []string{
	"keyboard:",
	"esc go back",
	"switch model",
	"esc to cancel",
	"esc to interrupt",
	"esc to stop",
	"↑/↓ navigate",
	"←/→ effort",
	"allow once",
	"allow always",
	"press enter to confirm",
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

	// Check 3: Not at an interactive shell prompt or modal overlay (process + active screen).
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
	if modalLine, isModal := detectModalOverlayLine(screen); isModal {
		return fail(CheckNotShellPrompt, fmt.Sprintf("agent TUI is showing modal/busy overlay: %q", modalLine))
	}
	report.Checks = append(report.Checks, PTYGuardCheckResult{
		Check:  CheckNotShellPrompt,
		Passed: true,
		Detail: "foreground and screen are not a shell prompt",
	})

	// Check 4: No unsent user draft in the agent composer (supports boxed multi-line drafts).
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

// CheckChiefDeliveryGuard performs all five atomic fail-closed checks required
// before waking the interactive Chief (`agy`) pane:
//  1. block_exists: target Chief terminal block exists and is actively placed.
//  2. expected_agent: foreground process is alive and matches ExpectedAgent (default "agy").
//  3. osc7501_ready: live terminal.program_status primary record matches foreground PID
//     (when reported), has state "idle" or "done", and has been quiescent for >= MinIdleGrace (default 2s).
//  4. composer_ready: screen is neither a shell prompt nor a modal/busy overlay
//     (e.g. Switch Model / Keyboard: / esc to cancel) AND positively locates the framed agy composer.
//  5. no_draft: every line inside the framed composer region is free of unsent single- or multi-line user text.
func (b *Bridge) CheckChiefDeliveryGuard(ctx context.Context, req ChiefDeliveryCheckRequest) (PTYGuardReport, error) {
	expectedAgent := strings.TrimSpace(req.ExpectedAgent)
	if expectedAgent == "" {
		expectedAgent = "agy"
	}
	grace := req.MinIdleGrace
	if grace == 0 {
		grace = b.cfg.ChiefIdleGrace
	}

	report := PTYGuardReport{
		Checks: make([]PTYGuardCheckResult, 0, 5),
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

	// Gate 1: Block exists, is a terminal, and is placed.
	sessionID := strings.TrimSpace(req.SessionID)
	blockID := strings.TrimSpace(req.BlockID)
	var blk BlockInfo
	if sessionID == "" {
		sess, ok, err := b.findBotsSession(ctx)
		if err != nil {
			return fail(CheckBlockExists, fmt.Sprintf("locate bots session failed: %v", err))
		}
		if !ok {
			return fail(CheckBlockExists, fmt.Sprintf("bots session %q not found", b.cfg.BotsSessionLabel))
		}
		sessionID = sess.SessionID
	}
	report.SessionID = sessionID
	if blockID == "" {
		blocks, err := b.listSessionBlocks(ctx, sessionID)
		if err != nil {
			return fail(CheckBlockExists, fmt.Sprintf("list_blocks failed: %v", err))
		}
		found := false
		for _, cand := range blocks {
			if cand.Label == ChiefBlockLabel && cand.Placement == "placed" {
				blk = cand
				blockID = cand.BlockID
				found = true
				break
			}
		}
		if !found {
			return fail(CheckBlockExists, fmt.Sprintf("placed chief block %q not found in session %s", ChiefBlockLabel, sessionID))
		}
	} else {
		var found bool
		var err error
		blk, found, err = b.findBlock(ctx, sessionID, blockID)
		if err != nil {
			return fail(CheckBlockExists, fmt.Sprintf("list_blocks failed: %v", err))
		}
		if !found {
			return fail(CheckBlockExists, fmt.Sprintf("block %s not found in session %s", blockID, sessionID))
		}
	}
	if blk.CreatorName != "" && blk.CreatorName != terminalCreatorName {
		return fail(CheckBlockExists, fmt.Sprintf("block %s is %q, not a terminal", blk.BlockID, blk.CreatorName))
	}
	if blk.Placement != "placed" {
		return fail(CheckBlockExists, fmt.Sprintf("block %s placement is %q (expected placed)", blk.BlockID, blk.Placement))
	}
	blkCopy := blk
	report.Block = &blkCopy
	report.Checks = append(report.Checks, PTYGuardCheckResult{
		Check:  CheckBlockExists,
		Passed: true,
		Detail: fmt.Sprintf("block %s is placed", blk.BlockID),
	})

	// Gate 2: Foreground process is alive and matches ExpectedAgent (and is not a shell).
	procSnap, err := b.inspectTerminalProcess(ctx, sessionID, blk.BlockID)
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
	if isShellProcess(*procSnap.Foreground) || !processMatchesAgent(procSnap, expectedAgent) {
		return fail(CheckExpectedAgent, fmt.Sprintf("foreground process %q (argv0=%q, invoked=%q) does not match expected agent %q",
			procSnap.Foreground.Name, procSnap.Foreground.Argv0, procSnap.Foreground.InvokedPath, expectedAgent))
	}
	report.Checks = append(report.Checks, PTYGuardCheckResult{
		Check:  CheckExpectedAgent,
		Passed: true,
		Detail: fmt.Sprintf("foreground matches %s (pid=%d)", expectedAgent, procSnap.Foreground.PID),
	})

	// Gate 3: Live OSC 7501 program_status must be idle/done for this foreground PID and past idle grace.
	records, err := b.inspectProgramStatus(ctx, sessionID, blk.BlockID)
	if err != nil {
		return fail(CheckOSC7501Ready, fmt.Sprintf("inspect program_status failed: %v", err))
	}
	primary, ok := selectPrimaryProgramStatus(records, expectedAgent)
	if !ok {
		return fail(CheckOSC7501Ready, "no primary OSC 7501 program_status record reported")
	}
	recCopy := primary
	report.ProgramStatus = &recCopy
	if primary.Owner != nil && primary.Owner.PID > 0 && procSnap.Foreground.PID > 0 && primary.Owner.PID != procSnap.Foreground.PID {
		return fail(CheckOSC7501Ready, fmt.Sprintf("stale OSC 7501 record owned by pid %d (foreground pid=%d)",
			primary.Owner.PID, procSnap.Foreground.PID))
	}
	stateLower := strings.ToLower(strings.TrimSpace(primary.State))
	if stateLower != string(OSCStateIdle) && stateLower != string(OSCStateDone) {
		return fail(CheckOSC7501Ready, fmt.Sprintf("chief OSC 7501 state is %q (expected idle or done)", primary.State))
	}
	if grace > 0 {
		updatedAt, parseErr := parseStatusTimestamp(primary.UpdatedAt)
		if parseErr != nil {
			return fail(CheckOSC7501Ready, fmt.Sprintf("missing or invalid OSC 7501 updated_at %q: %v", primary.UpdatedAt, parseErr))
		}
		elapsed := b.cfg.Now().Sub(updatedAt)
		if elapsed < grace {
			return fail(CheckOSC7501Ready, fmt.Sprintf("chief transitioned to %s %.2fs ago (< %s grace)",
				stateLower, elapsed.Seconds(), grace))
		}
	}
	report.Checks = append(report.Checks, PTYGuardCheckResult{
		Check:  CheckOSC7501Ready,
		Passed: true,
		Detail: fmt.Sprintf("OSC 7501 state=%s ready", stateLower),
	})

	// Gate 4: Active screen must not show shell prompt or modal/busy overlay,
	// and must positively locate the framed agy composer box.
	screen, err := b.readActiveScreen(ctx, sessionID, blk.BlockID)
	if err != nil {
		return fail(CheckComposerReady, fmt.Sprintf("read active screen failed: %v", err))
	}
	report.ScreenTail = lastNonEmptyLines(screen, 10)
	if promptLine, isShell := detectShellPromptLine(screen); isShell {
		return fail(CheckComposerReady, fmt.Sprintf("screen appears to show shell prompt: %q", promptLine))
	}
	if modalLine, isModal := detectModalOverlayLine(screen); isModal {
		return fail(CheckComposerReady, fmt.Sprintf("chief TUI is showing modal/busy overlay: %q", modalLine))
	}
	composerLines, hasComposer := locateFramedComposer(screen)
	if !hasComposer {
		return fail(CheckComposerReady, "active framed agy composer not found in bottom screen region")
	}
	report.Checks = append(report.Checks, PTYGuardCheckResult{
		Check:  CheckComposerReady,
		Passed: true,
		Detail: fmt.Sprintf("framed composer located (%d inner line(s))", len(composerLines)),
	})

	// Gate 5: Entire framed composer region must have zero single- or multi-line unsent user draft.
	if draft, hasDraft := detectDraftInComposerLines(composerLines); hasDraft {
		return fail(CheckNoDraft, fmt.Sprintf("unsent draft text detected in chief composer: %q", draft))
	}
	report.Checks = append(report.Checks, PTYGuardCheckResult{
		Check:  CheckNoDraft,
		Passed: true,
		Detail: "chief composer has no unsent draft",
	})

	report.Passed = true
	return report, nil
}

// DeliverToChiefIfIdleWithReport runs the five-gate Chief guard and, only if all
// five checks pass, atomically pastes text and presses Enter in `rex-bots-chief`.
func (b *Bridge) DeliverToChiefIfIdleWithReport(ctx context.Context, text string) (PTYGuardReport, error) {
	if strings.TrimSpace(text) == "" {
		return PTYGuardReport{}, errors.New("rexbridge: chief delivery text must not be empty")
	}
	if b.cfg.DryRun {
		return PTYGuardReport{Passed: true}, nil
	}

	report, err := b.CheckChiefDeliveryGuard(ctx, ChiefDeliveryCheckRequest{
		ExpectedAgent: "agy",
	})
	if err != nil {
		return report, err
	}
	if report.SessionID == "" || report.Block == nil || report.Block.BlockID == "" {
		return report, &PTYGuardError{
			Check:  CheckBlockExists,
			Reason: "resolved chief block has empty session_id or block_id",
			Report: report,
		}
	}

	payload := map[string]any{
		"session_id": report.SessionID,
		"block_id":   report.Block.BlockID,
		"args": map[string]any{
			"parts": []map[string]string{
				{"paste": text},
				{"key": "enter"},
			},
		},
	}
	if _, err := b.callRexAPI(ctx, terminalCreatorName+".input", payload); err != nil {
		return report, fmt.Errorf("rexbridge: deliver chief PTY input: %w", err)
	}
	return report, nil
}

// DeliverToChiefIfIdle delivers text to the placed `rex-bots-chief` pane in the
// bots session only when all five fail-closed Chief readiness gates pass.
// Matches orchestrator.ChiefDeliverer directly: returns (true, "", nil) on
// atomic delivery, (false, reason, nil) when any readiness gate defers delivery
// (Chief busy, modal open, unsent draft, or pane absent) so the inbox item stays
// pending, and (false, "", err) only on unexpected transport/input errors.
func (b *Bridge) DeliverToChiefIfIdle(ctx context.Context, text string) (delivered bool, reason string, err error) {
	_, derr := b.DeliverToChiefIfIdleWithReport(ctx, text)
	if derr == nil {
		return true, "", nil
	}
	var ge *PTYGuardError
	if errors.As(derr, &ge) {
		return false, fmt.Sprintf("[%s] %s", ge.Check, ge.Reason), nil
	}
	return false, "", derr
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

func (b *Bridge) inspectProgramStatus(ctx context.Context, sessionID, blockID string) ([]ProgramStatusRecord, error) {
	raw, err := b.callRexAPI(ctx, terminalCreatorName+".program_status", map[string]any{
		"session_id": sessionID,
		"block_id":   blockID,
		"args":       map[string]any{},
	})
	if err != nil {
		return nil, err
	}
	var res struct {
		Records LuaArray[ProgramStatusRecord] `json:"records"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("decode terminal.program_status: %w", err)
	}
	return []ProgramStatusRecord(res.Records), nil
}

func selectPrimaryProgramStatus(records []ProgramStatusRecord, expectedAgent string) (ProgramStatusRecord, bool) {
	want := strings.ToLower(strings.TrimSpace(expectedAgent))
	var fallback *ProgramStatusRecord
	for i := range records {
		r := records[i]
		if r.ID != "" {
			continue
		}
		app := strings.ToLower(strings.TrimSpace(r.App))
		effApp := strings.ToLower(strings.TrimSpace(r.EffectiveApp))
		ownerName := ""
		if r.Owner != nil {
			ownerName = normalizeProcBase(r.Owner.Name)
		}
		if want == "agy" && (app == "antigravity" || effApp == "antigravity" || ownerName == "agy") {
			return r, true
		}
		if want != "" && (app == want || effApp == want || ownerName == want) {
			return r, true
		}
		if fallback == nil {
			c := r
			fallback = &c
		}
	}
	if fallback != nil {
		return *fallback, true
	}
	return ProgramStatusRecord{}, false
}

func parseStatusTimestamp(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, errors.New("empty timestamp")
	}
	if ts, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return ts, nil
	}
	return time.Parse(time.RFC3339, s)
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

// detectModalOverlayLine scans the bottom 14 non-empty lines for modal dialogs,
// interactive pickers, or active-interrupt status bars that make PTY text
// injection unsafe even if OSC 7501 still reports state=idle.
func detectModalOverlayLine(screen string) (string, bool) {
	lines := nonEmptyLines(screen)
	if len(lines) == 0 {
		return "", false
	}
	start := len(lines) - 14
	if start < 0 {
		start = 0
	}
	for i := len(lines) - 1; i >= start; i-- {
		lower := strings.ToLower(strings.TrimSpace(lines[i]))
		for _, marker := range modalOverlayMarkers {
			if strings.Contains(lower, marker) {
				return strings.TrimSpace(lines[i]), true
			}
		}
	}
	return "", false
}

// isTopComposerRule reports whether line is a pure horizontal rule (`─`/`━`/`═`)
// forming the top border of agy's composer box.
func isTopComposerRule(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}
	ruleCount := 0
	for _, r := range trimmed {
		switch r {
		case '─', '━', '═':
			ruleCount++
		case '┌', '┐', '╭', '╮', '├', '┤', ' ':
			continue
		default:
			return false
		}
	}
	return ruleCount >= 6
}

// isBottomComposerRule reports whether line is the bottom horizontal border of
// agy's composer box (either a pure rule or a rule embedding a short badge such
// as `──────────── ctx 24% ──`).
func isBottomComposerRule(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}
	if isTopComposerRule(trimmed) {
		return true
	}
	// Must begin with horizontal box-drawing glyphs (rules out sliders like `Effort ◂ ●━━━◉───`).
	first, _ := utf8.DecodeRuneInString(trimmed)
	if first != '─' && first != '━' && first != '═' && first != '└' && first != '╰' && first != '├' {
		return false
	}
	ruleCount := 0
	nonSpace := 0
	for _, r := range trimmed {
		if r == ' ' || r == '\t' {
			continue
		}
		nonSpace++
		if r == '─' || r == '━' || r == '═' {
			ruleCount++
		}
	}
	return ruleCount >= 8 && nonSpace > 0 && ruleCount*2 >= nonSpace
}

// locateFramedComposer searches the bottom region of the screen for agy's framed
// composer (`top rule` -> `prompt line starting with > / ❯ / ›` -> optional
// continuation lines -> `bottom rule`). Only the bottom-most rule adjacent to
// the status bar (within the last 3 non-empty lines) is accepted as the composer
// bottom border so older rules/blockquotes in conversation history are never
// mistaken for an active composer.
func locateFramedComposer(screen string) ([]string, bool) {
	lines := nonEmptyLines(screen)
	if len(lines) < 3 {
		return nil, false
	}
	start := len(lines) - 12
	if start < 0 {
		start = 0
	}
	minBot := len(lines) - 3
	if minBot < start+2 {
		minBot = start + 2
	}

	bot := -1
	for i := len(lines) - 1; i >= minBot; i-- {
		if isBottomComposerRule(lines[i]) {
			bot = i
			break
		}
	}
	if bot < 2 {
		return nil, false
	}

	for top := bot - 2; top >= start; top-- {
		if isTopComposerRule(lines[top]) {
			inner := lines[top+1 : bot]
			if len(inner) > 0 && agentComposerPromptRe.MatchString(inner[0]) {
				return inner, true
			}
			return nil, false
		}
		if isBottomComposerRule(lines[top]) {
			return nil, false
		}
	}
	return nil, false
}

// detectDraftInComposerLines checks every line inside a located composer box
// for unsent single- or multi-line user text.
func detectDraftInComposerLines(inner []string) (string, bool) {
	var draftParts []string
	for i, line := range inner {
		if isBoxBorderLine(line) {
			continue
		}
		var body string
		if i == 0 {
			m := agentComposerPromptRe.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			body = strings.TrimSpace(m[1])
		} else {
			body = strings.TrimSpace(line)
			body = strings.TrimLeft(body, "│┃▏▕ ")
		}
		body = strings.TrimRight(body, "│┃▏▕█▌▎ ")
		body = strings.TrimSpace(body)
		if body == "" {
			continue
		}
		if i == 0 && len(inner) == 1 && isPlaceholderHint(body) {
			continue
		}
		draftParts = append(draftParts, body)
	}
	if len(draftParts) == 0 {
		return "", false
	}
	return strings.Join(draftParts, "\n"), true
}

// detectUnsentDraft inspects the bottom composer region of the active screen
// for unsent single- or multi-line user text. When a framed composer is present,
// all lines between its top and bottom borders are scanned; otherwise falls back
// to scanning prompt lines in the bottom 6 non-empty lines.
func detectUnsentDraft(screen string) (string, bool) {
	if inner, ok := locateFramedComposer(screen); ok {
		return detectDraftInComposerLines(inner)
	}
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
