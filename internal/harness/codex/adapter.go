package codex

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

const defaultBinary = "codex"

// AdapterConfig configures the OpenAI Codex CLI adapter.
type AdapterConfig struct {
	Binary         string
	CancelGrace    time.Duration
	CommandFactory cliexec.CommandFactory
}

// Adapter implements harness.CapableAdapter over OpenAI Codex CLI
// (`codex exec --json` / `codex exec resume <id> --json`).
type Adapter struct {
	cfg AdapterConfig
}

var _ harness.CapableAdapter = (*Adapter)(nil)

// NewAdapter constructs a Codex Adapter with sane defaults.
func NewAdapter(cfg AdapterConfig) *Adapter {
	if strings.TrimSpace(cfg.Binary) == "" {
		cfg.Binary = defaultBinary
	}
	return &Adapter{cfg: cfg}
}

// Name returns the harness identifier.
func (a *Adapter) Name() string {
	return "codex"
}

// Capabilities reports the capabilities supported by OpenAI Codex CLI.
func (a *Adapter) Capabilities() harness.HarnessCaps {
	return harness.HarnessCaps{
		SupportsACP:             false,
		SupportsHostPermissions: false,
		SupportsPreToolHooks:    false,
		SupportsResume:          true,
		SupportsSandbox:         true,
		SupportsThoughtLevel:    true,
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
	return []string{a.cfg.Binary, "resume", sid}
}

// StartSession validates spec and returns a SessionHandle backed by headless `codex exec --json`.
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
	var args []string
	if sid != "" {
		args = []string{"exec", "resume", sid, "--json"}
	} else {
		args = []string{"exec", "--json"}
	}

	// Apply strictest supported sandbox policy based on mode and Sandbox flag.
	mode := strings.ToLower(strings.TrimSpace(spec.Mode))
	switch {
	case mode == "plan":
		args = append(args, "--sandbox", "read-only")
	case spec.Sandbox:
		args = append(args, "--sandbox", "workspace-write")
	}

	if model := strings.TrimSpace(spec.Model); model != "" {
		args = append(args, "--model", model)
	}
	if effort := mapReasoningEffort(spec.ThoughtLevel); effort != "" {
		args = append(args, "-c", "model_reasoning_effort="+effort)
	}
	if sid == "" && strings.TrimSpace(spec.CWD) != "" {
		args = append(args, "-C", spec.CWD)
	}

	effectivePrompt := prompt
	if sid == "" && strings.TrimSpace(spec.SystemAppend) != "" {
		effectivePrompt = strings.TrimSpace(spec.SystemAppend) + "\n\n" + prompt
	}
	args = append(args, effectivePrompt)
	return args, "", nil
}

func mapReasoningEffort(thoughtLevel string) string {
	switch strings.ToLower(strings.TrimSpace(thoughtLevel)) {
	case "low":
		return "low"
	case "medium":
		return "medium"
	case "high", "xhigh":
		return "high"
	default:
		return ""
	}
}

type codexUsage struct {
	InputTokens       int64 `json:"input_tokens"`
	CachedInputTokens int64 `json:"cached_input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
	ReasoningTokens   int64 `json:"reasoning_tokens"`
}

func (u codexUsage) toHarnessUsage() harness.Usage {
	return harness.Usage{
		InputTokens:      u.InputTokens,
		CachedReadTokens: u.CachedInputTokens,
		OutputTokens:     u.OutputTokens,
		ThoughtTokens:    u.ReasoningTokens,
		TotalTokens:      u.InputTokens + u.OutputTokens + u.ReasoningTokens,
	}
}

type codexItem struct {
	ID      string          `json:"id,omitempty"`
	Type    string          `json:"type,omitempty"`
	Text    string          `json:"text,omitempty"`
	Command string          `json:"command,omitempty"`
	Tool    string          `json:"tool,omitempty"`
	Status  string          `json:"status,omitempty"`
	Args    json.RawMessage `json:"arguments,omitempty"`
}

type codexEvent struct {
	Type     string     `json:"type"`
	ThreadID string     `json:"thread_id,omitempty"`
	Item     *codexItem `json:"item,omitempty"`
	Delta    *struct {
		Text string `json:"text,omitempty"`
	} `json:"delta,omitempty"`
	Usage   *codexUsage `json:"usage,omitempty"`
	Message string      `json:"message,omitempty"`
	Error   *struct {
		Message string `json:"message,omitempty"`
	} `json:"error,omitempty"`
}

func parseStreamLine(line []byte, state *cliexec.TurnState, emit func(harness.SessionUpdate)) error {
	var ev codexEvent
	if err := json.Unmarshal(line, &ev); err != nil {
		return fmt.Errorf("codex: malformed json line: %w", err)
	}
	if ev.ThreadID != "" {
		state.SessionID = ev.ThreadID
	}

	switch ev.Type {
	case "thread.started", "turn.started":
		return nil

	case "item.delta":
		if ev.Delta != nil && ev.Delta.Text != "" {
			state.AppendText(ev.Delta.Text)
			emit(harness.SessionUpdate{
				SessionID: state.SessionID,
				Type:      "agent_message_chunk",
				Text:      ev.Delta.Text,
				Raw:       cliexec.CloneRaw(line),
			})
		}

	case "item.started":
		if ev.Item != nil && ev.Item.Type != "agent_message" && ev.Item.Type != "reasoning" {
			tc := codexItemToToolCall(ev.Item, "in_progress", line)
			emit(harness.SessionUpdate{
				SessionID: state.SessionID,
				Type:      "tool_call",
				ToolCall:  tc,
				Raw:       cliexec.CloneRaw(line),
			})
		}

	case "item.completed":
		if ev.Item == nil {
			return nil
		}
		switch ev.Item.Type {
		case "agent_message":
			if ev.Item.Text != "" {
				state.AppendText(ev.Item.Text)
				emit(harness.SessionUpdate{
					SessionID: state.SessionID,
					Type:      "agent_message_chunk",
					Text:      ev.Item.Text,
					Raw:       cliexec.CloneRaw(line),
				})
			}
		case "reasoning":
			// Internal reasoning summary; do not pollute final assistant output.
		default:
			status := ev.Item.Status
			if status == "" {
				status = "completed"
			}
			tc := codexItemToToolCall(ev.Item, status, line)
			emit(harness.SessionUpdate{
				SessionID: state.SessionID,
				Type:      "tool_call_update",
				ToolCall:  tc,
				Raw:       cliexec.CloneRaw(line),
			})
		}

	case "turn.completed":
		state.RawResult = cliexec.CloneRaw(line)
		state.StopReason = "end_turn"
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

	case "turn.failed", "error":
		msg := strings.TrimSpace(ev.Message)
		if msg == "" && ev.Error != nil {
			msg = strings.TrimSpace(ev.Error.Message)
		}
		if msg == "" {
			msg = "codex turn failed"
		}
		state.TurnErr = errors.New("codex: " + msg)
	}
	return nil
}

func codexItemToToolCall(it *codexItem, status string, raw []byte) *harness.ToolCallInfo {
	name := it.Tool
	if name == "" {
		name = it.Type
	}
	title := it.Command
	if title == "" {
		title = name
	}
	return &harness.ToolCallInfo{
		ToolCallID: it.ID,
		Name:       name,
		Title:      title,
		Kind:       it.Type,
		Status:     status,
		Args:       cliexec.CloneRaw(it.Args),
		Raw:        cliexec.CloneRaw(raw),
	}
}
