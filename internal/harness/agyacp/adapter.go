package agyacp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"rex-bots/internal/harness"
)

const (
	// IdleNudgeEnvKey disables agy's 30-minute background task idle nudge loop.
	IdleNudgeEnvKey   = "AGY_CLI_BACKGROUND_TASK_IDLE_NUDGE_SECONDS"
	IdleNudgeEnvValue = "31536000"

	defaultBinary             = "agy"
	defaultClientName         = "rex-bots"
	defaultClientVersion      = "0.1.0"
	defaultCloseTimeout       = 5 * time.Second
	defaultWaitTimeout        = 3 * time.Second
	defaultReadDrainTimeout   = 350 * time.Millisecond
	defaultFirstEventTimeout  = 90 * time.Second
	defaultIdleTimeout        = 120 * time.Second
	defaultSleepJumpThreshold = 30 * time.Second
	defaultSleepResumeWindow  = 15 * time.Second
	defaultWatchdogTick       = 1 * time.Second
	stderrRingLimit           = 32 * 1024

	maxTokensContinuations  = 1
	maxTokensContinuePrompt = "Continue from where you stopped without repeating previous output."
)

// CommandFactory constructs an *exec.Cmd for launching an ACP subprocess.
// Used primarily in unit tests to inject a mock stdio ACP server.
type CommandFactory func(ctx context.Context, binary string, args []string) *exec.Cmd

// AdapterConfig configures AgyAcpAdapter.
type AdapterConfig struct {
	Binary             string
	ClientName         string
	ClientVersion      string
	CloseTimeout       time.Duration
	WaitTimeout        time.Duration
	ReadDrainTimeout   time.Duration
	FirstEventTimeout  time.Duration
	IdleTimeout        time.Duration
	SleepJumpThreshold time.Duration
	SleepResumeWindow  time.Duration
	WatchdogTick       time.Duration
	NowFunc            func() time.Time
	WallNowFunc        func() time.Time
	CommandFactory     CommandFactory
}

// AgyAcpAdapter implements harness.HarnessAdapter over `agy acp --stdio`.
type AgyAcpAdapter struct {
	cfg AdapterConfig
}

// NewAdapter constructs an AgyAcpAdapter with sane defaults.
func NewAdapter(cfg AdapterConfig) *AgyAcpAdapter {
	if cfg.Binary == "" {
		cfg.Binary = defaultBinary
	}
	if cfg.ClientName == "" {
		cfg.ClientName = defaultClientName
	}
	if cfg.ClientVersion == "" {
		cfg.ClientVersion = defaultClientVersion
	}
	if cfg.CloseTimeout <= 0 {
		cfg.CloseTimeout = defaultCloseTimeout
	}
	if cfg.WaitTimeout <= 0 {
		cfg.WaitTimeout = defaultWaitTimeout
	}
	if cfg.ReadDrainTimeout <= 0 {
		cfg.ReadDrainTimeout = defaultReadDrainTimeout
	}
	if cfg.FirstEventTimeout <= 0 {
		cfg.FirstEventTimeout = defaultFirstEventTimeout
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = defaultIdleTimeout
	}
	if cfg.SleepJumpThreshold <= 0 {
		cfg.SleepJumpThreshold = defaultSleepJumpThreshold
	}
	if cfg.SleepResumeWindow <= 0 {
		cfg.SleepResumeWindow = defaultSleepResumeWindow
	}
	if cfg.WatchdogTick <= 0 {
		cfg.WatchdogTick = defaultWatchdogTick
	}
	if cfg.NowFunc == nil {
		cfg.NowFunc = time.Now
	}
	if cfg.WallNowFunc == nil {
		cfg.WallNowFunc = func() time.Time { return time.Now().Round(0) }
	}
	return &AgyAcpAdapter{cfg: cfg}
}

var _ harness.CapableAdapter = (*AgyAcpAdapter)(nil)

// Name returns the harness identifier.
func (a *AgyAcpAdapter) Name() string {
	return "agy"
}

// Capabilities reports the runtime capabilities of the agy ACP adapter.
func (a *AgyAcpAdapter) Capabilities() harness.HarnessCaps {
	bin := strings.TrimSpace(a.cfg.Binary)
	if bin == "" {
		bin = defaultBinary
	}
	return harness.HarnessCaps{
		SupportsACP:             true,
		SupportsHostPermissions: true,
		SupportsPreToolHooks:    true,
		SupportsResume:          true,
		SupportsSandbox:         true,
		SupportsThoughtLevel:    true,
		SupportsModelSelect:     true,
		BinaryName:              bin,
	}
}

// InteractiveCommand returns the CLI command for human Step-in takeover of an agy session.
func (a *AgyAcpAdapter) InteractiveCommand(sessionID, _ string) []string {
	bin := strings.TrimSpace(a.cfg.Binary)
	if bin == "" {
		bin = defaultBinary
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return []string{bin}
	}
	return []string{bin, "--conversation", sid}
}

// NormalizeModelAndThoughtLevel separates an optional thought-level suffix
// (such as "-low", "-medium", "-high", "-xhigh") from a model ID so that
// session/set_config_option receives a clean base model name and a separate
// thought_level option, per SPIKE_ACP_REPORT.md §2.4.
func NormalizeModelAndThoughtLevel(model, thoughtLevel string) (string, string) {
	m := strings.TrimSpace(model)
	t := strings.TrimSpace(thoughtLevel)
	suffixes := []string{"xhigh", "high", "medium", "low"}
	for _, s := range suffixes {
		tag := "-" + s
		if strings.HasSuffix(m, tag) && len(m) > len(tag) {
			m = strings.TrimSuffix(m, tag)
			if t == "" {
				t = s
			}
			break
		}
	}
	return m, t
}

func buildProcessArgs(spec harness.SessionSpec) []string {
	args := []string{"acp", "--stdio", "--process-per-session"}
	if spec.Sandbox {
		args = append(args, "--sandbox")
	}
	for _, dir := range spec.AdditionalDirectories {
		if strings.TrimSpace(dir) != "" {
			args = append(args, "--add-dir", dir)
		}
	}
	return args
}

func buildProcessEnv(base []string, extra []string) []string {
	merged := make([]string, 0, len(base)+len(extra)+1)
	idx := make(map[string]int, len(base)+len(extra)+1)

	put := func(kv string) {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			return
		}
		if pos, exists := idx[k]; exists {
			merged[pos] = kv
			return
		}
		idx[k] = len(merged)
		merged = append(merged, kv)
	}

	for _, kv := range base {
		put(kv)
	}
	// Always force idle nudge suppression unless explicitly overridden by spec.Env.
	put(IdleNudgeEnvKey + "=" + IdleNudgeEnvValue)
	for _, kv := range extra {
		put(kv)
	}
	return merged
}

// StartSession launches `agy acp --stdio --process-per-session`, executes the
// initialize -> session/new|resume -> set_mode -> set_config_option handshake,
// and returns a live SessionHandle.
func (a *AgyAcpAdapter) StartSession(
	ctx context.Context,
	spec harness.SessionSpec,
	onPerm harness.PermissionHandler,
	onUpdate harness.UpdateHandler,
) (harness.SessionHandle, error) {
	if strings.TrimSpace(spec.CWD) == "" {
		return nil, fmt.Errorf("%w: CWD is required", harness.ErrInvalidSpec)
	}

	args := buildProcessArgs(spec)
	var cmd *exec.Cmd
	if a.cfg.CommandFactory != nil {
		cmd = a.cfg.CommandFactory(context.Background(), a.cfg.Binary, args)
	} else {
		cmd = exec.Command(a.cfg.Binary, args...)
	}
	cmd.Dir = spec.CWD
	cmd.Env = buildProcessEnv(os.Environ(), spec.Env)
	configureProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("agyacp: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("agyacp: stdout pipe: %w", err)
	}
	stderrBuf := newRingBuffer(stderrRingLimit)
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("agyacp: start %q: %w", a.cfg.Binary, err)
	}

	sessionCtx, sessionCancel := context.WithCancel(context.Background())
	s := &agySession{
		adapter:         a,
		cmd:             cmd,
		stdin:           stdin,
		stdout:          stdout,
		stderr:          stderrBuf,
		onPerm:          onPerm,
		onUpdate:        onUpdate,
		sessionCtx:      sessionCtx,
		sessionCancel:   sessionCancel,
		waitDone:        make(chan struct{}),
		activeToolCalls: make(map[string]struct{}),
	}
	s.updates = newUpdateQueue(onUpdate, s.isTurnEpochActive)

	go func() {
		defer close(s.waitDone)
		s.waitErr = cmd.Wait()
	}()

	s.rpc = newRPCConn(stdout, stdin, s.handleServerRequest, s.handleNotification)

	if err := s.handshake(ctx, spec); err != nil {
		_ = s.Close(context.Background())
		return nil, s.annotateErr(err)
	}

	return s, nil
}

type agySession struct {
	adapter       *AgyAcpAdapter
	cmd           *exec.Cmd
	stdin         io.WriteCloser
	stdout        io.Closer
	stderr        *ringBuffer
	rpc           *rpcConn
	onPerm        harness.PermissionHandler
	onUpdate      harness.UpdateHandler
	sessionCtx    context.Context
	sessionCancel context.CancelFunc
	updates       *updateQueue

	sessionID string
	agentCaps json.RawMessage

	promptMu    sync.Mutex
	prompting   bool
	turnTextMu  sync.Mutex
	turnTextBuf strings.Builder

	// Turn-epoch fence and watchdog state (all guarded by turnMu).
	turnMu           sync.Mutex
	turnEpoch        uint64
	turnActive       bool
	activeToolCalls  map[string]struct{}
	pendingPermCount int
	turnWatchdog     *streamWatchdog

	permWG sync.WaitGroup

	closeOnce sync.Once
	closedMu  sync.RWMutex
	closed    bool

	waitDone chan struct{}
	waitErr  error
}

type initializeParams struct {
	ProtocolVersion    int            `json:"protocolVersion"`
	ClientCapabilities map[string]any `json:"clientCapabilities"`
	ClientInfo         struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"clientInfo"`
}

type initializeResult struct {
	ProtocolVersion   int             `json:"protocolVersion"`
	AgentCapabilities json.RawMessage `json:"agentCapabilities"`
}

type antigravitySystemPromptMeta struct {
	Append string `json:"append,omitempty"`
}

type antigravityMeta struct {
	SystemPrompt *antigravitySystemPromptMeta `json:"systemPrompt,omitempty"`
}

type sessionMeta struct {
	Antigravity *antigravityMeta `json:"antigravity,omitempty"`
}

type sessionNewParams struct {
	CWD                   string                  `json:"cwd"`
	MCPServers            []harness.MCPServerSpec `json:"mcpServers"`
	AdditionalDirectories []string                `json:"additionalDirectories,omitempty"`
	Meta                  *sessionMeta            `json:"_meta,omitempty"`
}

type sessionResumeParams struct {
	SessionID             string                  `json:"sessionId"`
	CWD                   string                  `json:"cwd"`
	MCPServers            []harness.MCPServerSpec `json:"mcpServers"`
	AdditionalDirectories []string                `json:"additionalDirectories,omitempty"`
	Meta                  *sessionMeta            `json:"_meta,omitempty"`
}

type sessionStartResult struct {
	SessionID string `json:"sessionId"`
}

type setModeParams struct {
	SessionID string `json:"sessionId"`
	ModeID    string `json:"modeId"`
}

type setConfigOptionParams struct {
	SessionID string `json:"sessionId"`
	ConfigID  string `json:"configId"`
	Value     string `json:"value"`
}

type promptContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type sessionPromptParams struct {
	SessionID string               `json:"sessionId"`
	Prompt    []promptContentBlock `json:"prompt"`
}

type sessionIDParams struct {
	SessionID string `json:"sessionId"`
}

func (s *agySession) handshake(ctx context.Context, spec harness.SessionSpec) error {
	// 1. initialize
	var initReq initializeParams
	initReq.ProtocolVersion = 1
	initReq.ClientCapabilities = map[string]any{}
	initReq.ClientInfo.Name = s.adapter.cfg.ClientName
	initReq.ClientInfo.Version = s.adapter.cfg.ClientVersion

	var initRes initializeResult
	if err := s.rpc.Call(ctx, "initialize", initReq, &initRes); err != nil {
		return fmt.Errorf("agyacp: initialize: %w", err)
	}
	s.agentCaps = cloneRaw(initRes.AgentCapabilities)

	// 2. session/new or session/resume
	mcpServers := spec.MCPServers
	if mcpServers == nil {
		mcpServers = []harness.MCPServerSpec{}
	}
	var meta *sessionMeta
	if spec.SystemAppend != "" {
		meta = &sessionMeta{
			Antigravity: &antigravityMeta{
				SystemPrompt: &antigravitySystemPromptMeta{
					Append: spec.SystemAppend,
				},
			},
		}
	}

	var startRes sessionStartResult
	if spec.ResumeSessionID != "" {
		req := sessionResumeParams{
			SessionID:             spec.ResumeSessionID,
			CWD:                   spec.CWD,
			MCPServers:            mcpServers,
			AdditionalDirectories: spec.AdditionalDirectories,
			Meta:                  meta,
		}
		if err := s.rpc.Call(ctx, "session/resume", req, &startRes); err != nil {
			return fmt.Errorf("agyacp: session/resume: %w", err)
		}
		if startRes.SessionID != "" {
			s.sessionID = startRes.SessionID
		} else {
			s.sessionID = spec.ResumeSessionID
		}
	} else {
		req := sessionNewParams{
			CWD:                   spec.CWD,
			MCPServers:            mcpServers,
			AdditionalDirectories: spec.AdditionalDirectories,
			Meta:                  meta,
		}
		if err := s.rpc.Call(ctx, "session/new", req, &startRes); err != nil {
			return fmt.Errorf("agyacp: session/new: %w", err)
		}
		if startRes.SessionID == "" {
			return errors.New("agyacp: session/new returned empty sessionId")
		}
		s.sessionID = startRes.SessionID
	}

	// 3. session/set_mode (if requested)
	if mode := strings.TrimSpace(spec.Mode); mode != "" {
		if err := s.rpc.Call(ctx, "session/set_mode", setModeParams{
			SessionID: s.sessionID,
			ModeID:    mode,
		}, nil); err != nil {
			return fmt.Errorf("agyacp: session/set_mode(%s): %w", mode, err)
		}
	}

	// 4. session/set_config_option for model and thought_level separately.
	model, thoughtLevel := NormalizeModelAndThoughtLevel(spec.Model, spec.ThoughtLevel)
	if model != "" {
		if err := s.rpc.Call(ctx, "session/set_config_option", setConfigOptionParams{
			SessionID: s.sessionID,
			ConfigID:  "model",
			Value:     model,
		}, nil); err != nil {
			return fmt.Errorf("agyacp: session/set_config_option(model=%s): %w", model, err)
		}
	}
	if thoughtLevel != "" {
		if err := s.rpc.Call(ctx, "session/set_config_option", setConfigOptionParams{
			SessionID: s.sessionID,
			ConfigID:  "thought_level",
			Value:     thoughtLevel,
		}, nil); err != nil {
			return fmt.Errorf("agyacp: session/set_config_option(thought_level=%s): %w", thoughtLevel, err)
		}
	}

	return nil
}

func (s *agySession) SessionID() string {
	return s.sessionID
}

func (s *agySession) isClosed() bool {
	s.closedMu.RLock()
	defer s.closedMu.RUnlock()
	return s.closed
}

func (s *agySession) Prompt(ctx context.Context, text string) (harness.TurnResult, error) {
	if s.isClosed() {
		return harness.TurnResult{}, harness.ErrSessionClosed
	}

	s.promptMu.Lock()
	if s.prompting {
		s.promptMu.Unlock()
		return harness.TurnResult{}, harness.ErrPromptInProgress
	}
	s.prompting = true
	s.promptMu.Unlock()

	defer func() {
		s.promptMu.Lock()
		s.prompting = false
		s.promptMu.Unlock()
	}()

	s.turnTextMu.Lock()
	s.turnTextBuf.Reset()
	s.turnTextMu.Unlock()

	res, err := s.promptOnce(ctx, text)
	if err != nil {
		return harness.TurnResult{}, err
	}

	s.turnTextMu.Lock()
	combinedText := s.turnTextBuf.String()
	s.turnTextMu.Unlock()
	totalUsage := res.Usage

	// Auto-continue at most once within the same turn if the model hit max_tokens.
	continuations := 0
	for continuations < maxTokensContinuations && isMaxTokensStopReason(res.StopReason) {
		if ctx.Err() != nil || s.isClosed() {
			break
		}
		continuations++

		s.turnTextMu.Lock()
		s.turnTextBuf.Reset()
		s.turnTextMu.Unlock()

		contRes, contErr := s.promptOnce(ctx, maxTokensContinuePrompt)
		if contErr != nil {
			return harness.TurnResult{}, contErr
		}

		s.turnTextMu.Lock()
		contText := s.turnTextBuf.String()
		s.turnTextMu.Unlock()

		combinedText += contText
		totalUsage = addUsage(totalUsage, contRes.Usage)
		res = contRes
	}

	res.OutputText = combinedText
	res.Usage = totalUsage
	if continuations > 0 {
		res.ContinuedFromMaxTokens = true
		res.ContinuationCount = continuations
	}
	return res, nil
}

func (s *agySession) beginTurnEpoch(wd *streamWatchdog) uint64 {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	s.turnEpoch++
	s.turnActive = true
	s.activeToolCalls = make(map[string]struct{})
	s.turnWatchdog = wd
	return s.turnEpoch
}

func (s *agySession) endTurnEpoch(epoch uint64) {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	if s.turnActive && s.turnEpoch == epoch {
		s.turnActive = false
		s.turnEpoch++
		s.activeToolCalls = make(map[string]struct{})
		s.turnWatchdog = nil
	}
}

// fenceTurnEpoch forcefully closes and increments the active turn epoch so any
// late-arriving notifications from the cancelled or force-released turn are
// deterministically dropped.
func (s *agySession) fenceTurnEpoch() {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	if s.turnActive {
		s.turnActive = false
		s.turnEpoch++
		s.activeToolCalls = make(map[string]struct{})
		s.turnWatchdog = nil
	}
}

func (s *agySession) isTurnEpochActive(epoch uint64) bool {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	return s.turnActive && s.turnEpoch == epoch
}

func (s *agySession) promptOnce(ctx context.Context, text string) (harness.TurnResult, error) {
	req := sessionPromptParams{
		SessionID: s.sessionID,
		Prompt: []promptContentBlock{
			{Type: "text", Text: text},
		},
	}

	callCtx, callCancel := context.WithCancel(ctx)
	defer callCancel()

	wd := newStreamWatchdog(s.adapter.cfg, func() bool {
		s.turnMu.Lock()
		defer s.turnMu.Unlock()
		return len(s.activeToolCalls) > 0 || s.pendingPermCount > 0
	}, func() {
		// Fence epoch before cancelling RPC so no late notifications slip through.
		s.fenceTurnEpoch()
		callCancel()
	})

	epoch := s.beginTurnEpoch(wd)
	defer func() {
		wd.Stop()
		s.endTurnEpoch(epoch)
	}()
	wd.Start()

	var rawRes json.RawMessage
	callErr := s.rpc.Call(callCtx, "session/prompt", req, &rawRes)
	wd.Stop()

	if callErr != nil {
		// Force-release the turn epoch immediately on any error/timeout/cancellation.
		s.fenceTurnEpoch()

		// Distinguish watchdog stream timeout from caller ctx.Done() cancellation.
		if wdErr := wd.TriggeredErr(); wdErr != nil {
			if !s.isClosed() {
				_ = s.Cancel(context.Background())
			}
			return harness.TurnResult{}, s.annotateErr(wdErr)
		}

		if ctx.Err() != nil {
			if !s.isClosed() {
				// Best-effort cancellation notification when caller context cancels mid-turn.
				_ = s.Cancel(context.Background())
			}
			kind := harness.Cancelled
			phase := "caller_cancel"
			msg := "prompt cancelled by caller context"
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				kind = harness.StreamTimeout
				phase = "caller_deadline"
				msg = "prompt exceeded caller context deadline"
			}
			return harness.TurnResult{}, s.annotateErr(&harness.HarnessError{
				Kind:      kind,
				Phase:     phase,
				Message:   msg,
				Retryable: kind == harness.StreamTimeout,
				Err:       fmt.Errorf("agyacp: session/prompt: %w", callErr),
			})
		}

		return harness.TurnResult{}, s.annotateErr(fmt.Errorf("agyacp: session/prompt: %w", callErr))
	}

	// Ensure all session/update notifications queued before prompt completion have been delivered.
	s.updates.Flush(ctx, s.sessionCtx)

	return parseTurnResult(s.sessionID, rawRes)
}

func isMaxTokensStopReason(stopReason string) bool {
	switch strings.ToLower(strings.TrimSpace(stopReason)) {
	case "max_tokens", "max_output_tokens", "length":
		return true
	default:
		return false
	}
}

func addUsage(a, b harness.Usage) harness.Usage {
	return harness.Usage{
		InputTokens:       a.InputTokens + b.InputTokens,
		CachedReadTokens:  a.CachedReadTokens + b.CachedReadTokens,
		CachedWriteTokens: a.CachedWriteTokens + b.CachedWriteTokens,
		OutputTokens:      a.OutputTokens + b.OutputTokens,
		ThoughtTokens:     a.ThoughtTokens + b.ThoughtTokens,
		TotalTokens:       a.TotalTokens + b.TotalTokens,
	}
}

func parseTurnResult(sessionID string, raw json.RawMessage) (harness.TurnResult, error) {
	var wire struct {
		StopReason string         `json:"stopReason"`
		Usage      *harness.Usage `json:"usage"`
		Meta       *struct {
			Antigravity *struct {
				TurnUsage *harness.Usage `json:"turnUsage"`
			} `json:"antigravity"`
		} `json:"_meta"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &wire); err != nil {
			return harness.TurnResult{}, fmt.Errorf("agyacp: decode session/prompt result: %w", err)
		}
	}

	var usage harness.Usage
	if wire.Usage != nil {
		usage = *wire.Usage
	} else if wire.Meta != nil && wire.Meta.Antigravity != nil && wire.Meta.Antigravity.TurnUsage != nil {
		usage = *wire.Meta.Antigravity.TurnUsage
	}

	return harness.TurnResult{
		SessionID:  sessionID,
		StopReason: wire.StopReason,
		Usage:      usage,
		Raw:        cloneRaw(raw),
	}, nil
}

func (s *agySession) Cancel(ctx context.Context) error {
	if s.isClosed() {
		return harness.ErrSessionClosed
	}
	// Fence the current turn epoch immediately so late notifications arriving
	// after Cancel / Step-in / Rework are deterministically dropped.
	s.fenceTurnEpoch()
	if s.sessionID == "" {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	return s.rpc.Notify("session/cancel", sessionIDParams{SessionID: s.sessionID})
}

func (s *agySession) Close(ctx context.Context) error {
	var closeErr error
	s.closeOnce.Do(func() {
		s.closedMu.Lock()
		s.closed = true
		s.closedMu.Unlock()

		// Fence any active turn epoch immediately so late notifications cannot leak during shutdown.
		s.fenceTurnEpoch()

		// Step 1: Cancel any pending permission handlers first so they reply
		// {"outcome":{"outcome":"cancelled"}} immediately instead of stalling session/close
		// (for example when a user triggers Step-in while a worker awaits approval).
		s.sessionCancel()
		permDone := make(chan struct{})
		go func() {
			s.permWG.Wait()
			close(permDone)
		}()
		select {
		case <-permDone:
		case <-time.After(500 * time.Millisecond):
		}

		// Step 2: Ask agy acp to explicitly release the session (safe for Step-in).
		if s.sessionID != "" && s.rpc != nil {
			if ctx == nil {
				ctx = context.Background()
			}
			cctx, cancel := context.WithTimeout(ctx, s.adapter.cfg.CloseTimeout)
			if err := s.rpc.Call(cctx, "session/close", sessionIDParams{SessionID: s.sessionID}, nil); err != nil {
				// Do not fail cleanup if subprocess already exited.
				if !errors.Is(err, io.EOF) {
					closeErr = fmt.Errorf("agyacp: session/close: %w", err)
				}
			}
			cancel()
			// Stop accepting new RPC requests and fail any remaining waiters.
			s.rpc.close(harness.ErrSessionClosed)
		}

		// Step 3: Close stdin to signal EOF to subprocess, wait briefly, then kill
		// the full process group (-pgid) if stuck.
		if s.stdin != nil {
			_ = s.stdin.Close()
		}
		select {
		case <-s.waitDone:
		case <-time.After(s.adapter.cfg.WaitTimeout):
			terminateProcessGroup(s.cmd)
			select {
			case <-s.waitDone:
			case <-time.After(s.adapter.cfg.ReadDrainTimeout):
			}
		}

		// Step 4: Bounded reader drain so grandchild processes inheriting stdout fd
		// can never hang Close(). If drain times out, terminate the full process
		// group (-pgid) and close stdout to unblock readLoop.
		if s.rpc != nil {
			if !s.rpc.waitReadDoneTimeout(s.adapter.cfg.ReadDrainTimeout) {
				terminateProcessGroup(s.cmd)
				if s.stdout != nil {
					_ = s.stdout.Close()
				}
				_ = s.rpc.waitReadDoneTimeout(100 * time.Millisecond)
			}
		}
		select {
		case <-permDone:
		case <-time.After(250 * time.Millisecond):
		}
		if s.updates != nil {
			s.updates.Close()
		}
	})
	return closeErr
}

func (s *agySession) handleServerRequest(rawID json.RawMessage, method string, params json.RawMessage) {
	switch method {
	case "session/request_permission":
		s.permWG.Add(1)
		go func() {
			defer s.permWG.Done()
			s.handlePermissionRequest(rawID, params)
		}()
	default:
		_ = s.rpc.Respond(rawID, nil, &RPCError{
			Code:    -32601,
			Message: "unsupported host request: " + method,
		})
	}
}

type permissionResponse struct {
	Outcome permissionOutcome `json:"outcome"`
}

type permissionOutcome struct {
	Outcome  string `json:"outcome"`
	OptionID string `json:"optionId,omitempty"`
}

func (s *agySession) handlePermissionRequest(rawID json.RawMessage, params json.RawMessage) {
	s.turnMu.Lock()
	s.pendingPermCount++
	wd := s.turnWatchdog
	s.turnMu.Unlock()
	if wd != nil {
		wd.RecordEvent()
	}
	defer func() {
		s.turnMu.Lock()
		if s.pendingPermCount > 0 {
			s.pendingPermCount--
		}
		wdAfter := s.turnWatchdog
		s.turnMu.Unlock()
		if wdAfter != nil {
			wdAfter.RecordEvent()
		}
	}()

	req, err := parsePermissionRequest(rawID, s.sessionID, params)
	if err != nil {
		_ = s.rpc.Respond(rawID, permissionResponse{
			Outcome: permissionOutcome{Outcome: "cancelled"},
		}, nil)
		return
	}

	if s.onPerm == nil {
		// Fail closed when no permission handler is registered.
		_ = s.rpc.Respond(rawID, permissionResponse{
			Outcome: permissionOutcome{Outcome: "cancelled"},
		}, nil)
		return
	}

	optionID, permErr := s.onPerm(s.sessionCtx, req)
	if permErr != nil || strings.TrimSpace(optionID) == "" {
		_ = s.rpc.Respond(rawID, permissionResponse{
			Outcome: permissionOutcome{Outcome: "cancelled"},
		}, nil)
		return
	}

	_ = s.rpc.Respond(rawID, permissionResponse{
		Outcome: permissionOutcome{
			Outcome:  "selected",
			OptionID: optionID,
		},
	}, nil)
}

func parsePermissionRequest(rawID json.RawMessage, defaultSessionID string, params json.RawMessage) (harness.PermissionRequest, error) {
	var wire struct {
		SessionID string                     `json:"sessionId"`
		ToolCall  json.RawMessage            `json:"toolCall"`
		Options   []harness.PermissionOption `json:"options"`
		Meta      *struct {
			Antigravity *struct {
				AutoReview json.RawMessage `json:"autoReview"`
			} `json:"antigravity"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(params, &wire); err != nil {
		return harness.PermissionRequest{}, err
	}

	tc, tcAutoReview := parseToolCall(wire.ToolCall)

	autoReview := cloneRaw(tcAutoReview)
	if wire.Meta != nil && wire.Meta.Antigravity != nil && len(bytes.TrimSpace(wire.Meta.Antigravity.AutoReview)) > 0 {
		autoReview = cloneRaw(wire.Meta.Antigravity.AutoReview)
	}

	sid := wire.SessionID
	if sid == "" {
		sid = defaultSessionID
	}

	return harness.PermissionRequest{
		RPCRequestID: cloneRaw(rawID),
		SessionID:    sid,
		ToolCall:     tc,
		Options:      wire.Options,
		AutoReview:   autoReview,
		RawParams:    cloneRaw(params),
	}, nil
}

func parseToolCall(raw json.RawMessage) (harness.ToolCallInfo, json.RawMessage) {
	var wire struct {
		ToolCallID string          `json:"toolCallId"`
		Name       string          `json:"name"`
		Title      string          `json:"title"`
		Kind       string          `json:"kind"`
		Status     string          `json:"status"`
		Args       json.RawMessage `json:"args"`
		RawInput   json.RawMessage `json:"rawInput"`
		Meta       *struct {
			Antigravity *struct {
				AutoReview json.RawMessage `json:"autoReview"`
			} `json:"antigravity"`
		} `json:"_meta"`
	}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &wire)
	}

	var autoReview json.RawMessage
	if wire.Meta != nil && wire.Meta.Antigravity != nil {
		autoReview = cloneRaw(wire.Meta.Antigravity.AutoReview)
	}

	return harness.ToolCallInfo{
		ToolCallID: wire.ToolCallID,
		Name:       wire.Name,
		Title:      wire.Title,
		Kind:       wire.Kind,
		Status:     wire.Status,
		Args:       cloneRaw(wire.Args),
		RawInput:   cloneRaw(wire.RawInput),
		Raw:        cloneRaw(raw),
	}, autoReview
}

func (s *agySession) handleNotification(method string, params json.RawMessage) {
	if method != "session/update" {
		return
	}
	ev, ok := parseSessionUpdate(s.sessionID, params)
	if !ok {
		return
	}

	s.turnMu.Lock()
	if !s.turnActive {
		s.turnMu.Unlock()
		return
	}
	epoch := s.turnEpoch
	wd := s.turnWatchdog
	if (ev.Type == "tool_call" || ev.Type == "tool_call_update") && ev.ToolCall != nil {
		tcID := strings.TrimSpace(ev.ToolCall.ToolCallID)
		if tcID == "" {
			tcID = strings.TrimSpace(ev.ToolCall.Name)
		}
		if tcID != "" {
			if isTerminalToolStatus(ev.ToolCall.Status) {
				delete(s.activeToolCalls, tcID)
			} else {
				if s.activeToolCalls == nil {
					s.activeToolCalls = make(map[string]struct{})
				}
				s.activeToolCalls[tcID] = struct{}{}
			}
		}
	}
	s.turnMu.Unlock()

	if wd != nil {
		wd.RecordEvent()
	}

	if ev.Type == "agent_message_chunk" && ev.Text != "" {
		s.turnTextMu.Lock()
		s.turnTextBuf.WriteString(ev.Text)
		s.turnTextMu.Unlock()
	}
	s.updates.Push(ev, epoch)
}

func isTerminalToolStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "complete", "done", "failed", "error", "cancelled", "canceled", "rejected", "denied":
		return true
	default:
		return false
	}
}

func parseSessionUpdate(defaultSessionID string, params json.RawMessage) (harness.SessionUpdate, bool) {
	var wire struct {
		SessionID string          `json:"sessionId"`
		Update    json.RawMessage `json:"update"`
	}
	if err := json.Unmarshal(params, &wire); err != nil {
		return harness.SessionUpdate{}, false
	}

	var head struct {
		SessionUpdate string          `json:"sessionUpdate"`
		Content       json.RawMessage `json:"content"`
		Text          string          `json:"text"`
		Usage         *harness.Usage  `json:"usage"`
	}
	if len(wire.Update) > 0 {
		_ = json.Unmarshal(wire.Update, &head)
	}

	sid := wire.SessionID
	if sid == "" {
		sid = defaultSessionID
	}

	ev := harness.SessionUpdate{
		SessionID: sid,
		Type:      head.SessionUpdate,
		Raw:       cloneRaw(wire.Update),
	}
	if len(ev.Raw) == 0 {
		ev.Raw = cloneRaw(params)
	}

	switch head.SessionUpdate {
	case "agent_message_chunk":
		ev.Text = extractContentText(head.Content)
		if ev.Text == "" {
			ev.Text = head.Text
		}
	case "tool_call", "tool_call_update":
		tc, _ := parseToolCall(wire.Update)
		ev.ToolCall = &tc
	case "usage_update":
		if head.Usage != nil {
			u := *head.Usage
			ev.Usage = &u
		} else {
			var direct harness.Usage
			if err := json.Unmarshal(wire.Update, &direct); err == nil {
				if direct.TotalTokens > 0 || direct.InputTokens > 0 || direct.OutputTokens > 0 {
					ev.Usage = &direct
				}
			}
		}
	}

	return ev, true
}

func extractContentText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	switch trimmed[0] {
	case '{':
		var block struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(trimmed, &block); err == nil {
			return block.Text
		}
	case '[':
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(trimmed, &blocks); err == nil {
			var sb strings.Builder
			for _, b := range blocks {
				if b.Text != "" {
					sb.WriteString(b.Text)
				}
			}
			return sb.String()
		}
	case '"':
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return s
		}
	}
	return ""
}

func (s *agySession) annotateErr(err error) error {
	if err == nil {
		return nil
	}
	stderr := strings.TrimSpace(s.stderr.String())
	classified := harness.ClassifyError(err, stderr)
	if stderr == "" {
		return classified
	}
	if strings.Contains(classified.Error(), stderr) {
		return classified
	}
	return &harness.HarnessError{
		Kind:      classified.Kind,
		Phase:     classified.Phase,
		Message:   fmt.Sprintf("%s (stderr: %s)", classified.Message, stderr),
		Retryable: classified.Retryable,
		Err:       classified.Err,
	}
}

// streamWatchdog monitors an active ACP turn across three phases:
//  1. first_event: bounded wait until the first stream event arrives.
//  2. idle: bounded inter-event idle timeout after streaming has begun.
//  3. sleep_resume: detects wall-clock jumps indicating host sleep/wake and
//     enforces a bounded resume window for stream activity.
//
// While isPaused() returns true (active tool call or pending permission),
// timers are paused and reset upon resumption so legitimate long-running
// commands or human approval waits are never falsely killed.
type streamWatchdog struct {
	firstEventTimeout  time.Duration
	idleTimeout        time.Duration
	sleepJumpThreshold time.Duration
	sleepResumeWindow  time.Duration
	tickInterval       time.Duration
	nowFn              func() time.Time
	wallNowFn          func() time.Time
	isPaused           func() bool
	onTrigger          func()

	mu                  sync.Mutex
	startedAt           time.Time
	lastEventAt         time.Time
	lastWallAt          time.Time
	hasEvent            bool
	wasPaused           bool
	sleepResumeArmed    bool
	sleepResumeDeadline time.Time
	triggeredErr        *harness.HarnessError

	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}
}

func newStreamWatchdog(cfg AdapterConfig, isPaused func() bool, onTrigger func()) *streamWatchdog {
	nowFn := cfg.NowFunc
	if nowFn == nil {
		nowFn = time.Now
	}
	wallNowFn := cfg.WallNowFunc
	if wallNowFn == nil {
		wallNowFn = func() time.Time { return time.Now().Round(0) }
	}
	now := nowFn()
	wallNow := wallNowFn()
	return &streamWatchdog{
		firstEventTimeout:  cfg.FirstEventTimeout,
		idleTimeout:        cfg.IdleTimeout,
		sleepJumpThreshold: cfg.SleepJumpThreshold,
		sleepResumeWindow:  cfg.SleepResumeWindow,
		tickInterval:       cfg.WatchdogTick,
		nowFn:              nowFn,
		wallNowFn:          wallNowFn,
		isPaused:           isPaused,
		onTrigger:          onTrigger,
		startedAt:          now,
		lastEventAt:        now,
		lastWallAt:         wallNow,
		stopCh:             make(chan struct{}),
		doneCh:             make(chan struct{}),
	}
}

func (w *streamWatchdog) Start() {
	go w.loop()
}

func (w *streamWatchdog) Stop() {
	w.stopOnce.Do(func() {
		close(w.stopCh)
	})
	<-w.doneCh
}

func (w *streamWatchdog) RecordEvent() {
	now := w.nowFn()
	wallNow := w.wallNowFn()
	w.mu.Lock()
	w.hasEvent = true
	w.lastEventAt = now
	w.lastWallAt = wallNow
	w.sleepResumeArmed = false
	w.sleepResumeDeadline = time.Time{}
	w.mu.Unlock()
}

func (w *streamWatchdog) TriggeredErr() *harness.HarnessError {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.triggeredErr
}

func (w *streamWatchdog) loop() {
	defer close(w.doneCh)
	tick := w.tickInterval
	if tick <= 0 {
		tick = defaultWatchdogTick
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()

	for {
		select {
		case <-w.stopCh:
			return
		case <-ticker.C:
			if w.checkOnce() {
				return
			}
		}
	}
}

func (w *streamWatchdog) checkOnce() bool {
	paused := w.isPaused != nil && w.isPaused()
	now := w.nowFn()
	wallNow := w.wallNowFn()

	w.mu.Lock()
	if w.triggeredErr != nil {
		w.mu.Unlock()
		return true
	}

	if paused {
		w.wasPaused = true
		w.lastWallAt = wallNow
		w.sleepResumeArmed = false
		w.sleepResumeDeadline = time.Time{}
		w.mu.Unlock()
		return false
	}

	if w.wasPaused {
		// Transitioned from paused -> active: give a fresh idle window.
		w.wasPaused = false
		w.hasEvent = true
		w.lastEventAt = now
		w.lastWallAt = wallNow
		w.sleepResumeArmed = false
		w.sleepResumeDeadline = time.Time{}
		w.mu.Unlock()
		return false
	}

	// Phase 3: Sleep/wake resume guard.
	if w.sleepJumpThreshold > 0 && w.sleepResumeWindow > 0 {
		wallDelta := wallNow.Sub(w.lastWallAt)
		if wallDelta >= w.sleepJumpThreshold && !w.sleepResumeArmed {
			w.sleepResumeArmed = true
			w.sleepResumeDeadline = now.Add(w.sleepResumeWindow)
		}
		w.lastWallAt = wallNow
		if w.sleepResumeArmed && !now.Before(w.sleepResumeDeadline) {
			w.triggeredErr = &harness.HarnessError{
				Kind:      harness.StreamTimeout,
				Phase:     "sleep_resume",
				Message:   fmt.Sprintf("stream did not resume within %s after host sleep/wake", w.sleepResumeWindow),
				Retryable: true,
				Err:       context.DeadlineExceeded,
			}
			w.mu.Unlock()
			if w.onTrigger != nil {
				w.onTrigger()
			}
			return true
		}
	} else {
		w.lastWallAt = wallNow
	}

	// Phase 1: First-event timeout.
	if !w.hasEvent {
		if w.firstEventTimeout > 0 && now.Sub(w.startedAt) >= w.firstEventTimeout {
			w.triggeredErr = &harness.HarnessError{
				Kind:      harness.StreamTimeout,
				Phase:     "first_event",
				Message:   fmt.Sprintf("no first stream event received within %s", w.firstEventTimeout),
				Retryable: true,
				Err:       context.DeadlineExceeded,
			}
			w.mu.Unlock()
			if w.onTrigger != nil {
				w.onTrigger()
			}
			return true
		}
		w.mu.Unlock()
		return false
	}

	// Phase 2: Inter-event stream idle timeout.
	if w.idleTimeout > 0 && now.Sub(w.lastEventAt) >= w.idleTimeout {
		w.triggeredErr = &harness.HarnessError{
			Kind:      harness.StreamTimeout,
			Phase:     "idle",
			Message:   fmt.Sprintf("stream idle for %s without events", w.idleTimeout),
			Retryable: true,
			Err:       context.DeadlineExceeded,
		}
		w.mu.Unlock()
		if w.onTrigger != nil {
			w.onTrigger()
		}
		return true
	}

	w.mu.Unlock()
	return false
}

// updateQueue delivers SessionUpdate notifications in strict FIFO order on a
// dedicated goroutine so slow callbacks never stall the JSON-RPC read loop.
type updateQueue struct {
	handler      harness.UpdateHandler
	isEpochValid func(uint64) bool
	mu           sync.Mutex
	cond         *sync.Cond
	items        []updateItem
	closed       bool
	done         chan struct{}
}

type updateItem struct {
	ev      harness.SessionUpdate
	epoch   uint64
	barrier chan struct{}
}

func newUpdateQueue(handler harness.UpdateHandler, isEpochValid func(uint64) bool) *updateQueue {
	q := &updateQueue{
		handler:      handler,
		isEpochValid: isEpochValid,
		done:         make(chan struct{}),
	}
	q.cond = sync.NewCond(&q.mu)
	go q.loop()
	return q
}

func (q *updateQueue) Push(ev harness.SessionUpdate, epoch uint64) {
	if q.handler == nil {
		return
	}
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.items = append(q.items, updateItem{ev: ev, epoch: epoch})
	q.cond.Signal()
	q.mu.Unlock()
}

func (q *updateQueue) Flush(ctx context.Context, sessionCtx context.Context) {
	if q.handler == nil {
		return
	}
	barrier := make(chan struct{})
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.items = append(q.items, updateItem{barrier: barrier})
	q.cond.Signal()
	q.mu.Unlock()

	select {
	case <-barrier:
	case <-q.done:
	case <-ctx.Done():
	case <-sessionCtx.Done():
	}
}

func (q *updateQueue) Close() {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		q.cond.Broadcast()
	}
	q.mu.Unlock()
	<-q.done
}

func (q *updateQueue) loop() {
	defer close(q.done)
	for {
		q.mu.Lock()
		for len(q.items) == 0 && !q.closed {
			q.cond.Wait()
		}
		if len(q.items) == 0 && q.closed {
			q.mu.Unlock()
			return
		}
		item := q.items[0]
		q.items = q.items[1:]
		q.mu.Unlock()

		if item.barrier != nil {
			close(item.barrier)
			continue
		}
		if item.epoch != 0 && q.isEpochValid != nil && !q.isEpochValid(item.epoch) {
			continue
		}
		if q.handler != nil {
			q.handler(item.ev)
		}
	}
}

// ringBuffer keeps the trailing N bytes of subprocess stderr for diagnostics.
type ringBuffer struct {
	mu    sync.Mutex
	limit int
	buf   []byte
}

func newRingBuffer(limit int) *ringBuffer {
	return &ringBuffer{limit: limit}
}

func (r *ringBuffer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, p...)
	if len(r.buf) > r.limit {
		r.buf = append([]byte(nil), r.buf[len(r.buf)-r.limit:]...)
	}
	return len(p), nil
}

func (r *ringBuffer) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return string(r.buf)
}
