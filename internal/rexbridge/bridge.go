package rexbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	defaultBotsSessionLabel = "bots"
	terminalShellFlavor     = "com.superlogical.terminal.shell"
	defaultChiefIdleGrace   = 2 * time.Second

	WorkspaceWindowLabel = "rex-bots"
	BoardBlockLabel      = "rex-bots-board"
	ChiefBlockLabel      = "rex-bots-chief"
)

// BridgeConfig configures RexBridge CLI integration and safety options.
type BridgeConfig struct {
	RexBinary        string
	AgyBinary        string
	LeafBinary       string
	BotsSessionLabel string
	DryRun           bool
	Runner           CommandRunner
	Observer         *Observer
	Now              func() time.Time
	ChiefIdleGrace   time.Duration
}

// Bridge coordinates Rex session layout actions, Step-in handoffs, Leaf review/plan
// launches, and guarded PTY delivery without disturbing unrelated user sessions.
type Bridge struct {
	cfg BridgeConfig
}

// NewBridge creates a Bridge with defaults for binaries, runner, and session label.
func NewBridge(cfg BridgeConfig) *Bridge {
	if strings.TrimSpace(cfg.RexBinary) == "" {
		cfg.RexBinary = "rex"
	}
	if strings.TrimSpace(cfg.AgyBinary) == "" {
		cfg.AgyBinary = "agy"
	}
	if strings.TrimSpace(cfg.LeafBinary) == "" {
		cfg.LeafBinary = "leaf"
	}
	if strings.TrimSpace(cfg.BotsSessionLabel) == "" {
		cfg.BotsSessionLabel = defaultBotsSessionLabel
	}
	if cfg.Runner == nil {
		cfg.Runner = ExecRunner{}
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	if cfg.ChiefIdleGrace == 0 {
		cfg.ChiefIdleGrace = defaultChiefIdleGrace
	}
	return &Bridge{cfg: cfg}
}

// Observer returns the attached Observer, if configured.
func (b *Bridge) Observer() *Observer {
	return b.cfg.Observer
}

// AnyClientActive reports whether any local or Rex Remote interactive client
// is connected and active within idleThreshold (for Attention Router muting).
func (b *Bridge) AnyClientActive(idleThreshold time.Duration) bool {
	if b.cfg.Observer == nil {
		return false
	}
	return b.cfg.Observer.Tracker().IsAnyClientActive(time.Now().UTC(), idleThreshold)
}

// findBotsSession performs a read-only lookup for the configured bots session
// without creating a new session or altering client focus.
func (b *Bridge) findBotsSession(ctx context.Context) (SessionInfo, bool, error) {
	raw, err := b.callRexAPI(ctx, "session.list", map[string]any{})
	if err != nil {
		return SessionInfo{}, false, fmt.Errorf("rexbridge: list sessions: %w", err)
	}
	var listRes struct {
		Sessions []SessionInfo `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &listRes); err != nil {
		return SessionInfo{}, false, fmt.Errorf("rexbridge: decode session.list: %w", err)
	}
	for _, s := range listRes.Sessions {
		if s.Label == b.cfg.BotsSessionLabel {
			return s, true, nil
		}
	}
	return SessionInfo{}, false, nil
}

// EnsureBotsSession returns the existing `bots` Rex session or creates it
// idempotently without switching client focus away from unrelated sessions.
func (b *Bridge) EnsureBotsSession(ctx context.Context) (SessionInfo, error) {
	if b.cfg.DryRun {
		return SessionInfo{
			SessionID: "dry-run:session:" + b.cfg.BotsSessionLabel,
			Label:     b.cfg.BotsSessionLabel,
		}, nil
	}

	if existing, ok, err := b.findBotsSession(ctx); err != nil {
		return SessionInfo{}, err
	} else if ok {
		return existing, nil
	}

	createRaw, err := b.callRexAPI(ctx, "session.create", map[string]any{
		"label":           b.cfg.BotsSessionLabel,
		"idempotency_key": "rex-bots-ensure-session-" + b.cfg.BotsSessionLabel,
	})
	if err != nil {
		return SessionInfo{}, fmt.Errorf("rexbridge: create %q session: %w", b.cfg.BotsSessionLabel, err)
	}
	var createRes struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(createRaw, &createRes); err != nil {
		return SessionInfo{}, fmt.Errorf("rexbridge: decode session.create: %w", err)
	}
	if createRes.SessionID == "" {
		return SessionInfo{}, errors.New("rexbridge: session.create returned empty session_id")
	}
	return SessionInfo{
		SessionID: createRes.SessionID,
		Label:     b.cfg.BotsSessionLabel,
	}, nil
}

// BotsWorkspaceOptions configures EnsureBotsWorkspace.
type BotsWorkspaceOptions struct {
	Binary    string // rex-bots executable path; defaults to "rex-bots"
	Home      string // optional REX_BOTS_HOME passed via --home
	ChiefHome string // optional working directory for the chief pane
}

// BotsWorkspaceResult describes the ensured `bots` session workspace layout.
type BotsWorkspaceResult struct {
	SessionID         string `json:"session_id"`
	SessionLabel      string `json:"session_label"`
	WindowID          string `json:"window_id,omitempty"`
	BoardBlockID      string `json:"board_block_id,omitempty"`
	ChiefBlockID      string `json:"chief_block_id,omitempty"`
	Created           bool   `json:"created"`
	ClosedEmptyWindow bool   `json:"closed_empty_window,omitempty"`
	DryRun            bool   `json:"dry_run,omitempty"`
}

// EnsureBotsWorkspace idempotently ensures the `bots` Rex session exists and
// contains the two-pane L2 workspace (`rex-bots-board` left 42% running
// `<bin> ui`, `rex-bots-chief` right 58% running `<bin> chief`) without
// stealing focus from unrelated sessions. If the session previously contained
// only a single lone idle `shell` tab, that empty tab is closed once the
// workspace tab is created.
func (b *Bridge) EnsureBotsWorkspace(ctx context.Context, opts BotsWorkspaceOptions) (BotsWorkspaceResult, error) {
	bin := strings.TrimSpace(opts.Binary)
	if bin == "" {
		bin = "rex-bots"
	}
	if containsControlRune(bin) {
		return BotsWorkspaceResult{}, errors.New("rexbridge: workspace binary contains control characters")
	}
	home := strings.TrimSpace(opts.Home)
	if containsControlRune(home) {
		return BotsWorkspaceResult{}, errors.New("rexbridge: workspace home contains control characters")
	}
	chiefHome := strings.TrimSpace(opts.ChiefHome)
	if containsControlRune(chiefHome) {
		return BotsWorkspaceResult{}, errors.New("rexbridge: workspace chief home contains control characters")
	}

	if b.cfg.DryRun {
		return BotsWorkspaceResult{
			SessionID:    "dry-run:session:" + b.cfg.BotsSessionLabel,
			SessionLabel: b.cfg.BotsSessionLabel,
			WindowID:     "dry-run:window:" + WorkspaceWindowLabel,
			BoardBlockID: "dry-run:block:" + BoardBlockLabel,
			ChiefBlockID: "dry-run:block:" + ChiefBlockLabel,
			Created:      true,
			DryRun:       true,
		}, nil
	}

	sess, err := b.EnsureBotsSession(ctx)
	if err != nil {
		return BotsWorkspaceResult{}, err
	}

	blocks, err := b.listSessionBlocks(ctx, sess.SessionID)
	if err != nil {
		return BotsWorkspaceResult{}, fmt.Errorf("rexbridge: list blocks in %q session: %w", sess.Label, err)
	}

	var boardBlock, chiefBlock *BlockInfo
	var placed []BlockInfo
	for i := range blocks {
		blk := blocks[i]
		if blk.Placement != "placed" {
			continue
		}
		placed = append(placed, blk)
		switch blk.Label {
		case BoardBlockLabel:
			if boardBlock == nil {
				c := blk
				boardBlock = &c
			}
		case ChiefBlockLabel:
			if chiefBlock == nil {
				c := blk
				chiefBlock = &c
			}
		}
	}

	if boardBlock != nil && chiefBlock != nil {
		winID := boardBlock.WindowID
		if winID == "" {
			winID = chiefBlock.WindowID
		}
		return BotsWorkspaceResult{
			SessionID:    sess.SessionID,
			SessionLabel: sess.Label,
			WindowID:     winID,
			BoardBlockID: boardBlock.BlockID,
			ChiefBlockID: chiefBlock.BlockID,
			Created:      false,
		}, nil
	}

	// Detect whether the session currently holds only a single lone idle shell
	// tab so we can clean it up after creating the workspace tab.
	emptyShellWindowID := ""
	if len(placed) == 1 {
		sole := placed[0]
		if sole.Label == "shell" && sole.WindowID != "" && (sole.CreatorName == "" || sole.CreatorName == terminalCreatorName) {
			if procSnap, pErr := b.inspectTerminalProcess(ctx, sess.SessionID, sole.BlockID); pErr == nil {
				if procSnap.LastExit != nil || (procSnap.Foreground != nil && isShellProcess(*procSnap.Foreground)) {
					emptyShellWindowID = sole.WindowID
				}
			}
		}
	}

	uiCmd := buildWorkspaceCommand(bin, home, "ui")
	chiefCmd := buildWorkspaceCommand(bin, home, "chief")

	boardOpts := map[string]any{
		"command": uiCmd,
	}
	chiefOpts := map[string]any{
		"command": chiefCmd,
	}
	if chiefHome != "" {
		chiefOpts["cwd"] = chiefHome
	}

	res := BotsWorkspaceResult{
		SessionID:    sess.SessionID,
		SessionLabel: sess.Label,
	}

	switch {
	case boardBlock == nil && chiefBlock == nil:
		// Atomically create a single `rex-bots` window split 42% board / 58% chief with focus=false.
		winRaw, wErr := b.callRexAPI(ctx, "session.new_window", map[string]any{
			"session_id":   sess.SessionID,
			"window_label": WorkspaceWindowLabel,
			"focus":        false,
			"layout": map[string]any{
				"split": map[string]any{
					"direction": "horizontal",
					"ratio":     0.42,
					"before": map[string]any{
						"block": map[string]any{
							"flavor":  terminalShellFlavor,
							"label":   BoardBlockLabel,
							"options": boardOpts,
						},
					},
					"after": map[string]any{
						"block": map[string]any{
							"flavor":  terminalShellFlavor,
							"label":   ChiefBlockLabel,
							"options": chiefOpts,
						},
					},
				},
			},
		})
		if wErr != nil {
			return BotsWorkspaceResult{}, fmt.Errorf("rexbridge: create bots workspace window: %w", wErr)
		}
		var winRes struct {
			WindowID string   `json:"window_id"`
			BlockIDs []string `json:"block_ids"`
		}
		if err := json.Unmarshal(winRaw, &winRes); err != nil {
			return BotsWorkspaceResult{}, fmt.Errorf("rexbridge: decode workspace session.new_window: %w", err)
		}
		res.WindowID = winRes.WindowID
		if len(winRes.BlockIDs) > 0 {
			res.BoardBlockID = winRes.BlockIDs[0]
		}
		if len(winRes.BlockIDs) > 1 {
			res.ChiefBlockID = winRes.BlockIDs[1]
		}
		res.Created = true

	case boardBlock != nil && chiefBlock == nil:
		// Board already exists; split chief pane (58%) to its right with focus=false.
		splitRaw, sErr := b.callRexAPI(ctx, "session.new_split", map[string]any{
			"session_id": sess.SessionID,
			"anchor_id":  boardBlock.BlockID,
			"direction":  "horizontal",
			"side":       "after",
			"ratio":      0.42,
			"focus":      false,
			"layout": map[string]any{
				"block": map[string]any{
					"flavor":  terminalShellFlavor,
					"label":   ChiefBlockLabel,
					"options": chiefOpts,
				},
			},
		})
		if sErr != nil {
			return BotsWorkspaceResult{}, fmt.Errorf("rexbridge: split chief pane: %w", sErr)
		}
		var splitRes struct {
			BlockIDs []string `json:"block_ids"`
		}
		if err := json.Unmarshal(splitRaw, &splitRes); err != nil {
			return BotsWorkspaceResult{}, fmt.Errorf("rexbridge: decode chief session.new_split: %w", err)
		}
		res.WindowID = boardBlock.WindowID
		res.BoardBlockID = boardBlock.BlockID
		if len(splitRes.BlockIDs) > 0 {
			res.ChiefBlockID = splitRes.BlockIDs[0]
		}
		res.Created = true

	case boardBlock == nil && chiefBlock != nil:
		// Chief already exists; split board pane (42%) to its left with focus=false.
		splitRaw, sErr := b.callRexAPI(ctx, "session.new_split", map[string]any{
			"session_id": sess.SessionID,
			"anchor_id":  chiefBlock.BlockID,
			"direction":  "horizontal",
			"side":       "before",
			"ratio":      0.42,
			"focus":      false,
			"layout": map[string]any{
				"block": map[string]any{
					"flavor":  terminalShellFlavor,
					"label":   BoardBlockLabel,
					"options": boardOpts,
				},
			},
		})
		if sErr != nil {
			return BotsWorkspaceResult{}, fmt.Errorf("rexbridge: split board pane: %w", sErr)
		}
		var splitRes struct {
			BlockIDs []string `json:"block_ids"`
		}
		if err := json.Unmarshal(splitRaw, &splitRes); err != nil {
			return BotsWorkspaceResult{}, fmt.Errorf("rexbridge: decode board session.new_split: %w", err)
		}
		res.WindowID = chiefBlock.WindowID
		if len(splitRes.BlockIDs) > 0 {
			res.BoardBlockID = splitRes.BlockIDs[0]
		}
		res.ChiefBlockID = chiefBlock.BlockID
		res.Created = true
	}

	// Best-effort cleanup of the initial lone empty shell window after the new workspace tab is ready.
	if emptyShellWindowID != "" && emptyShellWindowID != res.WindowID {
		if _, cErr := b.callRexAPI(ctx, "session.close_window", map[string]any{
			"session_id": sess.SessionID,
			"window_id":  emptyShellWindowID,
		}); cErr == nil {
			res.ClosedEmptyWindow = true
		}
	}

	return res, nil
}

// FocusBlock focuses blockID within sessionID (making its window active in
// that session). In DryRun mode it validates inputs and returns nil without
// invoking the rex CLI.
func (b *Bridge) FocusBlock(ctx context.Context, sessionID, blockID string) error {
	sid := strings.TrimSpace(sessionID)
	bid := strings.TrimSpace(blockID)
	if err := validateSafeArg("sessionID", sid); err != nil {
		return err
	}
	if err := validateSafeArg("blockID", bid); err != nil {
		return err
	}
	if b.cfg.DryRun {
		return nil
	}
	if _, err := b.callRexAPI(ctx, "session.focus_block", map[string]any{
		"session_id": sid,
		"block_id":   bid,
	}); err != nil {
		return fmt.Errorf("rexbridge: focus block %s in session %s: %w", bid, sid, err)
	}
	return nil
}

func (b *Bridge) listSessionBlocks(ctx context.Context, sessionID string) ([]BlockInfo, error) {
	raw, err := b.callRexAPI(ctx, "session.list_blocks", map[string]any{
		"session_id": sessionID,
	})
	if err != nil {
		return nil, err
	}
	var res struct {
		Blocks []BlockInfo `json:"blocks"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("decode session.list_blocks: %w", err)
	}
	return res.Blocks, nil
}

func buildWorkspaceCommand(bin, home, subcmd string) []string {
	cmd := []string{bin}
	if home != "" {
		cmd = append(cmd, "--home", home)
	}
	cmd = append(cmd, subcmd)
	return cmd
}

// StepInResult reports the Rex window/block opened for human Step-in takeover.
type StepInResult struct {
	SessionID      string
	WindowID       string
	BlockID        string
	ConversationID string
	WorktreePath   string
	Command        []string
	DryRun         bool
}

// StepInAgy opens an interactive `agy --conversation <conversationID>` pane
// inside the `bots` session at worktreePath without stealing focus from any
// other session or active window.
func (b *Bridge) StepInAgy(ctx context.Context, conversationID, worktreePath string) (StepInResult, error) {
	convID := strings.TrimSpace(conversationID)
	if err := validateSafeArg("conversationID", convID); err != nil {
		return StepInResult{}, err
	}
	cmd := []string{b.cfg.AgyBinary, "--conversation", convID}
	return b.StepInCommand(ctx, "agy", convID, worktreePath, cmd)
}

// StepInCommand opens an interactive agent CLI takeover pane inside the `bots`
// session at worktreePath using the provided command argv, without stealing
// focus from any other session or active window.
func (b *Bridge) StepInCommand(ctx context.Context, harnessName, conversationID, worktreePath string, command []string) (StepInResult, error) {
	convID := strings.TrimSpace(conversationID)
	wt := strings.TrimSpace(worktreePath)
	if err := validateSafeArg("conversationID", convID); err != nil {
		return StepInResult{}, err
	}
	if wt == "" || containsControlRune(wt) {
		return StepInResult{}, errors.New("rexbridge: worktreePath must be non-empty and contain no control characters")
	}
	if len(command) == 0 {
		return StepInResult{}, errors.New("rexbridge: step-in command must not be empty")
	}
	cmd := make([]string, len(command))
	for i, arg := range command {
		if containsControlRune(arg) {
			return StepInResult{}, errors.New("rexbridge: step-in command argument contains control characters")
		}
		cmd[i] = arg
	}

	labelPrefix := strings.ToLower(strings.TrimSpace(harnessName))
	if labelPrefix == "" {
		labelPrefix = "agy"
	}

	if b.cfg.DryRun {
		return StepInResult{
			SessionID:      "dry-run:session:" + b.cfg.BotsSessionLabel,
			WindowID:       "dry-run:window:" + shortID(convID),
			BlockID:        "dry-run:block:" + shortID(convID),
			ConversationID: convID,
			WorktreePath:   wt,
			Command:        cmd,
			DryRun:         true,
		}, nil
	}

	sess, err := b.EnsureBotsSession(ctx)
	if err != nil {
		return StepInResult{}, err
	}

	tag := shortID(convID)
	reqBody := map[string]any{
		"session_id":   sess.SessionID,
		"window_label": "step-in-" + tag,
		// Keep focus=false so background Step-in setup never hijacks focus.
		"focus": false,
		"layout": map[string]any{
			"block": map[string]any{
				"flavor": terminalShellFlavor,
				"label":  labelPrefix + "-" + tag,
				"options": map[string]any{
					"cwd":     wt,
					"command": cmd,
					"exit":    map[string]any{"on_completion": false},
				},
			},
		},
	}

	raw, err := b.callRexAPI(ctx, "session.new_window", reqBody)
	if err != nil {
		return StepInResult{}, fmt.Errorf("rexbridge: open step-in window in bots session: %w", err)
	}
	var winRes struct {
		WindowID string   `json:"window_id"`
		BlockIDs []string `json:"block_ids"`
	}
	if err := json.Unmarshal(raw, &winRes); err != nil {
		return StepInResult{}, fmt.Errorf("rexbridge: decode session.new_window: %w", err)
	}
	blockID := ""
	if len(winRes.BlockIDs) > 0 {
		blockID = winRes.BlockIDs[0]
	}

	return StepInResult{
		SessionID:      sess.SessionID,
		WindowID:       winRes.WindowID,
		BlockID:        blockID,
		ConversationID: convID,
		WorktreePath:   wt,
		Command:        cmd,
		DryRun:         false,
	}, nil
}

func (b *Bridge) callRexAPI(ctx context.Context, method string, params any) (json.RawMessage, error) {
	encoded, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("marshal %s args: %w", method, err)
	}
	res, err := b.cfg.Runner.Run(ctx, CommandSpec{
		Name: b.cfg.RexBinary,
		Args: []string{"--autostart=false", "api", "call", method, string(encoded)},
	})
	if err != nil {
		msg := strings.TrimSpace(res.Stderr)
		if msg == "" {
			msg = strings.TrimSpace(res.Stdout)
		}
		if msg != "" {
			return nil, fmt.Errorf("rex api call %s: %w: %s", method, err, msg)
		}
		return nil, fmt.Errorf("rex api call %s: %w", method, err)
	}
	trimmed := strings.TrimSpace(res.Stdout)
	if trimmed == "" {
		return json.RawMessage("{}"), nil
	}
	return json.RawMessage(trimmed), nil
}

func validateSafeArg(name, val string) error {
	if val == "" {
		return fmt.Errorf("rexbridge: %s is required", name)
	}
	if strings.HasPrefix(val, "-") {
		return fmt.Errorf("rexbridge: %s must not start with '-': %q", name, val)
	}
	if containsControlRune(val) || strings.ContainsAny(val, " \t") {
		return fmt.Errorf("rexbridge: %s contains illegal whitespace or control characters", name)
	}
	return nil
}

func shortID(id string) string {
	clean := strings.ReplaceAll(id, "-", "")
	if len(clean) > 8 {
		return clean[:8]
	}
	return clean
}
