package harness

import (
	"context"
	"encoding/json"
	"errors"
)

var (
	// ErrSessionClosed is returned when operating on a closed session handle.
	ErrSessionClosed = errors.New("harness: session closed")
	// ErrPromptInProgress is returned when Prompt is called concurrently on the same session.
	ErrPromptInProgress = errors.New("harness: prompt already in progress")
	// ErrInvalidSpec is returned when a SessionSpec violates adapter preconditions.
	ErrInvalidSpec = errors.New("harness: invalid session spec")
)

// MCPHeader defines an HTTP header attached to an MCP server connection.
type MCPHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// MCPServerSpec defines an MCP server mounted into an agent session.
type MCPServerSpec struct {
	Type    string      `json:"type"`
	Name    string      `json:"name"`
	URL     string      `json:"url"`
	Headers []MCPHeader `json:"headers,omitempty"`
}

// SessionSpec describes how to launch or resume an agent session.
// It is harness-neutral so Phase 2 adapters (claude, codex) share the same contract.
type SessionSpec struct {
	CWD                   string
	Model                 string // Base model ID without thought suffix, e.g. "gemini-4-carbon".
	ThoughtLevel          string // "low" | "medium" | "high" | "xhigh"
	Mode                  string // "auto" | "accept-edits" | "default" | "plan"
	Sandbox               bool   // Must be true for workers.
	SystemAppend          string // Appended to system prompt without mutating workspace files.
	ResumeSessionID       string // Non-empty triggers session/resume instead of session/new.
	MCPServers            []MCPServerSpec
	AdditionalDirectories []string
	Env                   []string // Optional extra KEY=VALUE environment entries.
}

// PermissionOption is one selectable choice presented by a permission request.
type PermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

// ToolCallInfo captures structured tool call details from permission requests and updates.
type ToolCallInfo struct {
	ToolCallID string          `json:"toolCallId,omitempty"`
	Name       string          `json:"name,omitempty"`
	Title      string          `json:"title,omitempty"`
	Kind       string          `json:"kind,omitempty"`
	Status     string          `json:"status,omitempty"`
	Args       json.RawMessage `json:"args,omitempty"`
	RawInput   json.RawMessage `json:"rawInput,omitempty"`
	Raw        json.RawMessage `json:"raw,omitempty"`
}

// PermissionRequest represents a structured host-mediated permission callback.
type PermissionRequest struct {
	// RPCRequestID preserves the exact JSON-RPC id (for example, "\"jetski-acp-front:2\"").
	RPCRequestID json.RawMessage    `json:"rpcRequestId,omitempty"`
	SessionID    string             `json:"sessionId"`
	ToolCall     ToolCallInfo       `json:"toolCall"`
	Options      []PermissionOption `json:"options"`
	AutoReview   json.RawMessage    `json:"autoReview,omitempty"`
	RawParams    json.RawMessage    `json:"rawParams,omitempty"`
}

// Usage captures token accounting returned by a completed turn or usage update.
type Usage struct {
	InputTokens       int64 `json:"inputTokens"`
	CachedReadTokens  int64 `json:"cachedReadTokens"`
	CachedWriteTokens int64 `json:"cachedWriteTokens"`
	OutputTokens      int64 `json:"outputTokens"`
	ThoughtTokens     int64 `json:"thoughtTokens"`
	TotalTokens       int64 `json:"totalTokens"`
}

// SessionUpdate is a real-time structured notification emitted by an active session.
type SessionUpdate struct {
	SessionID string          `json:"sessionId"`
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	ToolCall  *ToolCallInfo   `json:"toolCall,omitempty"`
	Usage     *Usage          `json:"usage,omitempty"`
	Raw       json.RawMessage `json:"raw,omitempty"`
}

// TurnResult summarizes the completion of a single Prompt invocation.
type TurnResult struct {
	SessionID              string          `json:"sessionId"`
	StopReason             string          `json:"stopReason"`
	Usage                  Usage           `json:"usage"`
	OutputText             string          `json:"outputText,omitempty"`
	ContinuedFromMaxTokens bool            `json:"continuedFromMaxTokens,omitempty"`
	ContinuationCount      int             `json:"continuationCount,omitempty"`
	Raw                    json.RawMessage `json:"raw,omitempty"`
}

// PermissionHandler resolves a host-mediated permission request and returns the chosen optionId.
// Returning an error or empty optionID causes the adapter to fail closed (cancel/reject).
type PermissionHandler func(ctx context.Context, req PermissionRequest) (optionID string, err error)

// UpdateHandler receives real-time session update notifications in arrival order.
type UpdateHandler func(ev SessionUpdate)

// HarnessAdapter creates and attaches to agent sessions for a specific CLI runtime.
type HarnessAdapter interface {
	Name() string
	StartSession(ctx context.Context, spec SessionSpec, onPerm PermissionHandler, onUpdate UpdateHandler) (SessionHandle, error)
}

// SessionHandle manages one live agent session lifecycle.
type SessionHandle interface {
	SessionID() string // Underlying conversation/session UUID.
	Prompt(ctx context.Context, text string) (TurnResult, error)
	Cancel(ctx context.Context) error
	Close(ctx context.Context) error // Explicitly closes the session before human Step-in.
}
