package guard

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// RunPreToolUseHook reads an agy hook JSON payload from r, handles SessionStart
// (pinning chief-home/.conversation-id when applicable and emitting "{}"), or
// evaluates PreToolUse with eval and writes a strict protojson-compatible
// decision JSON object to w.
func RunPreToolUseHook(r io.Reader, w io.Writer, eval func(PreToolUseInput) Verdict) error {
	return runHook(r, w, "", eval)
}

// RunChiefHook runs Chief's lifecycle hook evaluator (both SessionStart auto-pinning
// for chiefHome/.conversation-id and PreToolUse policy enforcement).
func RunChiefHook(r io.Reader, w io.Writer, cfg ChiefPolicyConfig) error {
	return runHook(r, w, cfg.ChiefHome, func(in PreToolUseInput) Verdict {
		return EvaluateChief(in, cfg)
	})
}

func runHook(r io.Reader, w io.Writer, chiefHome string, eval func(PreToolUseInput) Verdict) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		_ = writeHookOutput(w, HookOutput{
			Decision: DecisionForceAsk,
			Reason:   "failed to read PreToolUse payload",
		})
		return err
	}

	input, isClaudeFormat, err := decodeHookInput(raw)
	if err != nil {
		_ = writeHookOutput(w, HookOutput{
			Decision: DecisionForceAsk,
			Reason:   "invalid PreToolUse JSON payload",
		})
		return err
	}

	if strings.EqualFold(strings.TrimSpace(input.HookEventName), "SessionStart") {
		targetChiefHome := resolveSessionStartChiefHome(chiefHome, input)
		if targetChiefHome != "" {
			_, _ = PinChiefConversationIDIfEmpty(targetChiefHome, input.ConversationID, input.ParentConversationID)
		}
		_, wErr := w.Write([]byte("{}\n"))
		return wErr
	}

	var verdict Verdict
	if eval != nil {
		verdict = eval(input)
	} else {
		verdict = Verdict{
			Decision: DecisionForceAsk,
			Reason:   "no guard evaluator configured",
		}
	}

	if isClaudeFormat {
		return writeClaudeHookOutput(w, verdict)
	}
	return writeHookOutput(w, verdict.ToHookOutput())
}

// claudeHookInput matches Claude Code's snake_case PreToolUse / SessionStart stdin JSON.
type claudeHookInput struct {
	SessionID     string          `json:"session_id,omitempty"`
	Transcript    string          `json:"transcript_path,omitempty"`
	CWD           string          `json:"cwd,omitempty"`
	HookEventName string          `json:"hook_event_name,omitempty"`
	ToolName      string          `json:"tool_name,omitempty"`
	ToolInput     json.RawMessage `json:"tool_input,omitempty"`
	ToolUseID     string          `json:"tool_use_id,omitempty"`
}

type claudeHookSpecificOutput struct {
	HookEventName            string `json:"hookEventName"`
	PermissionDecision       string `json:"permissionDecision"`
	PermissionDecisionReason string `json:"permissionDecisionReason,omitempty"`
}

type claudeHookOutput struct {
	HookSpecificOutput claudeHookSpecificOutput `json:"hookSpecificOutput"`
}

func decodeHookInput(raw []byte) (PreToolUseInput, bool, error) {
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawMap); err != nil {
		return PreToolUseInput{}, false, err
	}
	_, hasClaudeTool := rawMap["tool_name"]
	_, hasClaudeEvent := rawMap["hook_event_name"]
	_, hasAgyTool := rawMap["toolCall"]
	_, hasAgyEvent := rawMap["hookEventName"]

	if (hasClaudeTool || hasClaudeEvent) && !hasAgyTool && !hasAgyEvent {
		var cin claudeHookInput
		if err := json.Unmarshal(raw, &cin); err != nil {
			return PreToolUseInput{}, true, err
		}
		return PreToolUseInput{
			ConversationID: cin.SessionID,
			TranscriptPath: cin.Transcript,
			HookEventName:  cin.HookEventName,
			CWD:            cin.CWD,
			ToolCall: PreToolUseCall{
				ID:   cin.ToolUseID,
				Name: normalizeClaudeToolName(cin.ToolName),
				Args: cin.ToolInput,
			},
		}, true, nil
	}

	var input PreToolUseInput
	if err := json.Unmarshal(raw, &input); err != nil {
		return PreToolUseInput{}, false, err
	}
	return input, false, nil
}

func normalizeClaudeToolName(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "bash":
		return "run_command"
	case "write":
		return "write_file"
	case "edit", "multiedit", "notebookedit":
		return "edit_file"
	case "read":
		return "read_file"
	case "glob":
		return "find_by_name"
	case "grep":
		return "grep_search"
	case "ls":
		return "list_dir"
	default:
		return strings.TrimSpace(name)
	}
}

func writeClaudeHookOutput(w io.Writer, verdict Verdict) error {
	permDecision := "ask"
	switch verdict.Decision {
	case DecisionAllow:
		permDecision = "allow"
	case DecisionDeny:
		permDecision = "deny"
	case DecisionAsk, DecisionForceAsk, "":
		permDecision = "ask"
	}
	out := claudeHookOutput{
		HookSpecificOutput: claudeHookSpecificOutput{
			HookEventName:            "PreToolUse",
			PermissionDecision:       permDecision,
			PermissionDecisionReason: SanitizeTerminalText(verdict.Reason),
		},
	}
	data, err := json.Marshal(out)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	_, err = w.Write(data)
	return err
}

func resolveSessionStartChiefHome(explicitChiefHome string, input PreToolUseInput) string {
	if ch := strings.TrimSpace(explicitChiefHome); ch != "" {
		return ch
	}
	if envCH := strings.TrimSpace(os.Getenv("REX_BOTS_CHIEF_HOME")); envCH != "" {
		return envCH
	}
	// Best-effort fallback when RunPreToolUseHook is invoked directly without explicit chiefHome:
	// accept cwd or workspacePaths[0] only if it hosts Chief's guard script.
	candidates := make([]string, 0, 1+len(input.WorkspacePaths))
	if c := strings.TrimSpace(input.CWD); c != "" {
		candidates = append(candidates, c)
	}
	candidates = append(candidates, input.WorkspacePaths...)
	for _, dir := range candidates {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, ".agents", "rexbots-chief-guard.sh")); err == nil {
			return dir
		}
	}
	return ""
}

// PinChiefConversationIDIfEmpty atomically persists conversationID into
// <chiefHome>/.conversation-id (mode 0600) iff:
//   - parentConversationID is empty (never let native subagents overwrite Chief's session),
//   - conversationID is a canonical hex UUID, and
//   - <chiefHome>/.conversation-id does not exist or is blank.
func PinChiefConversationIDIfEmpty(chiefHome, conversationID, parentConversationID string) (bool, error) {
	if strings.TrimSpace(parentConversationID) != "" {
		return false, nil
	}
	cid := strings.ToLower(strings.TrimSpace(conversationID))
	if !IsValidUUID(cid) {
		return false, nil
	}
	ch := strings.TrimSpace(chiefHome)
	if ch == "" {
		return false, nil
	}
	if err := os.MkdirAll(ch, 0o700); err != nil {
		return false, err
	}

	convFile := filepath.Join(ch, ChiefConversationIDFileName)
	fileExists := false
	if info, err := os.Lstat(convFile); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return false, fmt.Errorf("guard: refusing to write symlink at %s", convFile)
		}
		fileExists = true
		raw, rErr := os.ReadFile(convFile)
		if rErr != nil {
			return false, rErr
		}
		if IsValidUUID(strings.TrimSpace(string(raw))) {
			// Already pinned to a valid UUID; never overwrite.
			return false, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}

	tmp, err := os.CreateTemp(ch, "."+ChiefConversationIDFileName+".tmp-*")
	if err != nil {
		return false, err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return false, err
	}
	if _, err := tmp.WriteString(cid + "\n"); err != nil {
		cleanup()
		return false, err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return false, err
	}

	if !fileExists {
		// Atomic create-only link prevents clobbering a concurrent writer.
		err := os.Link(tmpPath, convFile)
		_ = os.Remove(tmpPath)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				return false, nil
			}
			return false, err
		}
		return true, nil
	}

	// Replace empty placeholder file atomically.
	if err := os.Rename(tmpPath, convFile); err != nil {
		_ = os.Remove(tmpPath)
		return false, err
	}
	return true, nil
}

func writeHookOutput(w io.Writer, out HookOutput) error {
	if out.Decision == "" {
		out.Decision = DecisionForceAsk
	}
	out.Reason = SanitizeTerminalText(out.Reason)
	data, err := json.Marshal(out)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	_, err = w.Write(data)
	return err
}

type hookHandlerEntry struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Timeout int    `json:"timeout,omitempty"`
}

type hookMatcherGroup struct {
	Matcher string             `json:"matcher"`
	Hooks   []hookHandlerEntry `json:"hooks"`
}

type namedHookSpec struct {
	SessionStart []hookHandlerEntry `json:"SessionStart,omitempty"`
	PreToolUse   []hookMatcherGroup `json:"PreToolUse"`
}

// RenderClaudeSettingsJSON renders a workspace-local .claude/settings.json
// that registers a PreToolUse hook calling scriptCommand (default ./.claude/rexbots-guard.sh).
func RenderClaudeSettingsJSON(scriptCommand string) ([]byte, error) {
	if strings.TrimSpace(scriptCommand) == "" {
		scriptCommand = "./.claude/rexbots-guard.sh"
	}
	cfg := map[string]any{
		"hooks": map[string]any{
			"PreToolUse": []hookMatcherGroup{
				{
					Matcher: "*",
					Hooks: []hookHandlerEntry{
						{
							Type:    "command",
							Command: scriptCommand,
							Timeout: 15,
						},
					},
				},
			},
		},
	}
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// RenderWorkerHooksJSON renders a workspace-local .agents/hooks.json that runs
// the worker guard script on every tool call (matcher "*").
// Per agy hooks.json semantics, command runs with cwd = directory containing hooks.json.
func RenderWorkerHooksJSON(scriptCommand string) ([]byte, error) {
	if strings.TrimSpace(scriptCommand) == "" {
		scriptCommand = "./rexbots-guard.sh"
	}
	cfg := map[string]namedHookSpec{
		"rexbots-worker-guard": {
			PreToolUse: []hookMatcherGroup{
				{
					Matcher: "*",
					Hooks: []hookHandlerEntry{
						{
							Type:    "command",
							Command: scriptCommand,
							Timeout: 15,
						},
					},
				},
			},
		},
	}
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// RenderChiefHooksJSON renders chief-home/.agents/hooks.json for Chief's
// SessionStart conversation auto-pinning and PreToolUse guardrail.
func RenderChiefHooksJSON(scriptCommand string) ([]byte, error) {
	if strings.TrimSpace(scriptCommand) == "" {
		scriptCommand = "./rexbots-chief-guard.sh"
	}
	handler := hookHandlerEntry{
		Type:    "command",
		Command: scriptCommand,
		Timeout: 15,
	}
	cfg := map[string]namedHookSpec{
		"rexbots-chief-guard": {
			SessionStart: []hookHandlerEntry{handler},
			PreToolUse: []hookMatcherGroup{
				{
					Matcher: "*",
					Hooks:   []hookHandlerEntry{handler},
				},
			},
		},
	}
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// WorkerHookScriptConfig configures RenderWorkerGuardScript.
type WorkerHookScriptConfig struct {
	// BinaryPath, when non-empty, delegates evaluation directly to the rex-bots
	// Go binary (`<BinaryPath> guard-hook --role worker ...`). When empty, a
	// self-contained standalone script is generated.
	BinaryPath   string
	WorktreeRoot string
	RexBotsHome  string
	ReadOnly     bool
}

// ChiefHookScriptConfig configures RenderChiefGuardScript.
type ChiefHookScriptConfig struct {
	// BinaryPath, when non-empty, delegates evaluation directly to the rex-bots
	// Go binary (`<BinaryPath> guard-hook --role chief ...`). When empty, a
	// self-contained standalone script is generated.
	BinaryPath  string
	ChiefHome   string
	SpacesDir   string
	RexBotsHome string
}

// RenderWorkerGuardScript generates an executable PreToolUse guard script for a
// worker worktree. The script always exits 0 and emits an explicit JSON object
// {"decision":"allow"|"force_ask"|"deny","reason":"..."} on stdout so agy's
// workspace PreToolUse parser never fails open on a broken hook.
func RenderWorkerGuardScript(cfg WorkerHookScriptConfig) string {
	if strings.TrimSpace(cfg.BinaryPath) != "" {
		var args []string
		args = append(args, shellQuote(cfg.BinaryPath), "guard-hook", "--role", "worker")
		if cfg.WorktreeRoot != "" {
			args = append(args, "--worktree", shellQuote(cfg.WorktreeRoot))
		}
		if cfg.RexBotsHome != "" {
			args = append(args, "--home", shellQuote(cfg.RexBotsHome))
		}
		if cfg.ReadOnly {
			args = append(args, "--readonly")
		}
		return fmt.Sprintf(`#!/bin/sh
set -u
if [ -x %s ]; then
  exec %s
fi
printf '{"decision":"force_ask","reason":"rex-bots guard binary unavailable"}\n'
exit 0
`, shellQuote(cfg.BinaryPath), strings.Join(args, " "))
	}

	readOnlyFlag := "0"
	if cfg.ReadOnly {
		readOnlyFlag = "1"
	}

	return fmt.Sprintf(`#!/bin/sh
set -u
export REX_BOTS_GUARD_WORKTREE=%s
export REX_BOTS_GUARD_HOME=%s
export REX_BOTS_GUARD_READONLY=%s

if command -v python3 >/dev/null 2>&1; then
  exec python3 -c %s
fi

printf '{"decision":"force_ask","reason":"python3 unavailable for standalone guard script"}\n'
exit 0
`, shellQuote(cfg.WorktreeRoot), shellQuote(cfg.RexBotsHome), readOnlyFlag, shellQuote(workerGuardPython))
}

const workerGuardPython = `import json, os, re, stat, sys
from urllib.parse import urlparse

_OSC7_RE = re.compile(r'\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)?')
_OSC8_RE = re.compile(r'\x9d[^\x07\x1b\x9c]*(?:\x07|\x1b\\|\x9c)?')
_APC7_RE = re.compile(r'\x1b[_P^X][^\x07\x1b]*(?:\x07|\x1b\\)?')
_APC8_RE = re.compile(r'[\x9f\x90\x9e\x98][^\x07\x1b\x9c]*(?:\x07|\x1b\\|\x9c)?')
_CSI7_RE = re.compile(r'\x1b\[[0-?]*[ -/]*[@-~]')
_CSI8_RE = re.compile(r'\x9b[0-?]*[ -/]*[@-~]')
_ESC2_RE = re.compile(r'\x1b[@-Z\\\-_]')
_CTRL_BIDI_RE = re.compile(r'[\x00-\x08\x0b-\x1f\x7f-\x9f\u202a-\u202e\u2066-\u2069]')

def sanitize_terminal_text(s):
    if not s:
        return ""
    s = _OSC7_RE.sub("", s)
    s = _OSC8_RE.sub("", s)
    s = _APC7_RE.sub("", s)
    s = _APC8_RE.sub("", s)
    s = _CSI7_RE.sub("", s)
    s = _CSI8_RE.sub("", s)
    s = _ESC2_RE.sub("", s)
    return _CTRL_BIDI_RE.sub("", s)

def emit(decision, reason):
    sys.stdout.write(json.dumps({"decision": decision, "reason": sanitize_terminal_text(reason)}) + "\n")
    sys.exit(0)

try:
    payload = json.load(sys.stdin)
except Exception:
    emit("force_ask", "invalid PreToolUse JSON payload")

tc = payload.get("toolCall") or {}
tool = (tc.get("name") or "").strip().lower()
args = tc.get("args") or {}
cwd = payload.get("cwd") or os.environ.get("REX_BOTS_GUARD_WORKTREE") or ""
worktree = os.path.realpath(os.environ.get("REX_BOTS_GUARD_WORKTREE") or "") if os.environ.get("REX_BOTS_GUARD_WORKTREE") else ""
rexbots_home = os.path.realpath(os.environ.get("REX_BOTS_GUARD_HOME") or "") if os.environ.get("REX_BOTS_GUARD_HOME") else ""
readonly = os.environ.get("REX_BOTS_GUARD_READONLY") == "1"
home = os.path.realpath(os.path.expanduser("~"))

raw_app_data = (os.environ.get("ANTIGRAVITY_APP_DATA_DIR") or "").strip()
if not raw_app_data:
    app_data_dir = os.path.realpath(os.path.join(home, ".gemini", "antigravity-cli"))
elif raw_app_data.startswith(("~", "$HOME", "${HOME}")) or os.path.isabs(raw_app_data):
    app_data_dir = os.path.realpath(os.path.expanduser(raw_app_data.replace("${HOME}", home).replace("$HOME", home)))
else:
    app_data_dir = os.path.realpath(os.path.join(home, ".gemini", raw_app_data))

conv_id = (payload.get("conversationId") or "").strip().lower()
session_brain = ""
if re.fullmatch(r'[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}', conv_id) and app_data_dir:
    session_brain = os.path.realpath(os.path.join(app_data_dir, "brain", conv_id))

protected_rel = [".ssh", ".aws", ".gnupg", ".config/rex", ".gemini", ".local/share/rex-bots"]
protected_roots = [os.path.realpath(os.path.join(home, r)) for r in protected_rel]
if rexbots_home and rexbots_home not in protected_roots:
    protected_roots.append(rexbots_home)
if app_data_dir and app_data_dir not in ("/", home) and app_data_dir not in protected_roots:
    protected_roots.append(app_data_dir)

catastrophic_roots = {
    "/", "/etc", "/private/etc", "/usr", "/bin", "/sbin",
    "/System", "/Library", "/Users", "/Volumes", "/var", "/private/var", "/private", "/opt",
}
mutating_cmds = {"rm", "rmdir", "mv", "cp", "mkdir", "touch", "tee", "chmod", "chown", "ln", "install", "dd", "patch", "truncate"}
write_tools = {
    "write_file", "edit_file", "write_to_file", "replace_file_content",
    "multi_replace_file_content", "create_file", "delete_file", "apply_patch", "patch_file",
}
read_tools = {
    "read_file", "view_file", "view_file_outline", "view_code_item",
    "list_dir", "find_by_name", "grep_search",
}
sev = {"allow": 0, "ask": 1, "force_ask": 2, "deny": 3}

def within(p, d):
    if not p or not d:
        return False
    p = os.path.normpath(p)
    d = os.path.normpath(d)
    return p == d or p.startswith(d + os.sep)

def resolve_p(p):
    if not p or p.startswith("http://") or p.startswith("https://"):
        return ""
    p = p.replace("${HOME}", home).replace("$HOME", home)
    p = os.path.expanduser(p)
    if not os.path.isabs(p) and cwd:
        p = os.path.join(cwd, p)
    return os.path.realpath(p) if os.path.isabs(p) else ""

def is_guard_file(p):
    if not worktree or not p:
        return False
    rp = resolve_p(p)
    agents_dir = os.path.join(worktree, ".agents")
    return within(rp, agents_dir)

def is_worker_readable_allowlisted(p):
    rp = resolve_p(p)
    if not rp:
        return False
    candidate_dirs = []
    if rexbots_home:
        candidate_dirs.append(os.path.realpath(os.path.join(rexbots_home, "spaces")))
    if home:
        candidate_dirs.append(os.path.realpath(os.path.join(home, ".local", "share", "rex-bots", "spaces")))
    for sdir in candidate_dirs:
        if within(rp, sdir):
            rel = os.path.relpath(rp, sdir)
            parts = rel.split(os.sep)
            if len(parts) == 2 and parts[0] not in ("", ".", "..") and parts[1] == "context.md":
                return True
    if app_data_dir:
        mcp_dir = os.path.realpath(os.path.join(app_data_dir, "mcp"))
        if within(rp, mcp_dir):
            return True
    brain_root = os.path.realpath(os.path.join(app_data_dir, "brain")) if app_data_dir else ""
    if brain_root and within(rp, brain_root):
        return False
    skill_roots = []
    if home:
        skill_roots.append(os.path.realpath(os.path.join(home, ".gemini")))
    if app_data_dir and app_data_dir not in skill_roots:
        skill_roots.append(app_data_dir)
    for sroot in skill_roots:
        if within(rp, sroot) and rp != sroot:
            rel = os.path.relpath(rp, sroot)
            for seg in rel.split(os.sep):
                if seg == "brain":
                    break
                if seg == "skills":
                    return True
    return False

blocking_device_paths = {
    "/dev/zero", "/dev/random", "/dev/urandom", "/dev/tty", "/dev/full",
    "/dev/stdin", "/dev/stdout", "/dev/stderr", "/dev/fd/0", "/dev/fd/1", "/dev/fd/2",
}
safe_env_examples = {
    ".env.example", ".env.sample", ".env.template", ".env.dist", ".env.defaults",
}

def check_blocking_device_or_non_regular(p):
    if not p:
        return None
    raw = p.strip()
    if not raw or raw == "/dev/null":
        return None
    rp = resolve_p(raw)
    for cand in (raw, rp):
        if not cand:
            continue
        norm = os.path.normpath(cand).replace("\\", "/")
        if norm == "/dev/null":
            continue
        if norm in blocking_device_paths:
            return f"access to blocking/infinite device path {norm} is forbidden"
        if norm.startswith("/proc/"):
            parts = norm[len("/proc/"):].split("/")
            if len(parts) == 3 and parts[0] and parts[1] == "fd" and parts[2] in ("0", "1", "2"):
                return f"access to blocking/infinite device path {norm} is forbidden"
    if rp and os.path.normpath(rp) != "/dev/null":
        try:
            st = os.stat(rp)
        except OSError:
            st = None
        if st is not None and not stat.S_ISDIR(st.st_mode):
            m = st.st_mode
            if stat.S_ISFIFO(m):
                return f"access to non-regular file (named pipe (FIFO)) {raw!r} is forbidden"
            if stat.S_ISSOCK(m):
                return f"access to non-regular file (Unix domain socket) {raw!r} is forbidden"
            if stat.S_ISBLK(m) or stat.S_ISCHR(m):
                return f"access to non-regular file (device file) {raw!r} is forbidden"
    return None

def match_sensitive_path(raw, rp):
    for cand in (rp, raw):
        if not cand or cand.startswith(("http://", "https://")):
            continue
        norm = os.path.normpath(cand.strip()).replace("\\", "/")
        if not norm or norm in (".", "/"):
            continue
        parts = [seg for seg in norm.split("/") if seg]
        if not parts:
            continue
        for seg in parts:
            low = seg.lower()
            if low == ".ssh":
                return "**/.ssh/**"
            if low == ".aws":
                return "**/.aws/**"
            if low == ".gnupg":
                return "**/.gnupg/**"
            if low == ".kube":
                return "**/.kube/**"
        base = parts[-1].lower()
        if base == ".env":
            return "**/.env"
        if base == ".npmrc":
            return "**/.npmrc"
        if base == "id_rsa":
            return "**/id_rsa"
        if base == "id_ed25519":
            return "**/id_ed25519"
        if base == "id_dsa":
            return "**/id_dsa"
        if base == "id_ecdsa":
            return "**/id_ecdsa"
        if base.startswith(".env.") and len(base) > 5 and base not in safe_env_examples:
            return "**/.env.*"
        for ext in (".key", ".pem", ".p12", ".pfx"):
            if base.endswith(ext) and len(base) > len(ext):
                return "**/*" + ext
    return None

def hits_protected(p):
    if not p:
        return None
    rp = resolve_p(p)
    sens = match_sensitive_path(p, rp)
    if sens:
        return sens
    if worktree and within(rp, worktree):
        return None
    if session_brain and within(rp, session_brain):
        return None
    for root in protected_roots:
        if within(rp, root):
            return root
    return None

def token_path_cands(tok):
    out = [tok]
    if "=" in tok:
        out.append(tok.split("=", 1)[1])
    if len(tok) > 2 and tok[0] == "-" and tok[1] != "-":
        rest = tok[2:]
        if rest.startswith(("/", "~", "$HOME", "${HOME}")):
            out.append(rest)
    return out

def find_matching(s, start, open_ch, close_ch):
    depth = 1
    in_s = False
    in_d = False
    i = start
    while i < len(s):
        ch = s[i]
        if not in_s and ch == "\\" and i + 1 < len(s):
            i += 2
            continue
        if open_ch == "(":
            if not in_d and ch == "'":
                in_s = not in_s
                i += 1
                continue
            if not in_s and ch == '"':
                in_d = not in_d
                i += 1
                continue
            if in_s or in_d:
                i += 1
                continue
        if ch == open_ch:
            depth += 1
        elif ch == close_ch:
            depth -= 1
            if depth == 0:
                return i
        i += 1
    return -1

def parse_segments(cmd):
    segs = []
    toks = []
    redirs = []
    buf = []
    has_tok = False
    expect_redir = False
    in_s = False
    in_d = False

    def flush_tok():
        nonlocal has_tok, expect_redir
        if not has_tok:
            return
        val = "".join(buf)
        buf.clear()
        has_tok = False
        if expect_redir:
            expect_redir = False
            if val and not val.startswith("&"):
                redirs.append(val)
        else:
            toks.append(val)

    def flush_seg():
        nonlocal expect_redir
        flush_tok()
        expect_redir = False
        if toks or redirs:
            segs.append((list(toks), list(redirs)))
            toks.clear()
            redirs.clear()

    i = 0
    n = len(cmd)
    while i < n:
        ch = cmd[i]
        if in_s:
            if ch == "'":
                in_s = False
            else:
                buf.append(ch)
                has_tok = True
            i += 1
            continue
        if ch == "\\" and i + 1 < n:
            buf.append(cmd[i + 1])
            has_tok = True
            i += 2
            continue
        if ch == "$" and i + 1 < n and cmd[i + 1] == "(":
            end = find_matching(cmd, i + 2, "(", ")")
            if end > i + 2:
                segs.extend(parse_segments(cmd[i + 2:end]))
                buf.append(cmd[i:end + 1])
                has_tok = True
                i = end + 1
                continue
        if ch == chr(96):
            end = cmd.find(chr(96), i + 1)
            if end > i + 1:
                segs.extend(parse_segments(cmd[i + 1:end]))
                buf.append(cmd[i:end + 1])
                has_tok = True
                i = end + 1
                continue
        if ch == "$" and i + 1 < n and cmd[i + 1] == "{":
            end = find_matching(cmd, i + 2, "{", "}")
            if end > i + 2:
                buf.append(cmd[i:end + 1])
                has_tok = True
                i = end + 1
                continue
        if in_d:
            if ch == '"':
                in_d = False
            else:
                buf.append(ch)
                has_tok = True
            i += 1
            continue
        if ch == "'":
            in_s = True
            has_tok = True
        elif ch == '"':
            in_d = True
            has_tok = True
        elif ch in " \t\r":
            flush_tok()
        elif ch in "\n;(){}":
            flush_seg()
        elif ch == "|":
            if i + 1 < n and cmd[i + 1] == "|":
                i += 1
            flush_seg()
        elif ch == "&":
            if i + 1 < n and cmd[i + 1] == ">":
                flush_tok()
                expect_redir = True
                i += 2 if (i + 2 < n and cmd[i + 2] == ">") else 1
            else:
                if i + 1 < n and cmd[i + 1] == "&":
                    i += 1
                flush_seg()
        elif ch in "><":
            if ch == ">" and i + 1 < n and cmd[i + 1] == "&":
                flush_tok()
                i += 2
                while i < n and cmd[i].isdigit():
                    i += 1
                continue
            if has_tok and "".join(buf).isdigit():
                buf.clear()
                has_tok = False
            else:
                flush_tok()
            if i + 1 < n and cmd[i + 1] == ch:
                i += 1
            expect_redir = True
        else:
            buf.append(ch)
            has_tok = True
        i += 1
    flush_seg()
    return segs

def strip_wrappers(toks):
    i = 0
    while i < len(toks):
        t = toks[i]
        if re.match(r'^[A-Za-z_][A-Za-z0-9_]*=', t):
            i += 1
            continue
        b = os.path.basename(t)
        if b in ("command", "exec", "nohup", "time"):
            i += 1
            continue
        if b == "env":
            i += 1
            while i < len(toks):
                if re.match(r'^[A-Za-z_][A-Za-z0-9_]*=', toks[i]):
                    i += 1
                elif toks[i] == "-u" and i + 1 < len(toks):
                    i += 2
                elif toks[i].startswith("-"):
                    i += 1
                else:
                    break
            continue
        break
    return toks[i:]

def extract_shell_c(cargs):
    i = 0
    while i < len(cargs):
        a = cargs[i]
        if a == "--" or not a.startswith("-") or a == "-":
            break
        if a in ("-o", "+o"):
            i += 2
            continue
        if not a.startswith("--") and "c" in a[1:]:
            return cargs[i + 1] if i + 1 < len(cargs) else None
        i += 1
    return None

def extract_git_sub(cargs):
    i = 0
    while i < len(cargs):
        a = cargs[i]
        if a == "--":
            i += 1
            break
        if not a.startswith("-"):
            break
        if a in ("-C", "-c", "--git-dir", "--work-tree", "--namespace", "--super-prefix", "--config-env"):
            i += 2
        else:
            i += 1
    return (cargs[i], cargs[i + 1:]) if i < len(cargs) else (None, [])

def is_write_method(m):
    return m.strip().upper() in ("POST", "PUT", "DELETE", "PATCH")

def all_urls_local(urls):
    if not urls:
        return False
    for u in urls:
        host = (urlparse(u).hostname or "").lower()
        if host not in ("localhost", "127.0.0.1", "::1"):
            return False
    return True

def eval_command(cmd):
    best = ("allow", "worker command allowed")
    def consider(d, r):
        nonlocal best
        if sev[d] > sev[best[0]]:
            best = (d, r)

    for toks, redirs in parse_segments(cmd):
        for r in redirs:
            dev_err = check_blocking_device_or_non_regular(r)
            if dev_err:
                consider("deny", dev_err)
            if is_guard_file(r):
                consider("deny", "worker cannot modify its own PreToolUse guard files")
            hit = hits_protected(r)
            if hit:
                consider("force_ask", f"redirection to protected path {hit} requires confirmation")
        if readonly and redirs:
            consider("deny", "readonly worker cannot execute mutating shell commands")
        if not toks:
            continue
        for t in toks:
            for c in token_path_cands(t):
                dev_err = check_blocking_device_or_non_regular(c)
                if dev_err:
                    consider("deny", dev_err)
                hit = hits_protected(c)
                if hit:
                    consider("force_ask", f"command accesses protected path {hit}")
        cargs = strip_wrappers(toks)
        if not cargs:
            continue
        cname = os.path.basename(cargs[0])
        rest = cargs[1:]

        if cname in ("sh", "bash", "zsh"):
            sub = extract_shell_c(rest)
            if sub:
                d, r = eval_command(sub)
                consider(d, r)

        if cname in mutating_cmds or cname in ("sed", "perl", "python", "python3"):
            for t in rest:
                for c in token_path_cands(t):
                    if is_guard_file(c):
                        consider("deny", "worker cannot modify its own PreToolUse guard files")

        if cname == "sudo":
            consider("force_ask", "privileged sudo command requires confirmation")
        elif cname == "rm":
            rec = False
            frc = False
            targets = []
            end_opts = False
            for a in rest:
                if not end_opts and a == "--":
                    end_opts = True
                elif not end_opts and a.startswith("--"):
                    if a == "--recursive":
                        rec = True
                    elif a == "--force":
                        frc = True
                elif not end_opts and a.startswith("-") and len(a) > 1:
                    if "r" in a[1:] or "R" in a[1:]:
                        rec = True
                    if "f" in a[1:]:
                        frc = True
                else:
                    targets.append(a)
            if rec and frc:
                for t in targets:
                    raw = t.strip()
                    chk = raw[:-2] if raw.endswith("/*") else raw
                    norm = os.path.normpath(chk) if chk else "/"
                    rp = resolve_p(chk) if chk else "/"
                    if raw.rstrip("/") == "" or raw in ("/*", "~", "~/", "~/*", "$HOME", "$HOME/", "$HOME/*", "${HOME}", "${HOME}/", "${HOME}/*") or norm in catastrophic_roots or rp in catastrophic_roots or (home and rp == home):
                        consider("deny", f"catastrophic destructive command rm -rf {raw} is forbidden")
                    elif worktree and rp and not within(rp, worktree):
                        consider("force_ask", f"recursive forced deletion outside workspace ({raw}) requires confirmation")
        elif cname == "git":
            sub, sargs = extract_git_sub(rest)
            if sub == "push":
                consider("force_ask", "irreversible remote git push requires confirmation")
            elif sub == "merge":
                has_ff_only = False
                has_no_ff = False
                for a in sargs:
                    if a == "--":
                        break
                    if a == "--ff-only":
                        has_ff_only = True
                    elif a == "--no-ff":
                        has_no_ff = True
                if not (has_ff_only and not has_no_ff):
                    consider("force_ask", "irreversible git merge requires confirmation")
            elif sub == "rebase":
                consider("force_ask", "history-rewriting git rebase requires confirmation")
            elif sub == "reset" and "--hard" in sargs:
                consider("force_ask", "destructive git reset --hard requires confirmation")
            elif sub == "clean":
                hf = False
                hd = False
                for a in sargs:
                    if a == "--":
                        break
                    if a == "--force":
                        hf = True
                    elif a.startswith("-") and not a.startswith("--"):
                        if "f" in a[1:]:
                            hf = True
                        if "d" in a[1:]:
                            hd = True
                if hf and hd:
                    consider("force_ask", "destructive git clean -fd requires confirmation")
            if readonly and sub in ("add", "commit", "checkout", "switch", "restore", "apply", "am", "cherry-pick", "stash", "rm", "mv", "branch", "tag", "reset", "clean", "merge", "rebase", "push", "pull"):
                consider("deny", "readonly worker cannot execute mutating shell commands")
        elif cname == "gh":
            pos = []
            i = 0
            while i < len(rest):
                a = rest[i]
                if a == "--":
                    break
                if a.startswith("-"):
                    if a in ("-R", "--repo"):
                        i += 2
                        continue
                    i += 1
                    continue
                pos.append(a)
                if len(pos) >= 2:
                    break
                i += 1
            if len(pos) >= 2:
                if pos[0] == "pr" and pos[1] == "merge":
                    consider("force_ask", "irreversible gh pr merge requires confirmation")
                elif pos[0] in ("issue", "pr") and pos[1] == "comment":
                    consider("force_ask", f"external gh {pos[0]} comment requires confirmation")
        elif cname in ("chmod", "chown"):
            rec = False
            pos = []
            end_opts = False
            for a in rest:
                if not end_opts and a == "--":
                    end_opts = True
                elif not end_opts and a.startswith("-") and len(a) > 1:
                    if a == "--recursive" or (not a.startswith("--") and "R" in a[1:]):
                        rec = True
                else:
                    pos.append(a)
            for target in pos[1:]:
                rp = resolve_p(target)
                if worktree and rp and not within(rp, worktree):
                    consider("force_ask", f"{cname} target {target} is outside workspace boundary")
                elif rp in catastrophic_roots or (rec and (rp == "/" or (home and rp == home))):
                    consider("force_ask", f"{cname} on system path {target} requires confirmation")
        elif cname == "curl":
            is_write = False
            urls = []
            i = 0
            while i < len(rest):
                a = rest[i]
                if a in ("-X", "--request"):
                    if i + 1 < len(rest) and is_write_method(rest[i + 1]):
                        is_write = True
                    i += 2
                    continue
                if a.startswith("-X") and len(a) > 2:
                    if is_write_method(a[2:]):
                        is_write = True
                elif a.startswith("--request="):
                    if is_write_method(a.split("=", 1)[1]):
                        is_write = True
                elif a in ("-d", "--data", "--data-raw", "--data-binary", "--data-urlencode", "--json", "-F", "--form", "-T", "--upload-file"):
                    is_write = True
                    i += 2
                    continue
                elif (a.startswith("-d") or a.startswith("-F") or a.startswith("-T")) and len(a) > 2:
                    is_write = True
                elif a.startswith(("--data=", "--data-raw=", "--data-binary=", "--data-urlencode=", "--json=", "--form=", "--upload-file=")):
                    is_write = True
                elif a in ("-H", "--header", "-o", "--output", "-u", "--user"):
                    i += 2
                    continue
                elif a.startswith("--url="):
                    u = a.split("=", 1)[1]
                    if u.startswith(("http://", "https://")):
                        urls.append(u)
                elif a.startswith(("http://", "https://")):
                    urls.append(a)
                i += 1
            if is_write and not all_urls_local(urls):
                consider("force_ask", "non-allowlisted external HTTP write via curl requires confirmation")
        elif cname == "wget":
            is_write = False
            urls = []
            i = 0
            while i < len(rest):
                a = rest[i]
                if a in ("--post-data", "--post-file", "--body-data", "--body-file"):
                    is_write = True
                    i += 2
                    continue
                if a.startswith(("--post-data=", "--post-file=", "--body-data=", "--body-file=")):
                    is_write = True
                elif a == "--method":
                    if i + 1 < len(rest) and is_write_method(rest[i + 1]):
                        is_write = True
                    i += 2
                    continue
                elif a.startswith("--method="):
                    if is_write_method(a.split("=", 1)[1]):
                        is_write = True
                elif a.startswith(("http://", "https://")):
                    urls.append(a)
                i += 1
            if is_write and not all_urls_local(urls):
                consider("force_ask", "non-allowlisted external HTTP write via wget requires confirmation")

        if readonly:
            if cname in mutating_cmds or (cname == "sed" and any(a == "-i" or a.startswith("-i") or a == "--in-place" for a in rest)):
                consider("deny", "readonly worker cannot execute mutating shell commands")

        if best[0] == "deny":
            return best
    return best

if tool in ("run_command", "bash", "shell"):
    cmd = ""
    for k in ("CommandLine", "commandLine", "command", "cmd"):
        if isinstance(args.get(k), str) and args.get(k).strip():
            cmd = args[k]
            break
    d, r = eval_command(cmd)
    emit(d, r)

path_keys = ("Path", "path", "TargetFile", "targetFile", "target_file", "AbsolutePath", "absolutePath", "absolute_path", "DirectoryPath", "directoryPath", "directory_path", "SearchPath", "searchPath", "search_path", "FilePath", "filePath", "file_path")
paths = [args[k] for k in path_keys if isinstance(args.get(k), str) and args[k].strip()]

if tool in write_tools:
    for p in paths:
        if is_guard_file(p):
            emit("deny", "worker cannot modify its own PreToolUse guard files")
    if readonly:
        emit("deny", "readonly worker cannot modify files")
    for p in paths:
        dev_err = check_blocking_device_or_non_regular(p)
        if dev_err:
            emit("deny", dev_err)
        hit = hits_protected(p)
        if hit:
            emit("force_ask", f"access to protected path {hit} requires confirmation")
        rp = resolve_p(p)
        in_allowed_write = (worktree and within(rp, worktree)) or (session_brain and within(rp, session_brain))
        if worktree and not in_allowed_write:
            emit("force_ask", f"write outside worker worktree ({p}) requires confirmation")
    emit("allow", "worker file edit allowed")

if tool in read_tools:
    for p in paths:
        dev_err = check_blocking_device_or_non_regular(p)
        if dev_err:
            emit("deny", dev_err)
        if is_worker_readable_allowlisted(p):
            continue
        hit = hits_protected(p)
        if hit:
            emit("force_ask", f"access to protected path {hit} requires confirmation")
    emit("allow", "worker file read allowed")

for p in paths:
    dev_err = check_blocking_device_or_non_regular(p)
    if dev_err:
        emit("deny", dev_err)
    hit = hits_protected(p)
    if hit:
        emit("force_ask", f"access to protected path {hit} requires confirmation")

emit("allow", "tool allowed")
`

// RenderChiefGuardScript generates an executable PreToolUse guard script for
// Chief's isolated chief-home directory.
func RenderChiefGuardScript(cfg ChiefHookScriptConfig) string {
	if strings.TrimSpace(cfg.BinaryPath) != "" {
		var args []string
		args = append(args, shellQuote(cfg.BinaryPath), "guard-hook", "--role", "chief")
		if cfg.ChiefHome != "" {
			args = append(args, "--chief-home", shellQuote(cfg.ChiefHome))
		}
		if cfg.SpacesDir != "" {
			args = append(args, "--spaces-dir", shellQuote(cfg.SpacesDir))
		}
		if cfg.RexBotsHome != "" {
			args = append(args, "--home", shellQuote(cfg.RexBotsHome))
		}
		return fmt.Sprintf(`#!/bin/sh
set -u
if [ -x %s ]; then
  exec %s
fi
printf '{"decision":"force_ask","reason":"rex-bots guard binary unavailable"}\n'
exit 0
`, shellQuote(cfg.BinaryPath), strings.Join(args, " "))
	}

	return fmt.Sprintf(`#!/bin/sh
set -u
export REX_BOTS_CHIEF_HOME=%s
export REX_BOTS_SPACES_DIR=%s
export REX_BOTS_GUARD_HOME=%s

if command -v python3 >/dev/null 2>&1; then
  exec python3 -c %s
fi

printf '{"decision":"force_ask","reason":"python3 unavailable for standalone guard script"}\n'
exit 0
`, shellQuote(cfg.ChiefHome), shellQuote(cfg.SpacesDir), shellQuote(cfg.RexBotsHome), shellQuote(chiefGuardPython))
}

const chiefGuardPython = `import json, os, re, shlex, stat, sys, tempfile

_OSC7_RE = re.compile(r'\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)?')
_OSC8_RE = re.compile(r'\x9d[^\x07\x1b\x9c]*(?:\x07|\x1b\\|\x9c)?')
_APC7_RE = re.compile(r'\x1b[_P^X][^\x07\x1b]*(?:\x07|\x1b\\)?')
_APC8_RE = re.compile(r'[\x9f\x90\x9e\x98][^\x07\x1b\x9c]*(?:\x07|\x1b\\|\x9c)?')
_CSI7_RE = re.compile(r'\x1b\[[0-?]*[ -/]*[@-~]')
_CSI8_RE = re.compile(r'\x9b[0-?]*[ -/]*[@-~]')
_ESC2_RE = re.compile(r'\x1b[@-Z\\\-_]')
_CTRL_BIDI_RE = re.compile(r'[\x00-\x08\x0b-\x1f\x7f-\x9f\u202a-\u202e\u2066-\u2069]')

def sanitize_terminal_text(s):
    if not s:
        return ""
    s = _OSC7_RE.sub("", s)
    s = _OSC8_RE.sub("", s)
    s = _APC7_RE.sub("", s)
    s = _APC8_RE.sub("", s)
    s = _CSI7_RE.sub("", s)
    s = _CSI8_RE.sub("", s)
    s = _ESC2_RE.sub("", s)
    return _CTRL_BIDI_RE.sub("", s)

def emit(decision, reason):
    sys.stdout.write(json.dumps({"decision": decision, "reason": sanitize_terminal_text(reason)}) + "\n")
    sys.exit(0)

try:
    payload = json.load(sys.stdin)
except Exception:
    emit("force_ask", "invalid PreToolUse JSON payload")

chief_home = os.path.realpath(os.environ.get("REX_BOTS_CHIEF_HOME") or "") if os.environ.get("REX_BOTS_CHIEF_HOME") else ""
spaces_dir = os.path.realpath(os.environ.get("REX_BOTS_SPACES_DIR") or "") if os.environ.get("REX_BOTS_SPACES_DIR") else ""
rexbots_home = os.path.realpath(os.environ.get("REX_BOTS_GUARD_HOME") or "") if os.environ.get("REX_BOTS_GUARD_HOME") else ""

event_name = (payload.get("hookEventName") or "").strip().lower()
if event_name == "sessionstart":
    parent_id = (payload.get("parentConversationId") or "").strip()
    conv_id = (payload.get("conversationId") or "").strip().lower()
    uuid_re = re.compile(r'[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}')
    if not parent_id and chief_home and uuid_re.fullmatch(conv_id):
        conv_file = os.path.join(chief_home, ".conversation-id")
        try:
            exists = os.path.lexists(conv_file)
            should_write = False
            if not exists:
                should_write = True
            elif not os.path.islink(conv_file):
                with open(conv_file, "r", encoding="utf-8") as f:
                    existing = f.read().strip().lower()
                    if not uuid_re.fullmatch(existing):
                        should_write = True
            if should_write:
                os.makedirs(chief_home, mode=0o700, exist_ok=True)
                fd, tmp_path = tempfile.mkstemp(prefix="..conversation-id.tmp-", dir=chief_home)
                try:
                    os.fchmod(fd, 0o600)
                    os.write(fd, (conv_id + "\n").encode("utf-8"))
                    os.fsync(fd)
                finally:
                    os.close(fd)
                if not exists:
                    try:
                        os.link(tmp_path, conv_file)
                    except FileExistsError:
                        pass
                    finally:
                        try:
                            os.unlink(tmp_path)
                        except OSError:
                            pass
                else:
                    os.replace(tmp_path, conv_file)
        except Exception:
            pass
    sys.stdout.write("{}\n")
    sys.exit(0)

tc = payload.get("toolCall") or {}
tool = (tc.get("name") or "").strip().lower()
args = tc.get("args") or {}
cwd = payload.get("cwd") or chief_home
home = os.path.realpath(os.path.expanduser("~"))

protected_rel = [".ssh", ".aws", ".gnupg", ".config/rex", ".gemini", ".local/share/rex-bots"]
protected_roots = [os.path.realpath(os.path.join(home, r)) for r in protected_rel]
if rexbots_home and rexbots_home not in protected_roots:
    protected_roots.append(rexbots_home)

def within(p, d):
    if not p or not d:
        return False
    p = os.path.normpath(p)
    d = os.path.normpath(d)
    return p == d or p.startswith(d + os.sep)

def resolve_p(p):
    if not p or p.startswith("http://") or p.startswith("https://"):
        return ""
    p = p.replace("${HOME}", home).replace("$HOME", home)
    p = os.path.expanduser(p)
    if not os.path.isabs(p) and cwd:
        p = os.path.join(cwd, p)
    return os.path.realpath(p) if os.path.isabs(p) else ""

def is_guard_file(p):
    if not chief_home or not p:
        return False
    rp = resolve_p(p)
    return rp in (
        os.path.join(chief_home, ".agents", "hooks.json"),
        os.path.join(chief_home, ".agents", "rexbots-chief-guard.sh"),
    )

def is_space_context(rp):
    if not spaces_dir or not within(rp, spaces_dir):
        return False
    rel = os.path.relpath(rp, spaces_dir)
    parts = rel.split(os.sep)
    return len(parts) == 2 and parts[1] == "context.md"

blocking_device_paths = {
    "/dev/zero", "/dev/random", "/dev/urandom", "/dev/tty", "/dev/full",
    "/dev/stdin", "/dev/stdout", "/dev/stderr", "/dev/fd/0", "/dev/fd/1", "/dev/fd/2",
}
safe_env_examples = {
    ".env.example", ".env.sample", ".env.template", ".env.dist", ".env.defaults",
}

def check_blocking_device_or_non_regular(p):
    if not p:
        return None
    raw = p.strip()
    if not raw or raw == "/dev/null":
        return None
    rp = resolve_p(raw)
    for cand in (raw, rp):
        if not cand:
            continue
        norm = os.path.normpath(cand).replace("\\", "/")
        if norm == "/dev/null":
            continue
        if norm in blocking_device_paths:
            return f"access to blocking/infinite device path {norm} is forbidden"
        if norm.startswith("/proc/"):
            parts = norm[len("/proc/"):].split("/")
            if len(parts) == 3 and parts[0] and parts[1] == "fd" and parts[2] in ("0", "1", "2"):
                return f"access to blocking/infinite device path {norm} is forbidden"
    if rp and os.path.normpath(rp) != "/dev/null":
        try:
            st = os.stat(rp)
        except OSError:
            st = None
        if st is not None and not stat.S_ISDIR(st.st_mode):
            m = st.st_mode
            if stat.S_ISFIFO(m):
                return f"access to non-regular file (named pipe (FIFO)) {raw!r} is forbidden"
            if stat.S_ISSOCK(m):
                return f"access to non-regular file (Unix domain socket) {raw!r} is forbidden"
            if stat.S_ISBLK(m) or stat.S_ISCHR(m):
                return f"access to non-regular file (device file) {raw!r} is forbidden"
    return None

def match_sensitive_path(raw, rp):
    for cand in (rp, raw):
        if not cand or cand.startswith(("http://", "https://")):
            continue
        norm = os.path.normpath(cand.strip()).replace("\\", "/")
        if not norm or norm in (".", "/"):
            continue
        parts = [seg for seg in norm.split("/") if seg]
        if not parts:
            continue
        for seg in parts:
            low = seg.lower()
            if low == ".ssh":
                return "**/.ssh/**"
            if low == ".aws":
                return "**/.aws/**"
            if low == ".gnupg":
                return "**/.gnupg/**"
            if low == ".kube":
                return "**/.kube/**"
        base = parts[-1].lower()
        if base == ".env":
            return "**/.env"
        if base == ".npmrc":
            return "**/.npmrc"
        if base == "id_rsa":
            return "**/id_rsa"
        if base == "id_ed25519":
            return "**/id_ed25519"
        if base == "id_dsa":
            return "**/id_dsa"
        if base == "id_ecdsa":
            return "**/id_ecdsa"
        if base.startswith(".env.") and len(base) > 5 and base not in safe_env_examples:
            return "**/.env.*"
        for ext in (".key", ".pem", ".p12", ".pfx"):
            if base.endswith(ext) and len(base) > len(ext):
                return "**/*" + ext
    return None

def hits_protected(p):
    if not p:
        return None
    rp = resolve_p(p)
    sens = match_sensitive_path(p, rp)
    if sens:
        return sens
    if (chief_home and within(rp, chief_home)) or (spaces_dir and within(rp, spaces_dir)):
        return None
    for root in protected_roots:
        if within(rp, root):
            return root
    return None

def has_shell_meta(cmd):
    in_s = False
    in_d = False
    esc = False
    for i, ch in enumerate(cmd):
        if esc:
            esc = False
            continue
        if ch == "\\" and not in_s:
            esc = True
            continue
        if ch == "'" and not in_d:
            in_s = not in_s
            continue
        if ch == '"' and not in_s:
            in_d = not in_d
            continue
        if in_s:
            continue
        if ch == "\x60" or (ch == "$" and i + 1 < len(cmd) and cmd[i + 1] == "("):
            return True
        if not in_d and ch in ";|&><(){}\n\r":
            return True
    return in_s or in_d

write_tools = {
    "write_file", "edit_file", "write_to_file", "replace_file_content",
    "multi_replace_file_content", "create_file", "delete_file", "apply_patch", "patch_file",
}

if tool in ("run_command", "bash", "shell"):
    cmd = ""
    for k in ("CommandLine", "commandLine", "command", "cmd"):
        if isinstance(args.get(k), str) and args.get(k).strip():
            cmd = args[k].strip()
            break
    if not has_shell_meta(cmd):
        try:
            toks = shlex.split(cmd)
        except Exception:
            toks = []
        if len(toks) >= 2 and os.path.basename(toks[0]) == "rex-bots" and toks[1] == "chief-ctl":
            emit("allow", "allowed chief-ctl control command")
    if chief_home and (".agents/hooks.json" in cmd or ".agents/rexbots-chief-guard.sh" in cmd):
        if re.search(r'(>|rm\b|mv\b|cp\b|tee\b|sed\b|chmod\b|truncate\b)', cmd):
            emit("deny", "chief cannot modify its own PreToolUse guard files")
    if re.search(r'(^|[;&|\s(\{])rm\s+[^\n]*(-[a-zA-Z]*r[a-zA-Z]*f|-[a-zA-Z]*f[a-zA-Z]*r|--recursive\s+--force|--force\s+--recursive)\s+(/(\*|\s|$)|/etc(\s|$)|/private/etc(\s|$)|~(/|\*|\s|$)|\$HOME(\b|/|\*)|\$\{HOME\})', cmd):
        emit("deny", "catastrophic destructive rm command is forbidden")
    if re.search(r'(>|>>|\b(rm|mv|cp|mkdir|touch|tee|chmod|chown|patch)\b|\bgit(\s+(-C|-c)\s+\S+|\s+--[a-z-]+(=\S+)?)*\s+(add|commit|checkout|switch|restore|apply|am|cherry-pick|stash|rm|mv|branch|tag|reset|clean|merge|rebase|push|pull)\b)', cmd):
        emit("deny", "Chief must delegate repo edits to a worktree worker")
    try:
        toks = shlex.split(cmd)
    except Exception:
        toks = cmd.split()
    for t in toks:
        dev_err = check_blocking_device_or_non_regular(t)
        if dev_err:
            emit("deny", dev_err)
        hit = hits_protected(t)
        if hit:
            emit("force_ask", f"command accesses protected path {hit}")
    emit("force_ask", "non-chief-ctl shell command by Chief requires confirmation")

path_keys = ("Path", "path", "TargetFile", "targetFile", "target_file", "AbsolutePath", "absolutePath", "absolute_path", "DirectoryPath", "directoryPath", "directory_path", "SearchPath", "searchPath", "search_path", "FilePath", "filePath", "file_path")
paths = [args[k] for k in path_keys if isinstance(args.get(k), str) and args[k].strip()]

if tool in write_tools:
    if not paths:
        emit("deny", "Chief must delegate repo edits to a worktree worker")
    for p in paths:
        dev_err = check_blocking_device_or_non_regular(p)
        if dev_err:
            emit("deny", dev_err)
        if is_guard_file(p):
            emit("deny", "chief cannot modify its own PreToolUse guard files")
        rp = resolve_p(p)
        if not ((chief_home and within(rp, chief_home)) or is_space_context(rp)):
            emit("deny", "Chief must delegate repo edits to a worktree worker")
    emit("allow", "chief write within allowed paths")

for p in paths:
    dev_err = check_blocking_device_or_non_regular(p)
    if dev_err:
        emit("deny", dev_err)
    hit = hits_protected(p)
    if hit:
        emit("force_ask", f"access to protected path {hit} requires confirmation")

emit("allow", "tool allowed")
`

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
