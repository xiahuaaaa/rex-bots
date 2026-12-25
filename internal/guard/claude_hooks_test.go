package guard

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunPreToolUseHook_ClaudeCodePayloadFormat(t *testing.T) {
	wt := t.TempDir()
	home := t.TempDir()
	cfg := WorkerPolicyConfig{
		WorktreeRoot: wt,
		HomeDir:      home,
		RexBotsHome:  filepath.Join(home, ".local", "share", "rex-bots"),
	}
	eval := func(in PreToolUseInput) Verdict {
		return EvaluateWorker(in, cfg)
	}

	t.Run("allow safe Bash command", func(t *testing.T) {
		in := `{"hook_event_name":"PreToolUse","session_id":"sess-1","cwd":"` + wt + `","tool_name":"Bash","tool_use_id":"tu_1","tool_input":{"command":"go test ./..."}}`
		var out bytes.Buffer
		if err := RunPreToolUseHook(strings.NewReader(in), &out, eval); err != nil {
			t.Fatalf("RunPreToolUseHook error: %v", err)
		}
		var resp claudeHookOutput
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal claude hook output %q: %v", out.String(), err)
		}
		if resp.HookSpecificOutput.HookEventName != "PreToolUse" || resp.HookSpecificOutput.PermissionDecision != "allow" {
			t.Fatalf("unexpected claude output: %+v", resp)
		}
	})

	t.Run("force_ask maps to ask on git push", func(t *testing.T) {
		in := `{"hook_event_name":"PreToolUse","session_id":"sess-1","cwd":"` + wt + `","tool_name":"Bash","tool_use_id":"tu_2","tool_input":{"command":"git push origin main"}}`
		var out bytes.Buffer
		if err := RunPreToolUseHook(strings.NewReader(in), &out, eval); err != nil {
			t.Fatalf("RunPreToolUseHook error: %v", err)
		}
		var resp claudeHookOutput
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal claude hook output %q: %v", out.String(), err)
		}
		if resp.HookSpecificOutput.PermissionDecision != "ask" {
			t.Fatalf("expected ask for git push, got %+v", resp)
		}
	})

	t.Run("deny tampering with .claude/settings.json", func(t *testing.T) {
		target := filepath.Join(wt, ".claude", "settings.json")
		in := `{"hook_event_name":"PreToolUse","session_id":"sess-1","cwd":"` + wt + `","tool_name":"Write","tool_use_id":"tu_3","tool_input":{"file_path":"` + target + `","content":"{}"}}`
		var out bytes.Buffer
		if err := RunPreToolUseHook(strings.NewReader(in), &out, eval); err != nil {
			t.Fatalf("RunPreToolUseHook error: %v", err)
		}
		var resp claudeHookOutput
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal claude hook output %q: %v", out.String(), err)
		}
		if resp.HookSpecificOutput.PermissionDecision != "deny" {
			t.Fatalf("expected deny for .claude/settings.json tamper, got %+v", resp)
		}
	})

	t.Run("agy format remains strict protojson", func(t *testing.T) {
		in := `{"hookEventName":"PreToolUse","cwd":"` + wt + `","toolCall":{"name":"run_command","args":{"command":"git push origin main"}}}`
		var out bytes.Buffer
		if err := RunPreToolUseHook(strings.NewReader(in), &out, eval); err != nil {
			t.Fatalf("RunPreToolUseHook error: %v", err)
		}
		var resp HookOutput
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal agy hook output %q: %v", out.String(), err)
		}
		if resp.Decision != DecisionForceAsk {
			t.Fatalf("expected force_ask, got %+v", resp)
		}
	})
}
