package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"rex-bots/internal/harness"
	"rex-bots/internal/harness/cliexec"
)

const defaultBinary = "gemini"

// AdapterConfig configures the Google Gemini CLI adapter.
type AdapterConfig struct {
	Binary         string
	CancelGrace    time.Duration
	CommandFactory cliexec.CommandFactory
}

// Adapter implements harness.CapableAdapter over Google Gemini CLI
// (`gemini -p <prompt> --output-format stream-json`).
type Adapter struct {
	cfg AdapterConfig
}

var _ harness.CapableAdapter = (*Adapter)(nil)

// NewAdapter constructs a Gemini CLI Adapter with sane defaults.
func NewAdapter(cfg AdapterConfig) *Adapter {
	if strings.TrimSpace(cfg.Binary) == "" {
		cfg.Binary = defaultBinary
	}
	return &Adapter{cfg: cfg}
}

// Name returns the harness identifier.
func (a *Adapter) Name() string {
	return "gemini"
}

// Capabilities reports the capabilities supported by Google Gemini CLI.
func (a *Adapter) Capabilities() harness.HarnessCaps {
	return harness.HarnessCaps{
		SupportsACP:             false,
		SupportsHostPermissions: false,
		SupportsPreToolHooks:    false,
		SupportsResume:          true,
		SupportsSandbox:         true,
		SupportsThoughtLevel:    false, // Degrades gracefully when requested.
		SupportsModelSelect:     true,
		BinaryName:              a.cfg.Binary,
	}
}

// InteractiveCommand returns the CLI command for human Step-in takeover.
func (a *Adapter) InteractiveCommand(sessionID, _ string) []string {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return []string{a.cfg.Binary}
	}
	return []string{a.cfg.Binary, "--resume", sid}
}

// StartSession validates spec and returns a SessionHandle backed by headless Gemini CLI.
func (a *Adapter) StartSession(
	ctx context.Context,
	spec harness.SessionSpec,
	_ harness.PermissionHandler,
	onUpdate harness.UpdateHandler,
) (harness.SessionHandle, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return cliexec.NewSession(cliexec.SessionConfig{
		HarnessName:    a.Name(),
		Binary:         a.cfg.Binary,
		CommandFactory: a.cfg.CommandFactory,
		CancelGrace:    a.cfg.CancelGrace,
		Spec:           spec,
		OnUpdate:       onUpdate,
		BuildTurn:      buildTurnArgs,
		ParseLine:      parseStreamLine,
	})
}

func buildTurnArgs(spec harness.SessionSpec, sessionID string, prompt string) ([]string, string, error) {
	sid := strings.TrimSpace(sessionID)
	effectivePrompt := prompt
	if sid == "" && strings.TrimSpace(spec.SystemAppend) != "" {
		effectivePrompt = strings.TrimSpace(spec.SystemAppend) + "\n\n" + prompt
	}

	args := []string{"-p", effectivePrompt, "--output-format", "stream-json"}
	if sid != "" {
		args = append(args, "--resume", sid)
	}
	if model := strings.TrimSpace(spec.Model); model != "" {
		args = append(args, "--model", model)
	}
	if spec.Sandbox {
		args = append(args, "--sandbox")
	}
	// Apply strictest supported approval mode; ThoughtLevel degrades gracefully.
	switch strings.ToLower(strings.TrimSpace(spec.Mode)) {
	case "plan":
		args = append(args, "--approval-mode", "plan")
	case "accept-edits", "auto":
		args = append(args, "--approval-mode", "auto_edit")
	}
	return args, "", nil
}

type geminiStats struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
	Cached       int64 `json:"cached"`
	TotalTokens  int64 `json:"total_tokens"`
}

func (s geminiStats) toHarnessUsage() harness.Usage {
	total := s.TotalTokens
	if total == 0 {
		total = s.InputTokens + s.OutputTokens + s.Cached
	}
	return harness.Usage{
		InputTokens:      s.InputTokens,
		CachedReadTokens: s.Cached,
		OutputTokens:     s.OutputTokens,
		TotalTokens:      total,
	}
}

type geminiEvent struct {
	Type       string          `json:"type"`
	SessionID  string          `json:"session_id,omitempty"`
	Role       string          `json:"role,omitempty"`
	Content    string          `json:"content,omitempty"`
	ToolID     string          `json:"tool_id,omitempty"`
	ToolName   string          `json:"tool_name,omitempty"`
	Parameters json.RawMessage `json:"parameters,omitempty"`
	Status     string          `json:"status,omitempty"`
	Message    string          `json:"message,omitempty"`
	Stats      *geminiStats    `json:"stats,omitempty"`
	Usage      *geminiStats    `json:"usage,omitempty"`
}

func parseStreamLine(line []byte, state *cliexec.TurnState, emit func(harness.SessionUpdate)) error {
	var ev geminiEvent
	if err := json.Unmarshal(line, &ev); err != nil {
		return fmt.Errorf("gemini: malformed stream-json line: %w", err)
	}
	if ev.SessionID != "" {
		state.SessionID = ev.SessionID
	}

	switch ev.Type {
	case "init":
		return nil

	case "message":
		if (ev.Role == "" || ev.Role == "assistant" || ev.Role == "model") && ev.Content != "" {
			state.AppendText(ev.Content)
			emit(harness.SessionUpdate{
				SessionID: state.SessionID,
				Type:      "agent_message_chunk",
				Text:      ev.Content,
				Raw:       cliexec.CloneRaw(line),
			})
		}

	case "tool_use":
		emit(harness.SessionUpdate{
			SessionID: state.SessionID,
			Type:      "tool_call",
			ToolCall: &harness.ToolCallInfo{
				ToolCallID: ev.ToolID,
				Name:       ev.ToolName,
				Title:      ev.ToolName,
				Status:     "in_progress",
				Args:       cliexec.CloneRaw(ev.Parameters),
				RawInput:   cliexec.CloneRaw(ev.Parameters),
				Raw:        cliexec.CloneRaw(line),
			},
			Raw: cliexec.CloneRaw(line),
		})

	case "tool_result":
		status := "completed"
		if strings.EqualFold(ev.Status, "error") || strings.EqualFold(ev.Status, "failed") {
			status = "failed"
		}
		emit(harness.SessionUpdate{
			SessionID: state.SessionID,
			Type:      "tool_call_update",
			ToolCall: &harness.ToolCallInfo{
				ToolCallID: ev.ToolID,
				Name:       ev.ToolName,
				Status:     status,
				Raw:        cliexec.CloneRaw(line),
			},
			Raw: cliexec.CloneRaw(line),
		})

	case "result":
		state.RawResult = cliexec.CloneRaw(line)
		state.StopReason = "end_turn"
		stats := ev.Stats
		if stats == nil {
			stats = ev.Usage
		}
		if stats != nil {
			u := stats.toHarnessUsage()
			state.SetUsage(u)
			emit(harness.SessionUpdate{
				SessionID: state.SessionID,
				Type:      "usage_update",
				Usage:     &u,
				Raw:       cliexec.CloneRaw(line),
			})
		}
		if strings.EqualFold(ev.Status, "error") {
			msg := strings.TrimSpace(ev.Message)
			if msg == "" {
				msg = "gemini turn failed"
			}
			state.TurnErr = errors.New("gemini: " + msg)
		}

	case "error":
		msg := strings.TrimSpace(ev.Message)
		if msg == "" {
			msg = "gemini stream error"
		}
		state.TurnErr = errors.New("gemini: " + msg)
	}
	return nil
}
