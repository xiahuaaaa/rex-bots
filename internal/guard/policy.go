package guard

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// Decision is the PreToolUse verdict recognized by agy hooks.json.
type Decision string

const (
	DecisionAllow    Decision = "allow"
	DecisionForceAsk Decision = "force_ask"
	DecisionDeny     Decision = "deny"
	DecisionAsk      Decision = "ask"
)

func decisionSeverity(d Decision) int {
	switch d {
	case DecisionDeny:
		return 3
	case DecisionForceAsk:
		return 2
	case DecisionAsk:
		return 1
	default:
		return 0
	}
}

// Verdict represents a deterministic policy evaluation result.
type Verdict struct {
	Decision Decision `json:"decision"`
	Reason   string   `json:"reason,omitempty"`
	RuleID   string   `json:"-"`
}

// HookOutput is the strict protojson-compatible stdout payload for agy PreToolUse hooks.
// Only recognized fields ("decision", "reason") may be emitted.
type HookOutput struct {
	Decision Decision `json:"decision"`
	Reason   string   `json:"reason,omitempty"`
}

// ToHookOutput converts a Verdict into a strict HookOutput.
func (v Verdict) ToHookOutput() HookOutput {
	d := v.Decision
	if d == "" {
		d = DecisionForceAsk
	}
	return HookOutput{
		Decision: d,
		Reason:   v.Reason,
	}
}

// PreToolUseInput matches agy's camelCase PreToolUse stdin JSON contract.
type PreToolUseInput struct {
	ConversationID        string         `json:"conversationId,omitempty"`
	WorkspacePaths        []string       `json:"workspacePaths,omitempty"`
	TranscriptPath        string         `json:"transcriptPath,omitempty"`
	ArtifactDirectoryPath string         `json:"artifactDirectoryPath,omitempty"`
	ModelName             string         `json:"modelName,omitempty"`
	LastUserInput         string         `json:"lastUserInput,omitempty"`
	HookEventName         string         `json:"hookEventName,omitempty"`
	CWD                   string         `json:"cwd,omitempty"`
	StepIdx               int            `json:"stepIdx,omitempty"`
	ToolCall              PreToolUseCall `json:"toolCall"`
}

// PreToolUseCall is the toolCall object inside PreToolUseInput.
type PreToolUseCall struct {
	ID   string          `json:"id,omitempty"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args,omitempty"`
}

// RuleConfig configures the deterministic command and path rule engine.
type RuleConfig struct {
	HomeDir              string
	RexBotsHome          string
	WorkspaceRoot        string
	CWD                  string
	ProtectedPaths       []string // Extra sensitive directories/files to protect.
	AllowedSubpaths      []string // Subpaths exempted from broader protected roots (e.g. a worker's own worktree).
	AllowedExternalHosts []string // Hostnames allowed for HTTP POST/PUT/DELETE/PATCH.
}

// WorkerPolicyConfig configures Worker PreToolUse evaluation.
type WorkerPolicyConfig struct {
	WorktreeRoot         string
	ReadOnly             bool
	HomeDir              string
	RexBotsHome          string
	ProtectedPaths       []string
	AllowedExternalHosts []string
}

// ChiefPolicyConfig configures Chief PreToolUse evaluation.
type ChiefPolicyConfig struct {
	ChiefHome       string
	SpacesDir       string
	HomeDir         string
	RexBotsHome     string
	AllowedBinaries []string // Executable names/paths permitted for `chief-ctl`; defaults to "rex-bots".
}

var defaultProtectedRelPaths = []string{
	".ssh",
	".aws",
	".gnupg",
	".config/rex",
	".gemini",
	".local/share/rex-bots",
}

var catastrophicRoots = map[string]struct{}{
	"/":            {},
	"/etc":         {},
	"/private/etc": {},
	"/usr":         {},
	"/bin":         {},
	"/sbin":        {},
	"/System":      {},
	"/Library":     {},
	"/Users":       {},
	"/Volumes":     {},
	"/var":         {},
	"/private/var": {},
	"/private":     {},
	"/opt":         {},
}

var writeFileTools = map[string]struct{}{
	"write_file":                 {},
	"edit_file":                  {},
	"write_to_file":              {},
	"replace_file_content":       {},
	"multi_replace_file_content": {},
	"create_file":                {},
	"delete_file":                {},
	"apply_patch":                {},
	"patch_file":                 {},
}

var readFileTools = map[string]struct{}{
	"read_file":         {},
	"view_file":         {},
	"view_file_outline": {},
	"view_code_item":    {},
	"list_dir":          {},
	"find_by_name":      {},
	"grep_search":       {},
}

var mutatingCommands = map[string]struct{}{
	"rm":      {},
	"rmdir":   {},
	"mv":      {},
	"cp":      {},
	"mkdir":   {},
	"touch":   {},
	"tee":     {},
	"chmod":   {},
	"chown":   {},
	"ln":      {},
	"install": {},
	"dd":      {},
	"patch":   {},
	"truncate": {},
}

func (c RuleConfig) resolvedHome() string {
	if strings.TrimSpace(c.HomeDir) != "" {
		return cleanPath(c.HomeDir)
	}
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return cleanPath(h)
	}
	return ""
}

func (c RuleConfig) protectedRoots() []string {
	home := c.resolvedHome()
	seen := make(map[string]struct{})
	var roots []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		rp := resolveCandidatePath(p, home, "")
		if rp == "" {
			return
		}
		if _, ok := seen[rp]; !ok {
			seen[rp] = struct{}{}
			roots = append(roots, rp)
		}
	}
	if home != "" {
		for _, rel := range defaultProtectedRelPaths {
			add(filepath.Join(home, rel))
		}
	}
	if c.RexBotsHome != "" {
		add(c.RexBotsHome)
	}
	for _, p := range c.ProtectedPaths {
		add(p)
	}
	return roots
}

func (c RuleConfig) allowedSubpaths() []string {
	home := c.resolvedHome()
	var out []string
	for _, p := range c.AllowedSubpaths {
		if rp := resolveCandidatePath(p, home, ""); rp != "" {
			out = append(out, rp)
		}
	}
	return out
}

// EvaluatePathAccess evaluates whether accessing (reading or writing) a path
// hits a protected directory or escapes workspace boundaries.
func EvaluatePathAccess(target string, write bool, cfg RuleConfig) Verdict {
	if strings.TrimSpace(target) == "" {
		return Verdict{Decision: DecisionAllow, Reason: "no path specified", RuleID: "empty-path"}
	}

	home := cfg.resolvedHome()
	cwd := cfg.CWD
	if cwd == "" {
		cwd = cfg.WorkspaceRoot
	}

	if matched, label := matchProtectedPath(target, home, cwd, cfg.protectedRoots(), cfg.allowedSubpaths()); matched {
		return Verdict{
			Decision: DecisionForceAsk,
			Reason:   fmt.Sprintf("access to protected path %s requires confirmation", label),
			RuleID:   "protected-path",
		}
	}

	if write && strings.TrimSpace(cfg.WorkspaceRoot) != "" {
		wsRoot := resolveCandidatePath(cfg.WorkspaceRoot, home, "")
		resolved := resolveCandidatePath(target, home, cwd)
		if wsRoot != "" && resolved != "" && !isWithinDir(resolved, wsRoot) {
			return Verdict{
				Decision: DecisionForceAsk,
				Reason:   fmt.Sprintf("write to path %q outside workspace requires confirmation", target),
				RuleID:   "write-outside-workspace",
			}
		}
	}

	return Verdict{Decision: DecisionAllow, Reason: "path allowed", RuleID: "allow"}
}

// EvaluateCommand deterministically evaluates a shell command string against
// destructive command, irreversible git/gh, privilege escalation, external HTTP
// write, and protected path rules.
func EvaluateCommand(cmd string, cfg RuleConfig) Verdict {
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "" {
		return Verdict{Decision: DecisionAllow, Reason: "empty command", RuleID: "empty-command"}
	}

	best := Verdict{Decision: DecisionAllow, Reason: "command allowed", RuleID: "allow"}
	consider := func(v Verdict) {
		if decisionSeverity(v.Decision) > decisionSeverity(best.Decision) {
			best = v
		}
	}

	segments := parseShellSegments(trimmed)
	for _, seg := range segments {
		consider(evaluateSegment(seg, cfg))
		if best.Decision == DecisionDeny {
			return best
		}
	}

	return best
}

type shellSegment struct {
	tokens    []string
	redirects []string // target paths of >, >>, <, etc.
}

func evaluateSegment(seg shellSegment, cfg RuleConfig) Verdict {
	best := Verdict{Decision: DecisionAllow, Reason: "segment allowed", RuleID: "allow"}
	consider := func(v Verdict) {
		if decisionSeverity(v.Decision) > decisionSeverity(best.Decision) {
			best = v
		}
	}

	home := cfg.resolvedHome()
	cwd := cfg.CWD
	if cwd == "" {
		cwd = cfg.WorkspaceRoot
	}
	protected := cfg.protectedRoots()
	allowed := cfg.allowedSubpaths()

	// Check redirect targets against protected paths.
	for _, target := range seg.redirects {
		if matched, label := matchProtectedPath(target, home, cwd, protected, allowed); matched {
			consider(Verdict{
				Decision: DecisionForceAsk,
				Reason:   fmt.Sprintf("redirection to protected path %s requires confirmation", label),
				RuleID:   "protected-path-redirect",
			})
		}
	}

	if len(seg.tokens) == 0 {
		return best
	}

	// Check all tokens (including --flag=path forms) for protected path references.
	for _, tok := range seg.tokens {
		for _, cand := range extractPathCandidatesFromToken(tok) {
			if matched, label := matchProtectedPath(cand, home, cwd, protected, allowed); matched {
				consider(Verdict{
					Decision: DecisionForceAsk,
					Reason:   fmt.Sprintf("command accesses protected path %s", label),
					RuleID:   "protected-path",
				})
			}
		}
	}

	// Strip leading environment assignments and transparent command wrappers.
	args := stripLeadingWrappers(seg.tokens)
	if len(args) == 0 {
		return best
	}

	cmdName := filepath.Base(args[0])
	cmdArgs := args[1:]

	// Recursively evaluate inline subshells like `sh -c "..."`, `bash -c "..."`, `zsh -c "..."`.
	if cmdName == "sh" || cmdName == "bash" || cmdName == "zsh" {
		if subCmd, ok := extractShellDashC(cmdArgs); ok {
			consider(EvaluateCommand(subCmd, cfg))
		}
	}

	switch cmdName {
	case "sudo":
		consider(Verdict{
			Decision: DecisionForceAsk,
			Reason:   "privileged sudo command requires confirmation",
			RuleID:   "sudo",
		})
	case "rm":
		consider(evaluateRM(cmdArgs, cfg))
	case "git":
		consider(evaluateGit(cmdArgs))
	case "gh":
		consider(evaluateGH(cmdArgs))
	case "chmod", "chown":
		consider(evaluateChmodChown(cmdName, cmdArgs, cfg))
	case "curl":
		consider(evaluateCurl(cmdArgs, cfg))
	case "wget":
		consider(evaluateWget(cmdArgs, cfg))
	}

	return best
}

func evaluateRM(args []string, cfg RuleConfig) Verdict {
	recursive := false
	force := false
	var targets []string
	endOpts := false

	for _, a := range args {
		if !endOpts && a == "--" {
			endOpts = true
			continue
		}
		if !endOpts && strings.HasPrefix(a, "--") {
			switch a {
			case "--recursive":
				recursive = true
			case "--force":
				force = true
			}
			continue
		}
		if !endOpts && strings.HasPrefix(a, "-") && len(a) > 1 {
			for _, ch := range a[1:] {
				switch ch {
				case 'r', 'R':
					recursive = true
				case 'f':
					force = true
				}
			}
			continue
		}
		targets = append(targets, a)
	}

	if !recursive || !force {
		return Verdict{Decision: DecisionAllow}
	}

	home := cfg.resolvedHome()
	cwd := cfg.CWD
	if cwd == "" {
		cwd = cfg.WorkspaceRoot
	}

	for _, t := range targets {
		raw := strings.TrimSpace(t)
		if isCatastrophicRMTarget(raw, home, cwd) {
			return Verdict{
				Decision: DecisionDeny,
				Reason:   fmt.Sprintf("catastrophic destructive command rm -rf %s is forbidden", raw),
				RuleID:   "rm-rf-root",
			}
		}
		if strings.TrimSpace(cfg.WorkspaceRoot) != "" {
			wsRoot := resolveCandidatePath(cfg.WorkspaceRoot, home, "")
			resolved := resolveCandidatePath(raw, home, cwd)
			if wsRoot != "" && resolved != "" && !isWithinDir(resolved, wsRoot) {
				return Verdict{
					Decision: DecisionForceAsk,
					Reason:   fmt.Sprintf("recursive forced deletion outside workspace (%s) requires confirmation", raw),
					RuleID:   "rm-rf-outside-workspace",
				}
			}
		}
	}

	return Verdict{Decision: DecisionAllow}
}

func isCatastrophicRMTarget(raw, home, cwd string) bool {
	if raw == "" {
		return false
	}
	trimmed := strings.TrimRight(raw, "/")
	if trimmed == "" {
		// "/", "///", etc.
		return true
	}
	if raw == "/*" || raw == "~" || raw == "~/" || raw == "~/*" ||
		raw == "$HOME" || raw == "$HOME/" || raw == "$HOME/*" ||
		raw == "${HOME}" || raw == "${HOME}/" || raw == "${HOME}/*" {
		return true
	}

	checkTarget := strings.TrimSuffix(raw, "/*")
	if checkTarget == "" {
		return true
	}
	if _, bad := catastrophicRoots[cleanPath(checkTarget)]; bad {
		return true
	}
	resolved := resolveCandidatePath(checkTarget, home, cwd)
	if resolved == "" {
		return false
	}
	if _, bad := catastrophicRoots[resolved]; bad {
		return true
	}
	if home != "" && resolved == home {
		return true
	}
	return false
}

func extractGitSubcommand(args []string) (string, []string, bool) {
	// Skip global git flags before the subcommand.
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "--" {
			i++
			break
		}
		if !strings.HasPrefix(a, "-") {
			break
		}
		switch a {
		case "-C", "-c", "--git-dir", "--work-tree", "--namespace", "--super-prefix", "--config-env":
			i += 2
		default:
			i++
		}
	}
	if i >= len(args) {
		return "", nil, false
	}
	return args[i], args[i+1:], true
}

func evaluateGit(args []string) Verdict {
	sub, subArgs, ok := extractGitSubcommand(args)
	if !ok {
		return Verdict{Decision: DecisionAllow}
	}

	switch sub {
	case "push":
		return Verdict{
			Decision: DecisionForceAsk,
			Reason:   "irreversible remote git push requires confirmation",
			RuleID:   "git-push",
		}
	case "merge":
		return Verdict{
			Decision: DecisionForceAsk,
			Reason:   "irreversible git merge requires confirmation",
			RuleID:   "git-merge",
		}
	case "rebase":
		return Verdict{
			Decision: DecisionForceAsk,
			Reason:   "history-rewriting git rebase requires confirmation",
			RuleID:   "git-rebase",
		}
	case "reset":
		for _, a := range subArgs {
			if a == "--hard" {
				return Verdict{
					Decision: DecisionForceAsk,
					Reason:   "destructive git reset --hard requires confirmation",
					RuleID:   "git-reset-hard",
				}
			}
		}
	case "clean":
		hasForce := false
		hasDir := false
		for _, a := range subArgs {
			if a == "--" {
				break
			}
			if a == "--force" {
				hasForce = true
				continue
			}
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") {
				for _, ch := range a[1:] {
					if ch == 'f' {
						hasForce = true
					}
					if ch == 'd' {
						hasDir = true
					}
				}
			}
		}
		if hasForce && hasDir {
			return Verdict{
				Decision: DecisionForceAsk,
				Reason:   "destructive git clean -fd requires confirmation",
				RuleID:   "git-clean-fd",
			}
		}
	}

	return Verdict{Decision: DecisionAllow}
}

func evaluateGH(args []string) Verdict {
	// Collect positional subcommands, skipping global flags.
	var pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if strings.HasPrefix(a, "-") {
			// Skip flags that commonly take a value.
			if a == "-R" || a == "--repo" {
				i++
			}
			continue
		}
		pos = append(pos, a)
		if len(pos) >= 2 {
			break
		}
	}
	if len(pos) < 2 {
		return Verdict{Decision: DecisionAllow}
	}

	switch {
	case pos[0] == "pr" && pos[1] == "merge":
		return Verdict{
			Decision: DecisionForceAsk,
			Reason:   "irreversible gh pr merge requires confirmation",
			RuleID:   "gh-pr-merge",
		}
	case (pos[0] == "issue" || pos[0] == "pr") && pos[1] == "comment":
		return Verdict{
			Decision: DecisionForceAsk,
			Reason:   fmt.Sprintf("external gh %s comment requires confirmation", pos[0]),
			RuleID:   "gh-comment",
		}
	}
	return Verdict{Decision: DecisionAllow}
}

func evaluateChmodChown(cmdName string, args []string, cfg RuleConfig) Verdict {
	recursive := false
	var positional []string
	endOpts := false
	for _, a := range args {
		if !endOpts && a == "--" {
			endOpts = true
			continue
		}
		if !endOpts && strings.HasPrefix(a, "-") && len(a) > 1 {
			if a == "--recursive" || (!strings.HasPrefix(a, "--") && strings.ContainsRune(a[1:], 'R')) {
				recursive = true
			}
			continue
		}
		positional = append(positional, a)
	}
	// First positional argument is mode (chmod) or owner[:group] (chown); remaining are target paths.
	if len(positional) < 2 {
		return Verdict{Decision: DecisionAllow}
	}

	home := cfg.resolvedHome()
	cwd := cfg.CWD
	if cwd == "" {
		cwd = cfg.WorkspaceRoot
	}
	wsRoot := ""
	if strings.TrimSpace(cfg.WorkspaceRoot) != "" {
		wsRoot = resolveCandidatePath(cfg.WorkspaceRoot, home, "")
	}

	for _, target := range positional[1:] {
		resolved := resolveCandidatePath(target, home, cwd)
		if wsRoot != "" && resolved != "" && !isWithinDir(resolved, wsRoot) {
			return Verdict{
				Decision: DecisionForceAsk,
				Reason:   fmt.Sprintf("%s target %q is outside workspace boundary", cmdName, target),
				RuleID:   "chmod-chown-out-of-bounds",
			}
		}
		if resolved != "" {
			if _, sysRoot := catastrophicRoots[resolved]; sysRoot {
				return Verdict{
					Decision: DecisionForceAsk,
					Reason:   fmt.Sprintf("%s on system path %q requires confirmation", cmdName, target),
					RuleID:   "chmod-chown-system",
				}
			}
			if recursive && (resolved == "/" || (home != "" && resolved == home)) {
				return Verdict{
					Decision: DecisionForceAsk,
					Reason:   fmt.Sprintf("recursive %s on %q requires confirmation", cmdName, target),
					RuleID:   "chmod-chown-recursive",
				}
			}
		}
	}
	return Verdict{Decision: DecisionAllow}
}

func evaluateCurl(args []string, cfg RuleConfig) Verdict {
	isWrite := false
	var urls []string

	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-X" || a == "--request":
			if i+1 < len(args) {
				i++
				if isWriteHTTPMethod(args[i]) {
					isWrite = true
				}
			}
		case strings.HasPrefix(a, "-X") && len(a) > 2:
			if isWriteHTTPMethod(a[2:]) {
				isWrite = true
			}
		case strings.HasPrefix(a, "--request="):
			if isWriteHTTPMethod(strings.TrimPrefix(a, "--request=")) {
				isWrite = true
			}
		case a == "-d" || a == "--data" || a == "--data-raw" || a == "--data-binary" ||
			a == "--data-urlencode" || a == "--json" || a == "-F" || a == "--form" ||
			a == "-T" || a == "--upload-file":
			isWrite = true
			i++ // skip value
		case (strings.HasPrefix(a, "-d") || strings.HasPrefix(a, "-F") || strings.HasPrefix(a, "-T")) && len(a) > 2:
			isWrite = true
		case strings.HasPrefix(a, "--data=") || strings.HasPrefix(a, "--data-raw=") ||
			strings.HasPrefix(a, "--data-binary=") || strings.HasPrefix(a, "--data-urlencode=") ||
			strings.HasPrefix(a, "--json=") || strings.HasPrefix(a, "--form=") ||
			strings.HasPrefix(a, "--upload-file="):
			isWrite = true
		case a == "-H" || a == "--header" || a == "-o" || a == "--output" || a == "-u" || a == "--user":
			i++
		case strings.HasPrefix(a, "--url="):
			u := strings.TrimPrefix(a, "--url=")
			if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
				urls = append(urls, u)
			}
		case strings.HasPrefix(a, "http://") || strings.HasPrefix(a, "https://"):
			urls = append(urls, a)
		}
	}

	if !isWrite {
		return Verdict{Decision: DecisionAllow}
	}
	if len(urls) > 0 && allURLsAllowed(urls, cfg.AllowedExternalHosts) {
		return Verdict{Decision: DecisionAllow}
	}
	return Verdict{
		Decision: DecisionForceAsk,
		Reason:   "non-allowlisted external HTTP write via curl requires confirmation",
		RuleID:   "external-http-write",
	}
}

func evaluateWget(args []string, cfg RuleConfig) Verdict {
	isWrite := false
	var urls []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--post-data" || a == "--post-file" || a == "--body-data" || a == "--body-file":
			isWrite = true
			i++
		case strings.HasPrefix(a, "--post-data=") || strings.HasPrefix(a, "--post-file=") ||
			strings.HasPrefix(a, "--body-data=") || strings.HasPrefix(a, "--body-file="):
			isWrite = true
		case a == "--method":
			if i+1 < len(args) {
				i++
				if isWriteHTTPMethod(args[i]) {
					isWrite = true
				}
			}
		case strings.HasPrefix(a, "--method="):
			if isWriteHTTPMethod(strings.TrimPrefix(a, "--method=")) {
				isWrite = true
			}
		case strings.HasPrefix(a, "http://") || strings.HasPrefix(a, "https://"):
			urls = append(urls, a)
		}
	}
	if !isWrite {
		return Verdict{Decision: DecisionAllow}
	}
	if len(urls) > 0 && allURLsAllowed(urls, cfg.AllowedExternalHosts) {
		return Verdict{Decision: DecisionAllow}
	}
	return Verdict{
		Decision: DecisionForceAsk,
		Reason:   "non-allowlisted external HTTP write via wget requires confirmation",
		RuleID:   "external-http-write",
	}
}

func isWriteHTTPMethod(m string) bool {
	switch strings.ToUpper(strings.TrimSpace(m)) {
	case "POST", "PUT", "DELETE", "PATCH":
		return true
	default:
		return false
	}
}

func allURLsAllowed(rawURLs []string, allowlist []string) bool {
	allowed := make(map[string]struct{}, len(allowlist)+3)
	allowed["localhost"] = struct{}{}
	allowed["127.0.0.1"] = struct{}{}
	allowed["::1"] = struct{}{}
	for _, h := range allowlist {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			allowed[h] = struct{}{}
		}
	}
	for _, raw := range rawURLs {
		u, err := url.Parse(raw)
		if err != nil {
			return false
		}
		host := strings.ToLower(u.Hostname())
		if _, ok := allowed[host]; !ok {
			return false
		}
	}
	return true
}

// EvaluateWorker evaluates a Worker's PreToolUse invocation.
func EvaluateWorker(input PreToolUseInput, cfg WorkerPolicyConfig) Verdict {
	toolName := strings.ToLower(strings.TrimSpace(input.ToolCall.Name))
	cwd := input.CWD
	if cwd == "" {
		cwd = cfg.WorktreeRoot
	}
	rcfg := RuleConfig{
		HomeDir:              cfg.HomeDir,
		RexBotsHome:          cfg.RexBotsHome,
		WorkspaceRoot:        cfg.WorktreeRoot,
		CWD:                  cwd,
		ProtectedPaths:       cfg.ProtectedPaths,
		AllowedExternalHosts: cfg.AllowedExternalHosts,
	}
	if strings.TrimSpace(cfg.WorktreeRoot) != "" {
		rcfg.AllowedSubpaths = append(rcfg.AllowedSubpaths, cfg.WorktreeRoot)
	}
	home := rcfg.resolvedHome()

	// Hard deny any attempt to tamper with local guard hook files inside the worktree.
	isWorkerGuardFile := func(target string) bool {
		if strings.TrimSpace(cfg.WorktreeRoot) == "" || strings.TrimSpace(target) == "" {
			return false
		}
		wsRoot := resolveCandidatePath(cfg.WorktreeRoot, home, "")
		resolved := resolveCandidatePath(target, home, cwd)
		if wsRoot == "" || resolved == "" {
			return false
		}
		hooksPath := filepath.Join(wsRoot, ".agents", "hooks.json")
		scriptPath := filepath.Join(wsRoot, ".agents", "rexbots-guard.sh")
		return resolved == hooksPath || resolved == scriptPath
	}

	if toolName == "run_command" || toolName == "bash" || toolName == "shell" {
		cmd := extractCommandArg(input.ToolCall.Args)
		if commandTouchesGuardFiles(cmd, isWorkerGuardFile) {
			return Verdict{
				Decision: DecisionDeny,
				Reason:   "worker cannot modify its own PreToolUse guard files",
				RuleID:   "worker-guard-tamper",
			}
		}
		v := EvaluateCommand(cmd, rcfg)
		if v.Decision != DecisionAllow {
			return v
		}
		if cfg.ReadOnly && commandLooksMutating(cmd) {
			return Verdict{
				Decision: DecisionDeny,
				Reason:   "readonly worker cannot execute mutating shell commands",
				RuleID:   "readonly-worker-command",
			}
		}
		return v
	}

	paths := extractPathArgs(input.ToolCall.Args)
	if _, isWrite := writeFileTools[toolName]; isWrite {
		for _, p := range paths {
			if isWorkerGuardFile(p) {
				return Verdict{
					Decision: DecisionDeny,
					Reason:   "worker cannot modify its own PreToolUse guard files",
					RuleID:   "worker-guard-tamper",
				}
			}
		}
		if cfg.ReadOnly {
			return Verdict{
				Decision: DecisionDeny,
				Reason:   "readonly worker cannot modify files",
				RuleID:   "readonly-worker-write",
			}
		}
		for _, p := range paths {
			if v := EvaluatePathAccess(p, true, rcfg); v.Decision != DecisionAllow {
				return v
			}
		}
		return Verdict{Decision: DecisionAllow, Reason: "worker file edit allowed", RuleID: "allow"}
	}

	// Workers may read (never write) the shared space brief at <rex-bots-home>/spaces/<space>/context.md.
	// resolveCandidatePath resolves symlinks first so a symlinked context.md cannot escape to state.sqlite.
	isWorkerReadableSpaceContext := func(target string) bool {
		resolved := resolveCandidatePath(target, home, cwd)
		if resolved == "" {
			return false
		}
		if strings.TrimSpace(cfg.RexBotsHome) != "" {
			rexSpaces := resolveCandidatePath(filepath.Join(cfg.RexBotsHome, "spaces"), home, "")
			if rexSpaces != "" && isSpaceContextPath(resolved, rexSpaces) {
				return true
			}
		}
		if home != "" {
			defaultSpaces := resolveCandidatePath(filepath.Join(home, ".local", "share", "rex-bots", "spaces"), home, "")
			if defaultSpaces != "" && isSpaceContextPath(resolved, defaultSpaces) {
				return true
			}
		}
		return false
	}

	if _, isRead := readFileTools[toolName]; isRead {
		for _, p := range paths {
			if isWorkerReadableSpaceContext(p) {
				continue
			}
			if v := EvaluatePathAccess(p, false, rcfg); v.Decision != DecisionAllow {
				return v
			}
		}
		return Verdict{Decision: DecisionAllow, Reason: "worker file read allowed", RuleID: "allow"}
	}

	// Defense-in-depth fallback: inspect any path-like arguments on unknown tools.
	for _, p := range paths {
		if v := EvaluatePathAccess(p, false, rcfg); v.Decision != DecisionAllow {
			return v
		}
	}

	return Verdict{Decision: DecisionAllow, Reason: "tool allowed", RuleID: "allow"}
}

// EvaluateChief evaluates Chief's PreToolUse invocation.
// Chief is auto-allowed to run standalone `rex-bots chief-ctl` commands and write
// within chief-home or spaces/<space>/context.md, and hard-denied from directly
// editing business repositories.
func EvaluateChief(input PreToolUseInput, cfg ChiefPolicyConfig) Verdict {
	toolName := strings.ToLower(strings.TrimSpace(input.ToolCall.Name))
	cwd := input.CWD
	if cwd == "" {
		cwd = cfg.ChiefHome
	}

	rcfg := RuleConfig{
		HomeDir:     cfg.HomeDir,
		RexBotsHome: cfg.RexBotsHome,
		CWD:         cwd,
	}
	if cfg.ChiefHome != "" {
		rcfg.AllowedSubpaths = append(rcfg.AllowedSubpaths, cfg.ChiefHome)
	}
	if cfg.SpacesDir != "" {
		rcfg.AllowedSubpaths = append(rcfg.AllowedSubpaths, cfg.SpacesDir)
	}
	home := rcfg.resolvedHome()
	chiefHome := resolveCandidatePath(cfg.ChiefHome, home, "")
	spacesDir := resolveCandidatePath(cfg.SpacesDir, home, "")

	isChiefGuardFile := func(target string) bool {
		if chiefHome == "" || strings.TrimSpace(target) == "" {
			return false
		}
		resolved := resolveCandidatePath(target, home, cwd)
		return resolved == filepath.Join(chiefHome, ".agents", "hooks.json") ||
			resolved == filepath.Join(chiefHome, ".agents", "rexbots-chief-guard.sh")
	}

	isAllowedChiefWritePath := func(target string) bool {
		resolved := resolveCandidatePath(target, home, cwd)
		if resolved == "" {
			return false
		}
		if chiefHome != "" && isWithinDir(resolved, chiefHome) && !isChiefGuardFile(resolved) {
			return true
		}
		if spacesDir != "" && isSpaceContextPath(resolved, spacesDir) {
			return true
		}
		return false
	}

	if toolName == "run_command" || toolName == "bash" || toolName == "shell" {
		cmd := extractCommandArg(input.ToolCall.Args)
		if isPureChiefCtlCommand(cmd, cfg.AllowedBinaries) {
			return Verdict{
				Decision: DecisionAllow,
				Reason:   "allowed chief-ctl control command",
				RuleID:   "chief-ctl-allow",
			}
		}
		if commandTouchesGuardFiles(cmd, isChiefGuardFile) {
			return Verdict{
				Decision: DecisionDeny,
				Reason:   "chief cannot modify its own PreToolUse guard files",
				RuleID:   "chief-guard-tamper",
			}
		}
		if v := EvaluateCommand(cmd, rcfg); v.Decision != DecisionAllow {
			return v
		}
		if commandLooksMutating(cmd) {
			return Verdict{
				Decision: DecisionDeny,
				Reason:   "Chief must delegate repo edits to a worktree worker",
				RuleID:   "chief-no-repo-edit",
			}
		}
		return Verdict{
			Decision: DecisionForceAsk,
			Reason:   "non-chief-ctl shell command by Chief requires confirmation",
			RuleID:   "chief-non-ctl-command",
		}
	}

	paths := extractPathArgs(input.ToolCall.Args)
	if _, isWrite := writeFileTools[toolName]; isWrite {
		if len(paths) == 0 {
			return Verdict{
				Decision: DecisionDeny,
				Reason:   "Chief must delegate repo edits to a worktree worker",
				RuleID:   "chief-no-repo-edit",
			}
		}
		for _, p := range paths {
			if isChiefGuardFile(p) {
				return Verdict{
					Decision: DecisionDeny,
					Reason:   "chief cannot modify its own PreToolUse guard files",
					RuleID:   "chief-guard-tamper",
				}
			}
			if !isAllowedChiefWritePath(p) {
				return Verdict{
					Decision: DecisionDeny,
					Reason:   "Chief must delegate repo edits to a worktree worker",
					RuleID:   "chief-no-repo-edit",
				}
			}
		}
		return Verdict{Decision: DecisionAllow, Reason: "chief write within allowed paths", RuleID: "chief-write-allow"}
	}

	if _, isRead := readFileTools[toolName]; isRead {
		for _, p := range paths {
			if v := EvaluatePathAccess(p, false, rcfg); v.Decision != DecisionAllow {
				return v
			}
		}
		return Verdict{Decision: DecisionAllow, Reason: "chief read allowed", RuleID: "allow"}
	}

	// Defense-in-depth fallback: inspect any path-like arguments on unknown tools.
	for _, p := range paths {
		if v := EvaluatePathAccess(p, false, rcfg); v.Decision != DecisionAllow {
			return v
		}
	}

	return Verdict{Decision: DecisionAllow, Reason: "tool allowed", RuleID: "allow"}
}

func isSpaceContextPath(resolved, spacesDir string) bool {
	if !isWithinDir(resolved, spacesDir) {
		return false
	}
	rel, err := filepath.Rel(spacesDir, resolved)
	if err != nil {
		return false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	return len(parts) == 2 && parts[0] != "" && parts[0] != "." && parts[0] != ".." && parts[1] == "context.md"
}

// isPureChiefCtlCommand returns true iff cmd is a single standalone invocation
// of `<binary> chief-ctl ...` with no shell chaining, piping, redirection, or
// command substitution.
func isPureChiefCtlCommand(cmd string, allowedBinaries []string) bool {
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "" {
		return false
	}
	if hasShellMetacharactersOutsideSingleQuotes(trimmed) {
		return false
	}
	segs := parseShellSegments(trimmed)
	if len(segs) != 1 || len(segs[0].redirects) > 0 || len(segs[0].tokens) < 2 {
		return false
	}
	toks := segs[0].tokens
	if toks[1] != "chief-ctl" {
		return false
	}

	bins := allowedBinaries
	if len(bins) == 0 {
		bins = []string{"rex-bots"}
	}
	cmdBin := toks[0]
	cmdBase := filepath.Base(cmdBin)
	for _, b := range bins {
		b = strings.TrimSpace(b)
		if b == "" {
			continue
		}
		if cmdBin == b || cmdBase == filepath.Base(b) {
			return true
		}
	}
	return false
}

func hasShellMetacharactersOutsideSingleQuotes(cmd string) bool {
	inSingle := false
	inDouble := false
	escaped := false

	for i := 0; i < len(cmd); i++ {
		ch := cmd[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && !inSingle {
			escaped = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if inSingle {
			continue
		}
		if ch == '`' {
			return true
		}
		if ch == '$' && i+1 < len(cmd) && cmd[i+1] == '(' {
			return true
		}
		if !inDouble {
			switch ch {
			case ';', '|', '&', '>', '<', '(', ')', '{', '}', '\n', '\r':
				return true
			}
		}
	}
	return inSingle || inDouble
}

func commandTouchesGuardFiles(cmd string, isGuard func(string) bool) bool {
	for _, seg := range parseShellSegments(cmd) {
		for _, r := range seg.redirects {
			if isGuard(r) {
				return true
			}
		}
		if len(seg.tokens) == 0 {
			continue
		}
		args := stripLeadingWrappers(seg.tokens)
		if len(args) == 0 {
			continue
		}
		cmdName := filepath.Base(args[0])
		if cmdName == "sh" || cmdName == "bash" || cmdName == "zsh" {
			if sub, ok := extractShellDashC(args[1:]); ok && commandTouchesGuardFiles(sub, isGuard) {
				return true
			}
		}
		if _, mut := mutatingCommands[cmdName]; mut || cmdName == "sed" || cmdName == "perl" || cmdName == "python" || cmdName == "python3" {
			for _, tok := range args[1:] {
				for _, cand := range extractPathCandidatesFromToken(tok) {
					if isGuard(cand) {
						return true
					}
				}
			}
		}
	}
	return false
}

func commandLooksMutating(cmd string) bool {
	for _, seg := range parseShellSegments(cmd) {
		if len(seg.redirects) > 0 {
			return true
		}
		args := stripLeadingWrappers(seg.tokens)
		if len(args) == 0 {
			continue
		}
		cmdName := filepath.Base(args[0])
		if _, mut := mutatingCommands[cmdName]; mut {
			return true
		}
		switch cmdName {
		case "sed":
			for _, a := range args[1:] {
				if a == "-i" || strings.HasPrefix(a, "-i") || a == "--in-place" {
					return true
				}
			}
		case "git":
			if sub, _, ok := extractGitSubcommand(args[1:]); ok {
				switch sub {
				case "add", "commit", "checkout", "switch", "restore", "apply", "am", "cherry-pick", "stash", "rm", "mv", "branch", "tag", "reset", "clean", "merge", "rebase", "push", "pull":
					return true
				}
			}
		case "sh", "bash", "zsh":
			if sub, ok := extractShellDashC(args[1:]); ok && commandLooksMutating(sub) {
				return true
			}
		}
	}
	return false
}

func extractCommandArg(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	for _, key := range []string{"CommandLine", "commandLine", "command", "cmd"} {
		if v, ok := m[key].(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func extractPathArgs(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	keys := []string{
		"Path", "path",
		"TargetFile", "targetFile", "target_file",
		"AbsolutePath", "absolutePath", "absolute_path",
		"DirectoryPath", "directoryPath", "directory_path",
		"SearchPath", "searchPath", "search_path",
		"FilePath", "filePath", "file_path",
	}
	var paths []string
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			paths = append(paths, v)
		}
	}
	return paths
}

func matchProtectedPath(raw, home, cwd string, protectedRoots, allowedSubpaths []string) (bool, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false, ""
	}

	// Literal home-relative match first so expressions like "~/.ssh/id_rsa" or
	// "$HOME/.gemini/config" match even when HomeDir differs or is empty.
	if rel, ok := stripHomeVarPrefix(trimmed); ok {
		cleanRel := cleanRelativePath(rel)
		if home != "" {
			resolved := resolveCandidatePath(filepath.Join(home, cleanRel), home, "")
			if isAllowedSubpath(resolved, allowedSubpaths) {
				return false, ""
			}
		}
		for _, protRel := range defaultProtectedRelPaths {
			if cleanRel == protRel || strings.HasPrefix(cleanRel, protRel+"/") {
				return true, "~/" + protRel
			}
		}
	}

	resolved := resolveCandidatePath(trimmed, home, cwd)
	if resolved == "" {
		return false, ""
	}
	if isAllowedSubpath(resolved, allowedSubpaths) {
		return false, ""
	}
	for _, root := range protectedRoots {
		if isWithinDir(resolved, root) {
			return true, root
		}
	}
	return false, ""
}

func isAllowedSubpath(resolved string, allowedSubpaths []string) bool {
	for _, a := range allowedSubpaths {
		if isWithinDir(resolved, a) {
			return true
		}
	}
	return false
}

func stripHomeVarPrefix(p string) (string, bool) {
	switch {
	case p == "~" || p == "$HOME" || p == "${HOME}":
		return "", true
	case strings.HasPrefix(p, "~/"):
		return strings.TrimPrefix(p, "~/"), true
	case strings.HasPrefix(p, "$HOME/"):
		return strings.TrimPrefix(p, "$HOME/"), true
	case strings.HasPrefix(p, "${HOME}/"):
		return strings.TrimPrefix(p, "${HOME}/"), true
	default:
		return "", false
	}
}

func cleanRelativePath(rel string) string {
	cleaned := filepath.ToSlash(filepath.Clean("/" + rel))
	return strings.TrimPrefix(cleaned, "/")
}

func resolveCandidatePath(raw, home, cwd string) string {
	p := strings.TrimSpace(raw)
	if p == "" {
		return ""
	}
	// Ignore URLs and flags.
	if strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://") {
		return ""
	}
	if rel, ok := stripHomeVarPrefix(p); ok {
		if home == "" {
			return ""
		}
		p = filepath.Join(home, rel)
	} else if !filepath.IsAbs(p) {
		if cwd == "" {
			return ""
		}
		p = filepath.Join(cwd, p)
	}
	return resolveSymlinksBestEffort(cleanPath(p))
}

func cleanPath(p string) string {
	if p == "" {
		return ""
	}
	return filepath.Clean(p)
}

func resolveSymlinksBestEffort(p string) string {
	if p == "" {
		return ""
	}
	if eval, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(eval)
	}
	// Walk up until an existing ancestor is found, resolve symlinks there, and re-append tail.
	cur := p
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if eval, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{eval}, tail...)
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

func isWithinDir(path, dir string) bool {
	if path == "" || dir == "" {
		return false
	}
	p := filepath.Clean(path)
	d := filepath.Clean(dir)
	if p == d {
		return true
	}
	if d == string(filepath.Separator) {
		return strings.HasPrefix(p, d)
	}
	return strings.HasPrefix(p, d+string(filepath.Separator))
}

func extractPathCandidatesFromToken(tok string) []string {
	if tok == "" {
		return nil
	}
	out := []string{tok}
	if idx := strings.IndexByte(tok, '='); idx > 0 && idx+1 < len(tok) {
		out = append(out, tok[idx+1:])
	}
	// Handle attached short-flag paths like -i~/.ssh/id_rsa or -f/Users/x/.aws/creds.
	if len(tok) > 2 && tok[0] == '-' && tok[1] != '-' {
		rest := tok[2:]
		if strings.HasPrefix(rest, "/") || strings.HasPrefix(rest, "~") || strings.HasPrefix(rest, "$HOME") || strings.HasPrefix(rest, "${HOME}") {
			out = append(out, rest)
		}
	}
	return out
}

func stripLeadingWrappers(tokens []string) []string {
	i := 0
	for i < len(tokens) {
		tok := tokens[i]
		if isEnvAssignment(tok) {
			i++
			continue
		}
		base := filepath.Base(tok)
		switch base {
		case "command", "exec", "nohup", "time":
			i++
			continue
		case "env":
			i++
			for i < len(tokens) {
				if isEnvAssignment(tokens[i]) {
					i++
					continue
				}
				if tokens[i] == "-u" && i+1 < len(tokens) {
					i += 2
					continue
				}
				if strings.HasPrefix(tokens[i], "-") {
					i++
					continue
				}
				break
			}
			continue
		}
		break
	}
	return tokens[i:]
}

func isEnvAssignment(tok string) bool {
	k, _, ok := strings.Cut(tok, "=")
	if !ok || k == "" {
		return false
	}
	for i, r := range k {
		if i == 0 && !(r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z')) {
			return false
		}
		if !(r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')) {
			return false
		}
	}
	return true
}

func extractShellDashC(args []string) (string, bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			break
		}
		if a == "-o" || a == "+o" {
			i++
			continue
		}
		if !strings.HasPrefix(a, "--") && strings.ContainsRune(a[1:], 'c') {
			if i+1 < len(args) {
				return args[i+1], true
			}
			return "", false
		}
	}
	return "", false
}

// parseShellSegments splits a shell command line into segments across ;, &&, ||,
// |, &, and newlines while respecting quotes/escapes and recursively extracting
// $(...) and `...` command substitutions.
func parseShellSegments(cmd string) []shellSegment {
	var segs []shellSegment
	var curTokens []string
	var curRedirects []string
	var curTok strings.Builder
	hasTok := false
	expectRedirect := false

	flushToken := func() {
		if !hasTok {
			return
		}
		val := curTok.String()
		curTok.Reset()
		hasTok = false
		if expectRedirect {
			expectRedirect = false
			if val != "" && !strings.HasPrefix(val, "&") {
				curRedirects = append(curRedirects, val)
			}
			return
		}
		curTokens = append(curTokens, val)
	}

	flushSegment := func() {
		flushToken()
		expectRedirect = false
		if len(curTokens) > 0 || len(curRedirects) > 0 {
			segs = append(segs, shellSegment{
				tokens:    curTokens,
				redirects: curRedirects,
			})
			curTokens = nil
			curRedirects = nil
		}
	}

	inSingle := false
	inDouble := false

	for i := 0; i < len(cmd); i++ {
		ch := cmd[i]

		if inSingle {
			if ch == '\'' {
				inSingle = false
			} else {
				curTok.WriteByte(ch)
				hasTok = true
			}
			continue
		}

		if ch == '\\' && i+1 < len(cmd) {
			i++
			curTok.WriteByte(cmd[i])
			hasTok = true
			continue
		}

		// Command substitution: $(...)
		if ch == '$' && i+1 < len(cmd) && cmd[i+1] == '(' {
			end := findMatchingParen(cmd, i+2)
			if end > i+2 {
				sub := cmd[i+2 : end]
				segs = append(segs, parseShellSegments(sub)...)
				curTok.WriteString(cmd[i : end+1])
				hasTok = true
				i = end
				continue
			}
		}

		// Backtick command substitution: `...`
		if ch == '`' {
			end := findClosingBacktick(cmd, i+1)
			if end > i+1 {
				sub := cmd[i+1 : end]
				segs = append(segs, parseShellSegments(sub)...)
				curTok.WriteString(cmd[i : end+1])
				hasTok = true
				i = end
				continue
			}
		}

		// Parameter expansion: ${...} must stay part of the current token rather than
		// triggering '{'/'}' shell group splitting.
		if ch == '$' && i+1 < len(cmd) && cmd[i+1] == '{' {
			end := findMatchingBrace(cmd, i+2)
			if end > i+2 {
				curTok.WriteString(cmd[i : end+1])
				hasTok = true
				i = end
				continue
			}
		}

		if inDouble {
			if ch == '"' {
				inDouble = false
			} else {
				curTok.WriteByte(ch)
				hasTok = true
			}
			continue
		}

		switch ch {
		case '\'':
			inSingle = true
			hasTok = true
		case '"':
			inDouble = true
			hasTok = true
		case ' ', '\t', '\r':
			flushToken()
		case '\n', ';', '(', ')', '{', '}':
			flushSegment()
		case '|':
			if i+1 < len(cmd) && cmd[i+1] == '|' {
				i++
			}
			flushSegment()
		case '&':
			if i+1 < len(cmd) && cmd[i+1] == '>' {
				flushToken()
				expectRedirect = true
				i++
				if i+1 < len(cmd) && cmd[i+1] == '>' {
					i++
				}
				continue
			}
			if i+1 < len(cmd) && cmd[i+1] == '&' {
				i++
			}
			flushSegment()
		case '>', '<':
			// Handle 2>&1, 1>&2, etc.
			if ch == '>' && i+1 < len(cmd) && cmd[i+1] == '&' {
				flushToken()
				i += 2
				for i < len(cmd) && cmd[i] >= '0' && cmd[i] <= '9' {
					i++
				}
				i--
				continue
			}
			// Drop numeric fd prefix attached to redirect (e.g. "2>/tmp/x").
			if hasTok && isAllDigits(curTok.String()) {
				curTok.Reset()
				hasTok = false
			} else {
				flushToken()
			}
			if i+1 < len(cmd) && cmd[i+1] == ch {
				i++
			}
			expectRedirect = true
		default:
			curTok.WriteByte(ch)
			hasTok = true
		}
	}

	flushSegment()
	return segs
}

func findMatchingBrace(s string, start int) int {
	depth := 1
	for i := start; i < len(s); i++ {
		ch := s[i]
		if ch == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if ch == '{' {
			depth++
		} else if ch == '}' {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func findMatchingParen(s string, start int) int {
	depth := 1
	inSingle := false
	inDouble := false
	for i := start; i < len(s); i++ {
		ch := s[i]
		if !inSingle && ch == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if !inDouble && ch == '\'' {
			inSingle = !inSingle
			continue
		}
		if !inSingle && ch == '"' {
			inDouble = !inDouble
			continue
		}
		if inSingle || inDouble {
			continue
		}
		if ch == '(' {
			depth++
		} else if ch == ')' {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func findClosingBacktick(s string, start int) int {
	for i := start; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == '`' {
			return i
		}
	}
	return -1
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
