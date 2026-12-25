package opencode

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

const defaultBinary = "opencode"

// AdapterConfig configures the OpenCode CLI adapter.
type AdapterConfig struct {
	Binary         string
	CancelGrace    time.Duration
	CommandFactory cliexec.CommandFactory
}

// Adapter implements harness.CapableAdapter over OpenCode CLI
// (`opencode run --format json`).
type Adapter struct {
	cfg AdapterConfig
}

var _ harness.CapableAdapter = (*Adapter)(nil)

// NewAdapter constructs an OpenCode Adapter with sane defaults.
func NewAdapter(cfg AdapterConfig) *Adapter {
	if strings.TrimSpace(cfg.Binary) == "" {
		cfg.Binary = defaultBinary
	}
	return &Adapter{cfg: cfg}
}

// Name returns the harness identifier.
func (a *Adapter) Name() string {
	return "opencode"
}

// Capabilities reports the capabilities supported by OpenCode CLI.
func (a *Adapter) Capabilities() harness.HarnessCaps {
	return harness.HarnessCaps{
		SupportsACP:             false,
		SupportsHostPermissions: false,
		SupportsPreToolHooks:    false,
		SupportsResume:          true,
		SupportsSandbox:         false, // Degrades gracefully; plan mode uses --agent plan.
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
	return []string{a.cfg.Binary, "-s", sid}
}

// StartSession validates spec and returns a SessionHandle backed by headless `opencode run --format json`.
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
	args := []string{"run", "--format", "json"}
	if sid != "" {
		args = append(args, "-s", sid)
	}
	if model := strings.TrimSpace(spec.Model); model != "" {
		args = append(args, "--model", model)
	}
	// Apply strictest supported read-only mode when plan mode is requested.
	// Sandbox and ThoughtLevel degrade gracefully.
	if strings.EqualFold(strings.TrimSpace(spec.Mode), "plan") {
		args = append(args, "--agent", "plan")
	}

	effectivePrompt := prompt
	if sid == "" && strings.TrimSpace(spec.SystemAppend) != "" {
		effectivePrompt = strings.TrimSpace(spec.SystemAppend) + "\n\n" + prompt
	}
	args = append(args, effectivePrompt)
	return args, "", nil
}

type opencodeTokens struct {
	Input     int64 `json:"input"`
	Output    int64 `json:"output"`
	Reasoning int64 `json:"reasoning"`
	Cache     *struct {
		Read  int64 `json:"read"`
		Write int64 `json:"write"`
	} `json:"cache,omitempty"`
}

func (t opencodeTokens) toHarnessUsage() harness.Usage {
	var read, write int64
	if t.Cache != nil {
		read = t.Cache.Read
		write = t.Cache.Write
	}
	return harness.Usage{
		InputTokens:       t.Input,
		CachedReadTokens:  read,
		CachedWriteTokens: write,
		OutputTokens:      t.Output,
		ThoughtTokens:     t.Reasoning,
		TotalTokens:       t.Input + t.Output + t.Reasoning + read + write,
	}
}

type opencodeEvent struct {
	Type        string `json:"type"`
	SessionID   string `json:"sessionID,omitempty"`
	SessionIDSn string `json:"session_id,omitempty"`
	Text        string `json:"text,omitempty"`
	Part        *struct {
		ID     string `json:"id,omitempty"`
		CallID string `json:"callID,omitempty"`
		Type   string `json:"type,omitempty"`
		Text   string `json:"text,omitempty"`
		Tool   string `json:"tool,omitempty"`
		Reason string `json:"reason,omitempty"`
		State  *struct {
			Status string          `json:"status,omitempty"`
			Title  string          `json:"title,omitempty"`
			Input  json.RawMessage `json:"input,omitempty"`
		} `json:"state,omitempty"`
		Tokens *opencodeTokens `json:"tokens,omitempty"`
	} `json:"part,omitempty"`
	Error *struct {
		Message string `json:"message,omitempty"`
	} `json:"error,omitempty"`
}

func parseStreamLine(line []byte, state *cliexec.TurnState, emit func(harness.SessionUpdate)) error {
	var ev opencodeEvent
	if err := json.Unmarshal(line, &ev); err != nil {
		return fmt.Errorf("opencode: malformed json line: %w", err)
	}
	if ev.SessionID != "" {
		state.SessionID = ev.SessionID
	} else if ev.SessionIDSn != "" {
		state.SessionID = ev.SessionIDSn
	}

	switch ev.Type {
	case "step_start":
		return nil

	case "text":
		txt := ev.Text
		if txt == "" && ev.Part != nil {
			txt = ev.Part.Text
		}
		if txt != "" {
			state.AppendText(txt)
			emit(harness.SessionUpdate{
				SessionID: state.SessionID,
				Type:      "agent_message_chunk",
				Text:      txt,
				Raw:       cliexec.CloneRaw(line),
			})
		}

	case "tool_use":
		if ev.Part == nil {
			return nil
		}
		callID := ev.Part.CallID
		if callID == "" {
			callID = ev.Part.ID
		}
		status := "in_progress"
		title := ev.Part.Tool
		var input json.RawMessage
		if ev.Part.State != nil {
			if ev.Part.State.Status != "" {
				status = ev.Part.State.Status
			}
			if ev.Part.State.Title != "" {
				title = ev.Part.State.Title
			}
			input = cliexec.CloneRaw(ev.Part.State.Input)
		}
		evType := "tool_call"
		if status == "completed" || status == "error" || status == "failed" {
			evType = "tool_call_update"
			if status == "error" {
				status = "failed"
			}
		}
		emit(harness.SessionUpdate{
			SessionID: state.SessionID,
			Type:      evType,
			ToolCall: &harness.ToolCallInfo{
				ToolCallID: callID,
				Name:       ev.Part.Tool,
				Title:      title,
				Status:     status,
				Args:       input,
				RawInput:   input,
				Raw:        cliexec.CloneRaw(line),
			},
			Raw: cliexec.CloneRaw(line),
		})

	case "step_finish":
		state.RawResult = cliexec.CloneRaw(line)
		if ev.Part != nil {
			if ev.Part.Reason != "" {
				if ev.Part.Reason == "stop" {
					state.StopReason = "end_turn"
				} else {
					state.StopReason = ev.Part.Reason
				}
			}
			if ev.Part.Tokens != nil {
				u := ev.Part.Tokens.toHarnessUsage()
				state.AddUsage(u)
				emit(harness.SessionUpdate{
					SessionID: state.SessionID,
					Type:      "usage_update",
					Usage:     &u,
					Raw:       cliexec.CloneRaw(line),
				})
			}
		}

	case "error":
		msg := "opencode turn failed"
		if ev.Error != nil && strings.TrimSpace(ev.Error.Message) != "" {
			msg = strings.TrimSpace(ev.Error.Message)
		}
		state.TurnErr = errors.New("opencode: " + msg)
	}
	return nil
}
