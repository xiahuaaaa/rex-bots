package cliexec

import (
	"bufio"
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
	"syscall"
	"time"

	"rex-bots/internal/harness"
)

const (
	defaultCancelGrace = 2 * time.Second
	stderrRingLimit    = 32 * 1024
)

// CommandFactory constructs an *exec.Cmd for launching a CLI subprocess.
// Used in unit and conformance tests to inject mock CLI scripts/binaries.
type CommandFactory func(ctx context.Context, binary string, args []string) *exec.Cmd

// TurnState accumulates structured output, session ID, usage, and errors across
// NDJSON lines emitted during a single Prompt turn.
type TurnState struct {
	SessionID    string
	StopReason   string
	Usage        harness.Usage
	OutputBuf    strings.Builder
	FallbackText string
	TurnErr      error
	RawResult    json.RawMessage
}

// AppendText appends assistant output text to the turn buffer.
func (ts *TurnState) AppendText(text string) {
	if text != "" {
		ts.OutputBuf.WriteString(text)
	}
}

// AddUsage accumulates token usage counts.
func (ts *TurnState) AddUsage(u harness.Usage) {
	ts.Usage.InputTokens += u.InputTokens
	ts.Usage.CachedReadTokens += u.CachedReadTokens
	ts.Usage.CachedWriteTokens += u.CachedWriteTokens
	ts.Usage.OutputTokens += u.OutputTokens
	ts.Usage.ThoughtTokens += u.ThoughtTokens
	ts.Usage.TotalTokens += u.TotalTokens
}

// SetUsage replaces token usage counts (used when a final result event carries
// authoritative cumulative turn totals).
func (ts *TurnState) SetUsage(u harness.Usage) {
	ts.Usage = u
}

// TurnBuilder builds CLI arguments and optional stdin content for one Prompt turn.
type TurnBuilder func(spec harness.SessionSpec, sessionID string, prompt string) (args []string, stdinData string, err error)

// LineParser parses a single non-empty NDJSON line emitted by the CLI subprocess.
type LineParser func(line []byte, state *TurnState, emit func(harness.SessionUpdate)) error

// SessionConfig configures a reusable NDJSON subprocess Session.
type SessionConfig struct {
	HarnessName    string
	Binary         string
	CommandFactory CommandFactory
	CancelGrace    time.Duration
	Spec           harness.SessionSpec
	OnUpdate       harness.UpdateHandler
	BuildTurn      TurnBuilder
	ParseLine      LineParser
}

// Session implements harness.SessionHandle for one-process-per-turn streaming
// JSON coding agent CLIs (claude, codex, gemini, opencode).
type Session struct {
	cfg SessionConfig

	mu         sync.Mutex
	sessionID  string
	closed     bool
	prompting  bool
	activeCmd  *exec.Cmd
	activeDone chan struct{}
	canceled   bool

	closeOnce sync.Once
}

// NewSession validates spec and creates a new cliexec Session.
func NewSession(cfg SessionConfig) (*Session, error) {
	if strings.TrimSpace(cfg.Spec.CWD) == "" {
		return nil, fmt.Errorf("%w: CWD is required", harness.ErrInvalidSpec)
	}
	if strings.TrimSpace(cfg.Binary) == "" {
		return nil, fmt.Errorf("%w: binary name is required", harness.ErrInvalidSpec)
	}
	if cfg.BuildTurn == nil || cfg.ParseLine == nil {
		return nil, fmt.Errorf("%w: BuildTurn and ParseLine are required", harness.ErrInvalidSpec)
	}
	if cfg.CancelGrace <= 0 {
		cfg.CancelGrace = defaultCancelGrace
	}
	return &Session{
		cfg:       cfg,
		sessionID: strings.TrimSpace(cfg.Spec.ResumeSessionID),
	}, nil
}

// SessionID returns the latest known conversation/session ID.
func (s *Session) SessionID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionID
}

func (s *Session) setSessionID(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	s.mu.Lock()
	s.sessionID = id
	s.mu.Unlock()
}

// Prompt executes one headless CLI turn, streaming NDJSON updates to OnUpdate
// and returning the aggregated TurnResult.
func (s *Session) Prompt(ctx context.Context, text string) (harness.TurnResult, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return harness.TurnResult{}, harness.ErrSessionClosed
	}
	if s.prompting {
		s.mu.Unlock()
		return harness.TurnResult{}, harness.ErrPromptInProgress
	}
	s.prompting = true
	s.canceled = false
	currentSID := s.sessionID
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.prompting = false
		s.activeCmd = nil
		s.activeDone = nil
		s.mu.Unlock()
	}()

	args, stdinData, err := s.cfg.BuildTurn(s.cfg.Spec, currentSID, text)
	if err != nil {
		return harness.TurnResult{}, fmt.Errorf("%s: build turn args: %w", s.cfg.HarnessName, err)
	}

	var cmd *exec.Cmd
	if s.cfg.CommandFactory != nil {
		cmd = s.cfg.CommandFactory(context.Background(), s.cfg.Binary, args)
	} else {
		cmd = exec.Command(s.cfg.Binary, args...)
	}
	cmd.Dir = s.cfg.Spec.CWD
	cmd.Env = MergeEnv(os.Environ(), s.cfg.Spec.Env)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if stdinData != "" {
		cmd.Stdin = strings.NewReader(stdinData)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return harness.TurnResult{}, fmt.Errorf("%s: stdout pipe: %w", s.cfg.HarnessName, err)
	}
	stderrBuf := newRingBuffer(stderrRingLimit)
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		return harness.TurnResult{}, fmt.Errorf("%s: start %q: %w", s.cfg.HarnessName, s.cfg.Binary, err)
	}

	doneCh := make(chan struct{})
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		terminateProcessGroup(cmd, s.cfg.CancelGrace, doneCh)
		_ = cmd.Wait()
		close(doneCh)
		return harness.TurnResult{}, harness.ErrSessionClosed
	}
	s.activeCmd = cmd
	s.activeDone = doneCh
	s.mu.Unlock()

	// Watch caller context cancellation and tear down subprocess group cleanly.
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			terminateProcessGroup(cmd, s.cfg.CancelGrace, doneCh)
		case <-stopWatch:
		}
	}()

	state := &TurnState{
		SessionID: currentSID,
	}
	emit := func(ev harness.SessionUpdate) {
		if ev.SessionID == "" {
			ev.SessionID = state.SessionID
		}
		if s.cfg.OnUpdate != nil {
			s.cfg.OnUpdate(ev)
		}
	}

	var parseErr error
	br := bufio.NewReaderSize(stdout, 64*1024)
	for {
		line, readErr := br.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			if pErr := s.cfg.ParseLine(trimmed, state, emit); pErr != nil && parseErr == nil {
				parseErr = pErr
			}
			if state.SessionID != "" {
				s.setSessionID(state.SessionID)
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) && parseErr == nil {
				parseErr = fmt.Errorf("%s: read stdout: %w", s.cfg.HarnessName, readErr)
			}
			break
		}
	}

	waitErr := cmd.Wait()
	close(doneCh)
	close(stopWatch)
	<-watchDone

	s.mu.Lock()
	wasCanceled := s.canceled
	wasClosed := s.closed
	s.mu.Unlock()

	if wasClosed {
		return harness.TurnResult{}, harness.ErrSessionClosed
	}
	if ctx.Err() != nil {
		return harness.TurnResult{}, ctx.Err()
	}
	if wasCanceled {
		return harness.TurnResult{}, context.Canceled
	}
	if parseErr != nil {
		return harness.TurnResult{}, annotateStderr(s.cfg.HarnessName, parseErr, stderrBuf.String())
	}
	if state.TurnErr != nil {
		return harness.TurnResult{}, annotateStderr(s.cfg.HarnessName, state.TurnErr, stderrBuf.String())
	}
	if waitErr != nil {
		return harness.TurnResult{}, annotateStderr(s.cfg.HarnessName, fmt.Errorf("%s: process exited: %w", s.cfg.HarnessName, waitErr), stderrBuf.String())
	}

	if state.SessionID != "" {
		s.setSessionID(state.SessionID)
	}
	output := state.OutputBuf.String()
	if output == "" {
		output = state.FallbackText
	}
	stopReason := strings.TrimSpace(state.StopReason)
	if stopReason == "" {
		stopReason = "end_turn"
	}
	usage := state.Usage
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.InputTokens + usage.OutputTokens + usage.ThoughtTokens + usage.CachedReadTokens + usage.CachedWriteTokens
	}

	return harness.TurnResult{
		SessionID:  s.SessionID(),
		StopReason: stopReason,
		Usage:      usage,
		OutputText: output,
		Raw:        CloneRaw(state.RawResult),
	}, nil
}

// Cancel interrupts any active CLI subprocess via process-group SIGINT/SIGTERM.
func (s *Session) Cancel(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return harness.ErrSessionClosed
	}
	cmd := s.activeCmd
	doneCh := s.activeDone
	s.canceled = true
	s.mu.Unlock()

	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if cmd != nil && cmd.Process != nil {
		terminateProcessGroup(cmd, s.cfg.CancelGrace, doneCh)
	}
	return nil
}

// Close marks the session closed and terminates any running subprocess cleanly.
func (s *Session) Close(ctx context.Context) error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		cmd := s.activeCmd
		doneCh := s.activeDone
		s.mu.Unlock()

		if cmd != nil && cmd.Process != nil {
			terminateProcessGroup(cmd, s.cfg.CancelGrace, doneCh)
			if doneCh != nil {
				if ctx != nil {
					select {
					case <-doneCh:
					case <-ctx.Done():
					}
				} else {
					<-doneCh
				}
			}
		}
	})
	return nil
}

func terminateProcessGroup(cmd *exec.Cmd, grace time.Duration, doneCh <-chan struct{}) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	if pid <= 0 {
		return
	}
	// Send SIGINT to the entire process group first for graceful teardown.
	_ = syscall.Kill(-pid, syscall.SIGINT)
	if waitDone(doneCh, grace/2) {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	if waitDone(doneCh, grace/2) {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

func waitDone(doneCh <-chan struct{}, d time.Duration) bool {
	if doneCh == nil {
		return false
	}
	if d <= 0 {
		d = 200 * time.Millisecond
	}
	select {
	case <-doneCh:
		return true
	case <-time.After(d):
		return false
	}
}

// MergeEnv merges base and extra KEY=VALUE slices, with extra overriding base.
func MergeEnv(base, extra []string) []string {
	merged := make([]string, 0, len(base)+len(extra))
	idx := make(map[string]int, len(base)+len(extra))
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
	for _, kv := range extra {
		put(kv)
	}
	return merged
}

// CloneRaw returns a defensive copy of a json.RawMessage.
func CloneRaw(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	cp := make(json.RawMessage, len(raw))
	copy(cp, raw)
	return cp
}

func annotateStderr(harnessName string, err error, stderr string) error {
	if err == nil {
		return nil
	}
	tail := strings.TrimSpace(stderr)
	if tail == "" {
		return err
	}
	if len(tail) > 1024 {
		tail = tail[len(tail)-1024:]
	}
	return fmt.Errorf("%w (%s stderr: %s)", err, harnessName, tail)
}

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
