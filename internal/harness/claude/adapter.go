package claude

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

const defaultBinary = "claude"

// AdapterConfig configures the Claude Code CLI adapter.
type AdapterConfig struct {
	Binary         string
	CancelGrace    time.Duration
	CommandFactory cliexec.CommandFactory
}

// Adapter implements harness.CapableAdapter over Anthropic Claude Code CLI
// (`claude -p --output-format stream-json --verbose`).
type Adapter struct {
	cfg AdapterConfig
}

var _ harness.CapableAdapter = (*Adapter)(nil)

// NewAdapter constructs a Claude Code Adapter with sane defaults.
func NewAdapter(cfg AdapterConfig) *Adapter {
	if strings.TrimSpace(cfg.Binary) == "" {
		cfg.Binary = defaultBinary
	}
	return &Adapter{cfg: cfg}
}

// Name returns the harness identifier.
func (a *Adapter) Name() string {
	return "claude"
}

// Capabilities reports the capabilities supported by Claude Code CLI.
func (a *Adapter) Capabilities() harness.HarnessCaps {
	return harness.HarnessCaps{
		SupportsACP:             false,
		SupportsHostPermissions: false,
		SupportsPreToolHooks:    true,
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

// StartSession validates spec and returns a SessionHandle backed by headless
// `claude -p --output-format stream-json --verbose`.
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
	args := []string{"-p", "--output-format", "stream-json", "--verbose"}

	if sid := strings.TrimSpace(sessionID); sid != "" {
		args = append(args, "--resume", sid)
	}
	if model := strings.TrimSpace(spec.Model); model != "" {
		args = append(args, "--model", model)
	}
	if sys := strings.TrimSpace(spec.SystemAppend); sys != "" {
		args = append(args, "--append-system-prompt", sys)
	}
	// Map rex-bots mode to Claude Code --permission-mode.
	// Note: spec.ThoughtLevel is intentionally degraded gracefully (unsupported).
	switch strings.ToLower(strings.TrimSpace(spec.Mode)) {
	case "plan":
		args = append(args, "--permission-mode", "plan")
	case "accept-edits":
		args = append(args, "--permission-mode", "acceptEdits")
	case "auto":
		// In headless mode, PreToolUse hooks in .claude/settings.json enforce guardrails.
		args = append(args, "--permission-mode", "bypassPermissions")
	case "default":
		args = append(args, "--permission-mode", "default")
	}
	for _, dir := range spec.AdditionalDirectories {
		if d := strings.TrimSpace(dir); d != "" {
			args = append(args, "--add-dir", d)
		}
	}

	args = append(args, prompt)
	return args, "", nil
}

type claudeUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
}

func (u claudeUsage) toHarnessUsage() harness.Usage {
	total := u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens + u.OutputTokens
	return harness.Usage{
		InputTokens:       u.InputTokens,
		CachedReadTokens:  u.CacheReadInputTokens,
		CachedWriteTokens: u.CacheCreationInputTokens,
		OutputTokens:      u.OutputTokens,
		TotalTokens:       total,
	}
}

type claudeContentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
}

type claudeEvent struct {
	Type       string `json:"type"`
	Subtype    string `json:"subtype,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
	IsError    bool   `json:"is_error,omitempty"`
	Result     string `json:"result,omitempty"`
	StopReason string `json:"stop_reason,omitempty"`
	Error      string `json:"error,omitempty"`
	Message    *struct {
		Content []claudeContentBlock `json:"content,omitempty"`
		Usage   *claudeUsage         `json:"usage,omitempty"`
	} `json:"message,omitempty"`
	Delta *struct {
		Type string `json:"type,omitempty"`
		Text string `json:"text,omitempty"`
	} `json:"delta,omitempty"`
	Usage *claudeUsage `json:"usage,omitempty"`
}

func parseStreamLine(line []byte, state *cliexec.TurnState, emit func(harness.SessionUpdate)) error {
	var ev claudeEvent
	if err := json.Unmarshal(line, &ev); err != nil {
		return fmt.Errorf("claude: malformed stream-json line: %w", err)
	}
	if ev.SessionID != "" {
		state.SessionID = ev.SessionID
	}

	switch ev.Type {
	case "system":
		// Init event carries session_id; already captured above.
		return nil

	case "content_block_delta":
		if ev.Delta != nil && ev.Delta.Text != "" {
			state.AppendText(ev.Delta.Text)
			emit(harness.SessionUpdate{
				SessionID: state.SessionID,
				Type:      "agent_message_chunk",
				Text:      ev.Delta.Text,
				Raw:       cliexec.CloneRaw(line),
			})
		}

	case "assistant":
		if ev.Message != nil {
			for _, blk := range ev.Message.Content {
				switch blk.Type {
				case "text":
					if blk.Text != "" {
						state.AppendText(blk.Text)
						emit(harness.SessionUpdate{
							SessionID: state.SessionID,
							Type:      "agent_message_chunk",
							Text:      blk.Text,
							Raw:       cliexec.CloneRaw(line),
						})
					}
				case "tool_use":
					tc := &harness.ToolCallInfo{
						ToolCallID: blk.ID,
						Name:       blk.Name,
						Title:      blk.Name,
						Status:     "in_progress",
						Args:       cliexec.CloneRaw(blk.Input),
						RawInput:   cliexec.CloneRaw(blk.Input),
						Raw:        cliexec.CloneRaw(line),
					}
					emit(harness.SessionUpdate{
						SessionID: state.SessionID,
						Type:      "tool_call",
						ToolCall:  tc,
						Raw:       cliexec.CloneRaw(line),
					})
				}
			}
			if ev.Message.Usage != nil {
				u := ev.Message.Usage.toHarnessUsage()
				state.AddUsage(u)
				emit(harness.SessionUpdate{
					SessionID: state.SessionID,
					Type:      "usage_update",
					Usage:     &u,
					Raw:       cliexec.CloneRaw(line),
				})
			}
		}

	case "user":
		if ev.Message != nil {
			for _, blk := range ev.Message.Content {
				if blk.Type == "tool_result" {
					status := "completed"
					if blk.IsError {
						status = "failed"
					}
					emit(harness.SessionUpdate{
						SessionID: state.SessionID,
						Type:      "tool_call_update",
						ToolCall: &harness.ToolCallInfo{
							ToolCallID: blk.ToolUseID,
							Status:     status,
							Raw:        cliexec.CloneRaw(line),
						},
						Raw: cliexec.CloneRaw(line),
					})
				}
			}
		}

	case "result":
		state.RawResult = cliexec.CloneRaw(line)
		if ev.StopReason != "" {
			state.StopReason = ev.StopReason
		} else if ev.Subtype == "success" {
			state.StopReason = "end_turn"
		} else if ev.Subtype != "" {
			state.StopReason = ev.Subtype
		}
		if ev.Usage != nil {
			u := ev.Usage.toHarnessUsage()
			state.SetUsage(u)
			emit(harness.SessionUpdate{
				SessionID: state.SessionID,
				Type:      "usage_update",
				Usage:     &u,
				Raw:       cliexec.CloneRaw(line),
			})
		}
		if ev.Result != "" {
			state.FallbackText = ev.Result
		}
		if ev.IsError {
			msg := strings.TrimSpace(ev.Result)
			if msg == "" {
				msg = strings.TrimSpace(ev.Error)
			}
			if msg == "" {
				msg = "claude turn failed"
			}
			state.TurnErr = errors.New("claude: " + msg)
		}

	case "error":
		msg := strings.TrimSpace(ev.Error)
		if msg == "" {
			msg = "claude stream error"
		}
		state.TurnErr = errors.New("claude: " + msg)
	}
	return nil
}
