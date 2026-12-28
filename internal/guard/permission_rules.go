package guard

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	ToolClassRead    = "read"
	ToolClassWrite   = "write"
	ToolClassCommand = "command"

	MatchKindPathPrefix = "path_prefix"
	MatchKindExactPath  = "exact_path"
	MatchKindCmdSegment = "cmd_segment"
)

// PermissionRule represents a normalized, deterministic allow rule scoped to a
// space or dispatch. Rules are strictly evaluated AFTER the unbypassable
// high-risk blacklist (IsHardBlockedFromRule).
type PermissionRule struct {
	ID           string `json:"id,omitempty"`
	Scope        string `json:"scope"` // "space" | "dispatch" | "global"
	SpaceID      string `json:"space_id,omitempty"`
	DispatchID   string `json:"dispatch_id,omitempty"`
	ToolClass    string `json:"tool_class"` // "read" | "write" | "command"
	MatchKind    string `json:"match_kind"` // "path_prefix" | "exact_path" | "cmd_segment"
	Pattern      string `json:"pattern"`
	ResolvedPath string `json:"resolved_path,omitempty"` // Canonical realpath recorded at rule creation for symlink TOCTOU verification.
	Signature    string `json:"signature"`
	Decision     string `json:"decision,omitempty"` // "allow"
	Reason       string `json:"reason,omitempty"`
}

// RuleSignature is the deterministic, canonical rule specification derived from
// a safe-to-remember WorkerPermissionInput (driving "[A] Allow similar (space)").
type RuleSignature struct {
	ToolClass    string `json:"tool_class"`
	MatchKind    string `json:"match_kind"`
	Pattern      string `json:"pattern"`
	ResolvedPath string `json:"resolved_path,omitempty"`
	Signature    string `json:"signature"`
	Label        string `json:"label"`
}

type workerEvalCtx struct {
	toolName        string
	toolClass       string
	rawArgs         json.RawMessage
	home            string
	wsRoot          string
	cwd             string
	appDataDir      string
	sessionBrainDir string
	rexBotsHome     string
	protectedRoots  []string
	allowedSubpaths []string
}

func buildWorkerEvalCtx(in WorkerPermissionInput) (workerEvalCtx, bool, string) {
	toolName := strings.ToLower(strings.TrimSpace(in.ToolName))
	if toolName == "" {
		return workerEvalCtx{}, false, "empty tool name"
	}

	toolClass := classifyTool(toolName)
	if toolClass == "" {
		return workerEvalCtx{}, false, fmt.Sprintf("unknown tool %q cannot be allowlisted", toolName)
	}

	rawTrimmed := strings.TrimSpace(in.ToolArgsJSON)
	if rawTrimmed == "" || !json.Valid([]byte(rawTrimmed)) {
		return workerEvalCtx{}, false, "missing or invalid tool args JSON"
	}
	rawArgs := json.RawMessage(rawTrimmed)

	rcfg := RuleConfig{
		HomeDir:     strings.TrimSpace(in.HomeDir),
		RexBotsHome: strings.TrimSpace(in.RexBotsHome),
	}
	home := rcfg.resolvedHome()
	wsRoot := ""
	if wt := strings.TrimSpace(in.WorktreeRoot); wt != "" {
		wsRoot = resolveCandidatePath(wt, home, "")
		rcfg.AllowedSubpaths = append(rcfg.AllowedSubpaths, wt)
	}
	appDataDir := resolveAppDataDir(in.AppDataDir, home)
	if appDataDir != "" && appDataDir != string(filepath.Separator) && appDataDir != home {
		rcfg.ProtectedPaths = append(rcfg.ProtectedPaths, appDataDir)
	}
	sessionBrainDir := resolveSessionBrainDir(appDataDir, in.ConversationID, home)
	if sessionBrainDir != "" {
		rcfg.AllowedSubpaths = append(rcfg.AllowedSubpaths, sessionBrainDir)
	}

	cwd := strings.TrimSpace(in.WorktreeRoot)
	if argCWD := extractCWDArg(rawArgs); argCWD != "" {
		resolvedArgCWD := resolveCandidatePath(argCWD, home, cwd)
		inAllowedCWD := (wsRoot != "" && isWithinDir(resolvedArgCWD, wsRoot)) ||
			(sessionBrainDir != "" && isWithinDir(resolvedArgCWD, sessionBrainDir))
		if !inAllowedCWD {
			return workerEvalCtx{}, false, "command working directory escapes worktree boundary"
		}
		cwd = resolvedArgCWD
	}

	return workerEvalCtx{
		toolName:        toolName,
		toolClass:       toolClass,
		rawArgs:         rawArgs,
		home:            home,
		wsRoot:          wsRoot,
		cwd:             cwd,
		appDataDir:      appDataDir,
		sessionBrainDir: sessionBrainDir,
		rexBotsHome:     strings.TrimSpace(in.RexBotsHome),
		protectedRoots:  rcfg.protectedRoots(),
		allowedSubpaths: rcfg.allowedSubpaths(),
	}, true, ""
}

func classifyTool(toolName string) string {
	if _, ok := readFileTools[toolName]; ok {
		return ToolClassRead
	}
	if _, ok := writeFileTools[toolName]; ok {
		return ToolClassWrite
	}
	if toolName == "run_command" || toolName == "bash" || toolName == "shell" {
		return ToolClassCommand
	}
	return ""
}

func (ec workerEvalCtx) isWorkerGuardFile(target string) bool {
	if ec.wsRoot == "" || strings.TrimSpace(target) == "" {
		return false
	}
	resolved := resolveCandidatePath(target, ec.home, ec.cwd)
	if resolved == "" {
		return false
	}
	agentsDir := filepath.Join(ec.wsRoot, ".agents")
	if isWithinDir(resolved, agentsDir) {
		return true
	}
	claudeDir := filepath.Join(ec.wsRoot, ".claude")
	return resolved == filepath.Join(claudeDir, "settings.json") ||
		resolved == filepath.Join(claudeDir, "rexbots-guard.sh")
}

func (ec workerEvalCtx) hitsProtected(target string, isRead bool) (bool, string) {
	if isRead && isWorkerReadableAllowlistedPath(target, ec.home, ec.cwd, ec.rexBotsHome, ec.appDataDir) {
		return false, ""
	}
	return matchProtectedPath(target, ec.home, ec.cwd, ec.protectedRoots, ec.allowedSubpaths)
}

func (ec workerEvalCtx) isSystemCriticalWrite(target string) bool {
	resolved := resolveCandidatePath(target, ec.home, ec.cwd)
	if resolved == "" {
		return true
	}
	for root := range catastrophicRoots {
		if root == "/" || root == "/Users" || root == "/Volumes" || root == "/var" || root == "/private/var" || root == "/private" {
			if resolved == root {
				return true
			}
			continue
		}
		if isWithinDir(resolved, root) {
			return true
		}
	}
	return false
}

// IsHardBlockedFromRule reports whether a permission request hits the
// unbypassable high-risk blacklist. Hard-blocked operations MUST NEVER be
// auto-allowed by space/dispatch permission rules and MUST NOT offer
// "[A] Allow similar (space)" in the UI.
func IsHardBlockedFromRule(in WorkerPermissionInput) (bool, string) {
	ec, ok, reason := buildWorkerEvalCtx(in)
	if !ok {
		return true, reason
	}

	switch ec.toolClass {
	case ToolClassRead:
		paths := extractPathArgs(ec.rawArgs)
		if len(paths) == 0 {
			return true, "read tool has no path arguments"
		}
		for _, p := range paths {
			if v, blocked := evaluateDeviceOrNonRegularPath(p, ec.home, ec.cwd); blocked {
				return true, v.Reason
			}
			if hit, label := ec.hitsProtected(p, true); hit {
				return true, SanitizeTerminalText(fmt.Sprintf("protected path %s is hard-blocked from permission rules", label))
			}
		}
		return false, ""

	case ToolClassWrite:
		paths := extractPathArgs(ec.rawArgs)
		if len(paths) == 0 {
			return true, "write tool has no path arguments"
		}
		for _, p := range paths {
			if v, blocked := evaluateDeviceOrNonRegularPath(p, ec.home, ec.cwd); blocked {
				return true, v.Reason
			}
			if ec.isWorkerGuardFile(p) {
				return true, "guard hook files cannot be modified"
			}
			if hit, label := ec.hitsProtected(p, false); hit {
				return true, SanitizeTerminalText(fmt.Sprintf("protected path %s is hard-blocked from permission rules", label))
			}
			if ec.isSystemCriticalWrite(p) {
				return true, SanitizeTerminalText(fmt.Sprintf("system critical path %q is hard-blocked from permission rules", p))
			}
		}
		return false, ""

	case ToolClassCommand:
		cmd := strings.TrimSpace(extractCommandArg(ec.rawArgs))
		if cmd == "" {
			return true, "empty command"
		}
		if commandTouchesGuardFiles(cmd, ec.isWorkerGuardFile) {
			return true, "guard hook files cannot be modified"
		}
		rcfg := RuleConfig{
			HomeDir:         strings.TrimSpace(in.HomeDir),
			RexBotsHome:     ec.rexBotsHome,
			WorkspaceRoot:   strings.TrimSpace(in.WorktreeRoot),
			CWD:             ec.cwd,
			ProtectedPaths:  nil,
			AllowedSubpaths: ec.allowedSubpaths,
		}
		if ec.appDataDir != "" && ec.appDataDir != string(filepath.Separator) && ec.appDataDir != ec.home {
			rcfg.ProtectedPaths = append(rcfg.ProtectedPaths, ec.appDataDir)
		}
		// Any command denied or force-asked by the deterministic command engine
		// (git push/rebase/reset --hard/clean -fd/non-ff merge, gh pr merge/comment,
		// sudo, rm -rf outside workspace/root, chmod/chown outside workspace,
		// external HTTP writes, protected path access) is hard-blocked from rules.
		if v := EvaluateCommand(cmd, rcfg); v.Decision != DecisionAllow {
			return true, v.Reason
		}

		segs := parseShellSegments(cmd)
		if len(segs) == 0 {
			return true, "empty parsed command"
		}
		for _, seg := range segs {
			if hasUnsafeLeadingEnv(seg.tokens) {
				return true, "unsafe environment variable override is hard-blocked"
			}
			for _, r := range seg.redirects {
				if r != "/dev/null" {
					if hit, label := ec.hitsProtected(r, false); hit {
						return true, fmt.Sprintf("redirect to protected path %s is hard-blocked", label)
					}
					if ec.isSystemCriticalWrite(r) {
						return true, fmt.Sprintf("redirect to system path %q is hard-blocked", r)
					}
				}
			}
			args := stripLeadingWrappers(seg.tokens)
			if len(args) == 0 {
				return true, "empty command segment"
			}
			cmdName := filepath.Base(args[0])
			rest := args[1:]

			if blocked, why := isHardBlockedCommandSegment(cmdName, rest, ec); blocked {
				return true, why
			}
		}
		return false, ""
	}

	return true, "unsupported tool class"
}

func isHardBlockedCommandSegment(cmdName string, rest []string, ec workerEvalCtx) (bool, string) {
	switch cmdName {
	case "rm":
		// Even in-worktree `rm -rf` is never eligible for space allow-similar rules.
		if hasRecursiveForceRM(rest) {
			return true, "rm -rf is hard-blocked from permission rules"
		}
	case "sudo", "su", "doas", "eval", "exec", "dd", "mkfs", "diskutil", "shutdown", "reboot":
		return true, fmt.Sprintf("privileged/destructive command %q is hard-blocked", cmdName)
	case "sh", "bash", "zsh":
		if _, hasDashC := extractShellDashC(rest); hasDashC {
			return true, "inline shell -c execution is hard-blocked from permission rules"
		}
	case "python", "python3":
		for _, a := range rest {
			if a == "--" {
				break
			}
			if a == "-c" || a == "-m" || (strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsAny(a[1:], "cm")) {
				return true, "inline python -c/-m execution is hard-blocked from permission rules"
			}
		}
	case "node":
		for _, a := range rest {
			if a == "--" {
				break
			}
			if a == "-e" || a == "--eval" || a == "-p" || a == "--print" ||
				a == "-r" || a == "--require" || a == "--import" ||
				strings.HasPrefix(a, "--eval=") || strings.HasPrefix(a, "--require=") || strings.HasPrefix(a, "--import=") {
				return true, "inline node evaluation/preload is hard-blocked from permission rules"
			}
		}
	case "git":
		for _, a := range rest {
			if a == "--" {
				break
			}
			if a == "-c" || strings.HasPrefix(a, "-c") ||
				a == "--config-env" || strings.HasPrefix(a, "--config-env=") ||
				a == "--exec-path" || strings.HasPrefix(a, "--exec-path=") ||
				a == "--upload-pack" || strings.HasPrefix(a, "--upload-pack=") ||
				a == "--exec" || strings.HasPrefix(a, "--exec=") ||
				a == "--no-index" {
				return true, "git config/exec injection flag is hard-blocked from permission rules"
			}
		}
	case "go":
		for _, a := range rest {
			if a == "-exec" || strings.HasPrefix(a, "-exec=") ||
				a == "-toolexec" || strings.HasPrefix(a, "-toolexec=") {
				return true, "go -exec/-toolexec is hard-blocked from permission rules"
			}
		}
	case "find":
		for _, a := range rest {
			switch a {
			case "-delete", "-exec", "-execdir", "-ok", "-okdir", "-fprint", "-fprintf", "-fprint0", "-fls":
				return true, fmt.Sprintf("find %s is hard-blocked from permission rules", a)
			}
		}
	}
	return false, ""
}

func hasRecursiveForceRM(args []string) bool {
	rec, frc := false, false
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "--recursive" {
			rec = true
			continue
		}
		if a == "--force" {
			frc = true
			continue
		}
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 1 {
			if strings.ContainsAny(a[1:], "rR") {
				rec = true
			}
			if strings.ContainsRune(a[1:], 'f') {
				frc = true
			}
		}
	}
	return rec && frc
}

// BuildPermissionRuleSignature derives a deterministic, normalized permission
// rule signature for "[A] Allow similar (space)". Returns ok=false for any
// hard-blocked or non-generalizable operation.
func BuildPermissionRuleSignature(in WorkerPermissionInput) (RuleSignature, bool, string) {
	if blocked, reason := IsHardBlockedFromRule(in); blocked {
		return RuleSignature{}, false, reason
	}
	ec, ok, reason := buildWorkerEvalCtx(in)
	if !ok {
		return RuleSignature{}, false, reason
	}

	switch ec.toolClass {
	case ToolClassRead, ToolClassWrite:
		paths := extractPathArgs(ec.rawArgs)
		if len(paths) == 0 {
			return RuleSignature{}, false, "no path arguments"
		}
		resolved := make([]string, 0, len(paths))
		for _, p := range paths {
			rp := resolveCandidatePath(p, ec.home, ec.cwd)
			if rp == "" {
				return RuleSignature{}, false, "cannot resolve path"
			}
			resolved = append(resolved, rp)
		}

		// Require all paths to share the same parent directory when generalizing.
		parentDir := filepath.Dir(resolved[0])
		sameParent := true
		for _, rp := range resolved[1:] {
			if filepath.Dir(rp) != parentDir {
				sameParent = false
				break
			}
		}
		if !sameParent {
			return RuleSignature{}, false, "multiple unrelated directories cannot be combined into one rule"
		}

		// Never generalize a root or bare home directory (e.g. "/" or "$HOME").
		if isOverlyBroadRuleDir(parentDir, ec.home) {
			if len(resolved) != 1 {
				return RuleSignature{}, false, "cannot generalize broad directory"
			}
			pat := resolved[0]
			sig := fmt.Sprintf("%s:%s:%s", ec.toolClass, MatchKindExactPath, pat)
			return RuleSignature{
				ToolClass:    ec.toolClass,
				MatchKind:    MatchKindExactPath,
				Pattern:      pat,
				ResolvedPath: pat,
				Signature:    sig,
				Label:        SanitizeApprovalTitle(fmt.Sprintf("%s %s", ec.toolClass, filepath.Base(pat))),
			}, true, ""
		}

		// When all files share a clear config extension (e.g. .plist/.yml/.yaml),
		// scope the directory pattern to that extension for tighter least-privilege.
		ext := strings.ToLower(filepath.Ext(resolved[0]))
		sameExt := ext != "" && isScopedConfigExt(ext)
		for _, rp := range resolved[1:] {
			if strings.ToLower(filepath.Ext(rp)) != ext {
				sameExt = false
				break
			}
		}

		cleanDir := filepath.Clean(parentDir)
		pat := cleanDir + string(filepath.Separator)
		if sameExt {
			pat = filepath.Join(cleanDir, "*"+ext)
		}
		sig := fmt.Sprintf("%s:%s:%s", ec.toolClass, MatchKindPathPrefix, pat)
		labelDir := filepath.Base(cleanDir)
		label := fmt.Sprintf("%s %s/", ec.toolClass, labelDir)
		if sameExt {
			label = fmt.Sprintf("%s %s/*%s", ec.toolClass, labelDir, ext)
		}
		return RuleSignature{
			ToolClass:    ec.toolClass,
			MatchKind:    MatchKindPathPrefix,
			Pattern:      pat,
			ResolvedPath: cleanDir,
			Signature:    sig,
			Label:        SanitizeApprovalTitle(label),
		}, true, ""

	case ToolClassCommand:
		cmd := strings.TrimSpace(extractCommandArg(ec.rawArgs))
		segs := parseShellSegments(cmd)
		if len(segs) == 0 {
			return RuleSignature{}, false, "empty command"
		}
		isSafeRedir := ec.makeSafeRedirectFunc(nil)
		isSafeRead := ec.makeSafeReadFunc(nil)

		var segKeys []string
		seen := make(map[string]struct{})
		for _, seg := range segs {
			if isAutoAllowSafeSegment(seg, ec.home, ec.cwd, ec.wsRoot, ec.sessionBrainDir, isSafeRedir, isSafeRead) {
				continue
			}
			key, ok, why := extractCommandSegmentRuleKey(seg, ec)
			if !ok {
				return RuleSignature{}, false, why
			}
			if _, dup := seen[key]; !dup {
				seen[key] = struct{}{}
				segKeys = append(segKeys, key)
			}
		}
		if len(segKeys) == 0 {
			// Already fully covered by L1.
			return RuleSignature{}, false, "already covered by L1 auto-allow"
		}
		sort.Strings(segKeys)
		pat := strings.Join(segKeys, ",")
		sig := fmt.Sprintf("%s:%s:%s", ToolClassCommand, MatchKindCmdSegment, pat)
		return RuleSignature{
			ToolClass: ToolClassCommand,
			MatchKind: MatchKindCmdSegment,
			Pattern:   pat,
			Signature: sig,
			Label:     SanitizeApprovalTitle(fmt.Sprintf("run %s", strings.Join(segKeys, " + "))),
		}, true, ""
	}

	return RuleSignature{}, false, "unsupported tool class"
}

func isOverlyBroadRuleDir(dir, home string) bool {
	d := filepath.Clean(dir)
	if d == "" || d == "/" || d == "." {
		return true
	}
	if _, bad := catastrophicRoots[d]; bad {
		return true
	}
	if home != "" {
		rh := resolveCandidatePath(home, home, "")
		if d == rh || d == filepath.Join(rh, "Library") || d == filepath.Join(rh, ".local") || d == filepath.Join(rh, ".local", "share") {
			return true
		}
	}
	if d == "/tmp" || d == "/private/tmp" {
		return true
	}
	return false
}

func isScopedConfigExt(ext string) bool {
	switch ext {
	case ".plist", ".yml", ".yaml", ".toml", ".json", ".conf", ".ini":
		return true
	default:
		return false
	}
}

// extractCommandSegmentRuleKey returns a canonical "<cmd>:<subcmd>" rule key
// for a non-L1 shell segment, rejecting segments with unsafe flags or
// out-of-bounds path arguments.
func extractCommandSegmentRuleKey(seg shellSegment, ec workerEvalCtx) (string, bool, string) {
	if hasUnsafeLeadingEnv(seg.tokens) {
		return "", false, "unsafe env assignment"
	}
	args := stripLeadingWrappers(seg.tokens)
	if len(args) == 0 {
		return "", false, "empty segment"
	}
	cmdName := filepath.Base(args[0])
	rest := args[1:]

	// Disallow generalizing raw interpreters or unknown arbitrary scripts into cmd_segment rules.
	switch cmdName {
	case "sh", "bash", "zsh", "python", "python3", "node", "perl", "ruby", "curl", "wget":
		return "", false, fmt.Sprintf("command %q cannot be generalized as a cmd_segment rule", cmdName)
	}

	// Ensure package managers cannot redirect install roots outside the worktree.
	switch cmdName {
	case "npm", "pnpm", "yarn", "bun":
		for _, a := range rest {
			if a == "--prefix" || strings.HasPrefix(a, "--prefix=") ||
				a == "-C" || (strings.HasPrefix(a, "-C") && len(a) > 2) ||
				a == "--dir" || strings.HasPrefix(a, "--dir=") ||
				a == "-g" || a == "--global" {
				return "", false, "global or out-of-worktree package manager flag cannot be allowlisted"
			}
		}
		if ec.wsRoot == "" || !allPathArgsWithin(rest, ec.home, ec.cwd, ec.wsRoot, "") {
			return "", false, "package manager path argument outside worktree"
		}
	default:
		if ec.wsRoot == "" || !allPathArgsWithin(rest, ec.home, ec.cwd, ec.wsRoot, ec.sessionBrainDir) {
			return "", false, fmt.Sprintf("command %q has path argument outside worktree", cmdName)
		}
	}

	sub := ""
	for _, a := range rest {
		if a == "--" {
			break
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		if looksLikePathToken(a) {
			break
		}
		sub = strings.ToLower(strings.TrimSpace(a))
		break
	}
	if sub == "" {
		return "", false, fmt.Sprintf("command %q lacks deterministic subcommand", cmdName)
	}
	return cmdName + ":" + sub, true, ""
}

// EvaluateWorkerPermissionWithRules evaluates a Worker ACP permission request
// against:
//  1. L1 global fail-closed auto-allow (EvaluateWorkerPermissionAutoAllow)
//  2. Unbypassable high-risk blacklist (IsHardBlockedFromRule) — hard fail-closed
//  3. Space / dispatch scoped PermissionRules (fail-closed if any path or shell
//     segment fails to match).
func EvaluateWorkerPermissionWithRules(in WorkerPermissionInput, rules []PermissionRule) (bool, string, string) {
	// Layer 1: global deterministic safe allowlist.
	if ok, reason := EvaluateWorkerPermissionAutoAllow(in); ok {
		return true, reason, ""
	}

	// Layer 2 (unbypassable): hard-blocked high-risk blacklist.
	if blocked, _ := IsHardBlockedFromRule(in); blocked {
		return false, "", ""
	}

	if len(rules) == 0 {
		return false, "", ""
	}

	ec, ok, _ := buildWorkerEvalCtx(in)
	if !ok {
		return false, "", ""
	}

	activeRules := make([]PermissionRule, 0, len(rules))
	for _, r := range rules {
		dec := strings.ToLower(strings.TrimSpace(r.Decision))
		if dec != "" && dec != string(DecisionAllow) {
			continue
		}
		activeRules = append(activeRules, r)
	}
	if len(activeRules) == 0 {
		return false, "", ""
	}

	switch ec.toolClass {
	case ToolClassRead:
		paths := extractPathArgs(ec.rawArgs)
		if len(paths) == 0 {
			return false, "", ""
		}
		isSafeRead := ec.makeSafeReadFunc(nil)
		var matchedID string
		for _, p := range paths {
			if isSafeRead(p) {
				continue
			}
			id, hit := matchPathRules(p, ToolClassRead, ec, activeRules)
			if !hit {
				return false, "", ""
			}
			if matchedID == "" {
				matchedID = id
			}
		}
		return true, "matched space permission rule for read", matchedID

	case ToolClassWrite:
		paths := extractPathArgs(ec.rawArgs)
		if len(paths) == 0 {
			return false, "", ""
		}
		var matchedID string
		for _, p := range paths {
			rp := resolveCandidatePath(p, ec.home, ec.cwd)
			if rp == "" {
				return false, "", ""
			}
			if (ec.wsRoot != "" && isWithinDir(rp, ec.wsRoot)) ||
				(ec.sessionBrainDir != "" && isWithinDir(rp, ec.sessionBrainDir)) {
				continue
			}
			id, hit := matchPathRules(p, ToolClassWrite, ec, activeRules)
			if !hit {
				return false, "", ""
			}
			if matchedID == "" {
				matchedID = id
			}
		}
		return true, "matched space permission rule for write", matchedID

	case ToolClassCommand:
		cmd := strings.TrimSpace(extractCommandArg(ec.rawArgs))
		segs := parseShellSegments(cmd)
		if len(segs) == 0 {
			return false, "", ""
		}
		isSafeRedir := ec.makeSafeRedirectFunc(activeRules)
		isSafeRead := ec.makeSafeReadFunc(activeRules)

		var matchedID string
		for _, seg := range segs {
			if isAutoAllowSafeSegment(seg, ec.home, ec.cwd, ec.wsRoot, ec.sessionBrainDir, isSafeRedir, isSafeRead) {
				continue
			}
			// Verify redirects before accepting segment rule.
			for _, r := range seg.redirects {
				if !isSafeRedir(r) {
					return false, "", ""
				}
			}
			key, ok, _ := extractCommandSegmentRuleKey(seg, ec)
			if !ok {
				return false, "", ""
			}
			id, hit := matchCmdSegmentRules(key, activeRules)
			if !hit {
				return false, "", ""
			}
			if matchedID == "" {
				matchedID = id
			}
		}
		return true, "matched space permission rule for command", matchedID
	}

	return false, "", ""
}

func (ec workerEvalCtx) makeSafeRedirectFunc(rules []PermissionRule) func(string) bool {
	return func(target string) bool {
		if target == "/dev/null" {
			return true
		}
		resolved := resolveCandidatePath(target, ec.home, ec.cwd)
		if resolved == "" {
			return false
		}
		if ec.wsRoot != "" && isWithinDir(resolved, ec.wsRoot) {
			return true
		}
		if ec.sessionBrainDir != "" && isWithinDir(resolved, ec.sessionBrainDir) {
			return true
		}
		if len(rules) > 0 {
			_, hit := matchPathRules(target, ToolClassWrite, ec, rules)
			return hit
		}
		return false
	}
}

func (ec workerEvalCtx) makeSafeReadFunc(rules []PermissionRule) func(string) bool {
	return func(tok string) bool {
		resolved := resolveCandidatePath(tok, ec.home, ec.cwd)
		if resolved == "" {
			return false
		}
		if ec.wsRoot != "" && isWithinDir(resolved, ec.wsRoot) {
			return true
		}
		if ec.sessionBrainDir != "" && isWithinDir(resolved, ec.sessionBrainDir) {
			return true
		}
		if isWorkerReadableAllowlistedPath(tok, ec.home, ec.cwd, ec.rexBotsHome, ec.appDataDir) {
			return true
		}
		if len(rules) > 0 {
			_, hit := matchPathRules(tok, ToolClassRead, ec, rules)
			return hit
		}
		return false
	}
}

func isLeafSymlink(raw, home, cwd string) bool {
	p := strings.TrimSpace(raw)
	if p == "" || strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://") {
		return false
	}
	if rel, ok := stripHomeVarPrefix(p); ok {
		if home == "" {
			return false
		}
		p = filepath.Join(home, rel)
	} else if !filepath.IsAbs(p) {
		if cwd == "" {
			return false
		}
		p = filepath.Join(cwd, p)
	}
	info, err := os.Lstat(filepath.Clean(p))
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeSymlink != 0
}

func matchPathRules(target, wantToolClass string, ec workerEvalCtx, rules []PermissionRule) (string, bool) {
	if _, blocked := evaluateDeviceOrNonRegularPath(target, ec.home, ec.cwd); blocked {
		return "", false
	}
	// Symlink TOCTOU defense: never reuse a write/edit permission rule through a leaf symlink.
	if wantToolClass == ToolClassWrite && isLeafSymlink(target, ec.home, ec.cwd) {
		return "", false
	}
	resolved := resolveCandidatePath(target, ec.home, ec.cwd)
	if resolved == "" {
		return "", false
	}
	// Never allow symlink escape into protected roots or sensitive files even if a rule matched the symlink path.
	if hit, _ := ec.hitsProtected(resolved, wantToolClass == ToolClassRead); hit {
		return "", false
	}
	for _, r := range rules {
		if strings.ToLower(strings.TrimSpace(r.ToolClass)) != wantToolClass {
			continue
		}
		kind := strings.ToLower(strings.TrimSpace(r.MatchKind))
		pat := strings.TrimSpace(r.Pattern)
		if pat == "" {
			continue
		}
		recordedReal := cleanPath(strings.TrimSpace(r.ResolvedPath))
		switch kind {
		case MatchKindExactPath:
			rPat := resolveCandidatePath(pat, ec.home, "")
			if rPat == "" || resolved != rPat {
				continue
			}
			// Re-verify against recorded canonical realpath to block symlink swaps.
			if recordedReal != "" && (rPat != recordedReal || resolved != recordedReal) {
				continue
			}
			return ruleRefID(r), true
		case MatchKindPathPrefix:
			if matchPathPrefixPatternWithResolved(resolved, pat, recordedReal, ec.home) {
				return ruleRefID(r), true
			}
		}
	}
	return "", false
}

// matchPathPrefixPattern matches resolved (after symlink expansion) against a
// deterministic directory prefix pattern of the form:
//   - "<dir>/" (any file inside <dir>, rejecting overly broad directories)
//   - "<dir>/*.ext" (any file directly or nested under <dir> with extension ".ext")
func matchPathPrefixPattern(resolved, rawPattern, home string) bool {
	return matchPathPrefixPatternWithResolved(resolved, rawPattern, "", home)
}

func matchPathPrefixPatternWithResolved(resolved, rawPattern, recordedResolvedDir, home string) bool {
	pat := strings.TrimSpace(rawPattern)
	if pat == "" {
		return false
	}

	reqExt := ""
	base := filepath.Base(pat)
	dirPart := pat
	if strings.HasPrefix(base, "*.") && len(base) > 2 && !strings.ContainsAny(base[2:], "*?/") {
		reqExt = strings.ToLower(base[1:]) // ".plist"
		dirPart = filepath.Dir(pat)
	}

	resolvedDir := resolveCandidatePath(dirPart, home, "")
	if resolvedDir == "" || isOverlyBroadRuleDir(resolvedDir, home) {
		return false
	}
	// Symlink TOCTOU check: if the approved directory's realpath was recorded at
	// rule creation time, reject if the directory was swapped to a different realpath.
	if recordedResolvedDir != "" && resolvedDir != cleanPath(recordedResolvedDir) {
		return false
	}
	if !isWithinDir(resolved, resolvedDir) || resolved == resolvedDir {
		return false
	}
	if reqExt != "" && strings.ToLower(filepath.Ext(resolved)) != reqExt {
		return false
	}
	return true
}

func matchCmdSegmentRules(segKey string, rules []PermissionRule) (string, bool) {
	want := strings.ToLower(strings.TrimSpace(segKey))
	if want == "" {
		return "", false
	}
	for _, r := range rules {
		if strings.ToLower(strings.TrimSpace(r.ToolClass)) != ToolClassCommand {
			continue
		}
		if strings.ToLower(strings.TrimSpace(r.MatchKind)) != MatchKindCmdSegment {
			continue
		}
		for _, item := range strings.Split(r.Pattern, ",") {
			if strings.ToLower(strings.TrimSpace(item)) == want {
				return ruleRefID(r), true
			}
		}
	}
	return "", false
}

func ruleRefID(r PermissionRule) string {
	if strings.TrimSpace(r.ID) != "" {
		return r.ID
	}
	return r.Signature
}
