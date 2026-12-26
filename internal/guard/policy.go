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
		Reason:   SanitizeTerminalText(v.Reason),
	}
}

// ChiefConversationIDFileName is the pinned Chief agy conversation UUID file inside chief-home.
const ChiefConversationIDFileName = ".conversation-id"

// IsValidUUID reports whether s is a canonical 36-character hex UUID
// (xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx).
func IsValidUUID(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		c := s[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

// PreToolUseInput matches agy's camelCase hook stdin JSON contract
// (shared by PreToolUse and SessionStart lifecycle hooks).
type PreToolUseInput struct {
	ConversationID        string         `json:"conversationId,omitempty"`
	ParentConversationID  string         `json:"parentConversationId,omitempty"`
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
	AllowedSubpaths      []string // Subpaths exempted from broader protected roots (e.g. a worker's own worktree or session brain).
	AllowedWriteRoots    []string // Additional write roots permitted alongside WorkspaceRoot (e.g. session brain dir).
	AllowedExternalHosts []string // Hostnames allowed for HTTP POST/PUT/DELETE/PATCH.
}

// WorkerPolicyConfig configures Worker PreToolUse evaluation.
type WorkerPolicyConfig struct {
	WorktreeRoot         string
	ReadOnly             bool
	HomeDir              string
	AppDataDir           string // Optional; defaults to ANTIGRAVITY_APP_DATA_DIR or ~/.gemini/antigravity-cli.
	RexBotsHome          string
	ProtectedPaths       []string
	AllowedExternalHosts []string
}

// WorkerPermissionInput supplies context for EvaluateWorkerPermissionAutoAllow.
type WorkerPermissionInput struct {
	HomeDir        string
	AppDataDir     string // Optional; defaults to ANTIGRAVITY_APP_DATA_DIR or ~/.gemini/antigravity-cli.
	RexBotsHome    string
	WorktreeRoot   string
	ConversationID string
	ToolName       string
	ToolTitle      string
	ToolArgsJSON   string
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
// hits a blocking device/non-regular file, a protected/sensitive path, or
// escapes workspace boundaries.
func EvaluatePathAccess(target string, write bool, cfg RuleConfig) Verdict {
	if strings.TrimSpace(target) == "" {
		return Verdict{Decision: DecisionAllow, Reason: "no path specified", RuleID: "empty-path"}
	}

	home := cfg.resolvedHome()
	cwd := cfg.CWD
	if cwd == "" {
		cwd = cfg.WorkspaceRoot
	}

	if v, blocked := evaluateDeviceOrNonRegularPath(target, home, cwd); blocked {
		return v
	}

	if matched, label := matchProtectedPath(target, home, cwd, cfg.protectedRoots(), cfg.allowedSubpaths()); matched {
		return Verdict{
			Decision: DecisionForceAsk,
			Reason:   SanitizeTerminalText(fmt.Sprintf("access to protected path %s requires confirmation", label)),
			RuleID:   "protected-path",
		}
	}

	if write && strings.TrimSpace(cfg.WorkspaceRoot) != "" {
		wsRoot := resolveCandidatePath(cfg.WorkspaceRoot, home, "")
		resolved := resolveCandidatePath(target, home, cwd)
		inAllowedWrite := wsRoot != "" && resolved != "" && isWithinDir(resolved, wsRoot)
		if !inAllowedWrite && resolved != "" {
			for _, wr := range cfg.AllowedWriteRoots {
				if rwr := resolveCandidatePath(wr, home, ""); rwr != "" && isWithinDir(resolved, rwr) {
					inAllowedWrite = true
					break
				}
			}
		}
		if wsRoot != "" && resolved != "" && !inAllowedWrite {
			return Verdict{
				Decision: DecisionForceAsk,
				Reason:   SanitizeTerminalText(fmt.Sprintf("write to path %q outside workspace requires confirmation", target)),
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

	// Check redirect targets against blocking devices/non-regular files and protected paths.
	for _, target := range seg.redirects {
		if v, blocked := evaluateDeviceOrNonRegularPath(target, home, cwd); blocked {
			consider(v)
		}
		if matched, label := matchProtectedPath(target, home, cwd, protected, allowed); matched {
			consider(Verdict{
				Decision: DecisionForceAsk,
				Reason:   SanitizeTerminalText(fmt.Sprintf("redirection to protected path %s requires confirmation", label)),
				RuleID:   "protected-path-redirect",
			})
		}
	}

	if len(seg.tokens) == 0 {
		return best
	}

	// Check all tokens (including --flag=path forms) for blocking devices/non-regular files and protected paths.
	for _, tok := range seg.tokens {
		for _, cand := range extractPathCandidatesFromToken(tok) {
			if v, blocked := evaluateDeviceOrNonRegularPath(cand, home, cwd); blocked {
				consider(v)
			}
			if matched, label := matchProtectedPath(cand, home, cwd, protected, allowed); matched {
				consider(Verdict{
					Decision: DecisionForceAsk,
					Reason:   SanitizeTerminalText(fmt.Sprintf("command accesses protected path %s", label)),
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
		if isFastForwardOnlyMerge(subArgs) {
			return Verdict{Decision: DecisionAllow}
		}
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
	appDataDir := resolveAppDataDir(cfg.AppDataDir, home)
	if appDataDir != "" && appDataDir != string(filepath.Separator) && appDataDir != home {
		rcfg.ProtectedPaths = append(rcfg.ProtectedPaths, appDataDir)
	}
	sessionBrainDir := resolveSessionBrainDir(appDataDir, input.ConversationID, home)
	if sessionBrainDir != "" {
		rcfg.AllowedSubpaths = append(rcfg.AllowedSubpaths, sessionBrainDir)
		rcfg.AllowedWriteRoots = append(rcfg.AllowedWriteRoots, sessionBrainDir)
	}

	// Hard deny any attempt to tamper with local guard hook files (.agents/ or .claude/) inside the workspace.
	isWorkerGuardFile := func(target string) bool {
		if strings.TrimSpace(cfg.WorktreeRoot) == "" || strings.TrimSpace(target) == "" {
			return false
		}
		wsRoot := resolveCandidatePath(cfg.WorktreeRoot, home, "")
		resolved := resolveCandidatePath(target, home, cwd)
		if wsRoot == "" || resolved == "" {
			return false
		}
		agentsDir := filepath.Join(wsRoot, ".agents")
		if isWithinDir(resolved, agentsDir) {
			return true
		}
		claudeDir := filepath.Join(wsRoot, ".claude")
		if resolved == filepath.Join(claudeDir, "settings.json") ||
			resolved == filepath.Join(claudeDir, "rexbots-guard.sh") {
			return true
		}
		hooksPath := filepath.Join(agentsDir, "hooks.json")
		scriptPath := filepath.Join(agentsDir, "rexbots-guard.sh")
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

	if _, isRead := readFileTools[toolName]; isRead {
		for _, p := range paths {
			if v, blocked := evaluateDeviceOrNonRegularPath(p, home, cwd); blocked {
				return v
			}
			if isWorkerReadableAllowlistedPath(p, home, cwd, cfg.RexBotsHome, appDataDir) {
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

// isFastForwardOnlyMerge reports whether git merge arguments explicitly specify
// --ff-only and do NOT contradict it with --no-ff.
func isFastForwardOnlyMerge(subArgs []string) bool {
	hasFFOnly := false
	hasNoFF := false
	for _, a := range subArgs {
		if a == "--" {
			break
		}
		switch a {
		case "--ff-only":
			hasFFOnly = true
		case "--no-ff":
			hasNoFF = true
		}
	}
	return hasFFOnly && !hasNoFF
}

func resolveAppDataDir(explicit, home string) string {
	raw := strings.TrimSpace(explicit)
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("ANTIGRAVITY_APP_DATA_DIR"))
	}
	if raw == "" {
		if home == "" {
			return ""
		}
		return resolveCandidatePath(filepath.Join(home, ".gemini", "antigravity-cli"), home, "")
	}
	if strings.HasPrefix(raw, "~") || strings.HasPrefix(raw, "$HOME") || strings.HasPrefix(raw, "${HOME}") || filepath.IsAbs(raw) {
		return resolveCandidatePath(raw, home, "")
	}
	if home == "" {
		return ""
	}
	return resolveCandidatePath(filepath.Join(home, ".gemini", raw), home, "")
}

// resolveSessionBrainDir returns the resolved path to <appDataDir>/brain/<conversationId>
// iff conversationID is a canonical 36-char hex UUID and appDataDir is non-empty.
func resolveSessionBrainDir(appDataDir, conversationID, home string) string {
	if appDataDir == "" || !IsValidUUID(conversationID) {
		return ""
	}
	cid := strings.ToLower(strings.TrimSpace(conversationID))
	return resolveCandidatePath(filepath.Join(appDataDir, "brain", cid), home, "")
}

// isWorkerReadableAllowlistedPath reports whether target resolves (after symlink
// expansion) to one of the strictly read-only metadata paths a worker may inspect:
//   - <rex-bots-home>/spaces/<space>/context.md
//   - <appDataDir>/mcp/**
//   - ~/.gemini/**/skills/**
func isWorkerReadableAllowlistedPath(target, home, cwd, rexBotsHome, appDataDir string) bool {
	resolved := resolveCandidatePath(target, home, cwd)
	if resolved == "" {
		return false
	}
	if isWorkerReadableSpaceContextResolved(resolved, home, rexBotsHome) {
		return true
	}
	if isWorkerReadableMCPResolved(resolved, home, appDataDir) {
		return true
	}
	if isWorkerReadableSkillsResolved(resolved, home, appDataDir) {
		return true
	}
	return false
}

func isWorkerReadableSpaceContextResolved(resolved, home, rexBotsHome string) bool {
	if strings.TrimSpace(rexBotsHome) != "" {
		rexSpaces := resolveCandidatePath(filepath.Join(rexBotsHome, "spaces"), home, "")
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

func isWorkerReadableMCPResolved(resolved, home, appDataDir string) bool {
	if appDataDir == "" {
		return false
	}
	mcpDir := resolveCandidatePath(filepath.Join(appDataDir, "mcp"), home, "")
	return mcpDir != "" && isWithinDir(resolved, mcpDir)
}

func isWorkerReadableSkillsResolved(resolved, home, appDataDir string) bool {
	if appDataDir != "" {
		brainRoot := resolveCandidatePath(filepath.Join(appDataDir, "brain"), home, "")
		if brainRoot != "" && isWithinDir(resolved, brainRoot) {
			return false
		}
	}
	hasSkillsOutsideBrain := func(root string) bool {
		if root == "" || !isWithinDir(resolved, root) || resolved == root {
			return false
		}
		rel, err := filepath.Rel(root, resolved)
		if err != nil {
			return false
		}
		for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
			if seg == "brain" {
				return false
			}
			if seg == "skills" {
				return true
			}
		}
		return false
	}
	if home != "" {
		geminiRoot := resolveCandidatePath(filepath.Join(home, ".gemini"), home, "")
		if hasSkillsOutsideBrain(geminiRoot) {
			return true
		}
	}
	if appDataDir != "" {
		if hasSkillsOutsideBrain(appDataDir) {
			return true
		}
	}
	return false
}

// EvaluateWorkerPermissionAutoAllow returns (true, reason) ONLY when a worker's
// ACP session/request_permission is provably safe to auto-approve without human
// interruption (fail-closed by default).
func EvaluateWorkerPermissionAutoAllow(in WorkerPermissionInput) (bool, string) {
	toolName := strings.ToLower(strings.TrimSpace(in.ToolName))
	if toolName == "" {
		return false, ""
	}

	rawArgsTrimmed := strings.TrimSpace(in.ToolArgsJSON)
	var rawArgs json.RawMessage
	if rawArgsTrimmed != "" {
		if !json.Valid([]byte(rawArgsTrimmed)) {
			return false, ""
		}
		rawArgs = json.RawMessage(rawArgsTrimmed)
	}

	effectiveCWD := strings.TrimSpace(in.WorktreeRoot)
	argCWD := extractCWDArg(rawArgs)

	wcfg := WorkerPolicyConfig{
		WorktreeRoot: strings.TrimSpace(in.WorktreeRoot),
		HomeDir:      strings.TrimSpace(in.HomeDir),
		AppDataDir:   strings.TrimSpace(in.AppDataDir),
		RexBotsHome:  strings.TrimSpace(in.RexBotsHome),
	}

	rcfg := RuleConfig{
		HomeDir:     wcfg.HomeDir,
		RexBotsHome: wcfg.RexBotsHome,
	}
	home := rcfg.resolvedHome()
	wsRoot := ""
	if wcfg.WorktreeRoot != "" {
		wsRoot = resolveCandidatePath(wcfg.WorktreeRoot, home, "")
	}
	appDataDir := resolveAppDataDir(wcfg.AppDataDir, home)
	sessionBrainDir := resolveSessionBrainDir(appDataDir, in.ConversationID, home)

	if argCWD != "" {
		resolvedArgCWD := resolveCandidatePath(argCWD, home, effectiveCWD)
		inAllowedCWD := (wsRoot != "" && isWithinDir(resolvedArgCWD, wsRoot)) ||
			(sessionBrainDir != "" && isWithinDir(resolvedArgCWD, sessionBrainDir))
		if !inAllowedCWD {
			return false, ""
		}
		effectiveCWD = resolvedArgCWD
	}

	preInput := PreToolUseInput{
		ConversationID: strings.TrimSpace(in.ConversationID),
		CWD:            effectiveCWD,
		ToolCall: PreToolUseCall{
			Name: toolName,
			Args: rawArgs,
		},
	}

	// Gate 1 (mandatory fail-closed): must pass the full deterministic worker PreToolUse engine first.
	if v := EvaluateWorker(preInput, wcfg); v.Decision != DecisionAllow {
		return false, ""
	}

	cwd := effectiveCWD

	inSafeReadTarget := func(p string) bool {
		resolved := resolveCandidatePath(p, home, cwd)
		if resolved == "" {
			return false
		}
		if wsRoot != "" && isWithinDir(resolved, wsRoot) {
			return true
		}
		if sessionBrainDir != "" && isWithinDir(resolved, sessionBrainDir) {
			return true
		}
		return isWorkerReadableAllowlistedPath(p, home, cwd, wcfg.RexBotsHome, appDataDir)
	}

	inSafeWriteTarget := func(p string) bool {
		resolved := resolveCandidatePath(p, home, cwd)
		if resolved == "" {
			return false
		}
		if wsRoot != "" && isWithinDir(resolved, wsRoot) {
			return true
		}
		if sessionBrainDir != "" && isWithinDir(resolved, sessionBrainDir) {
			return true
		}
		return false
	}

	// Category (a): read-only file tools targeting strictly allowlisted paths.
	if _, isRead := readFileTools[toolName]; isRead {
		paths := extractPathArgs(rawArgs)
		if len(paths) == 0 {
			return false, ""
		}
		for _, p := range paths {
			if !inSafeReadTarget(p) {
				return false, ""
			}
		}
		return true, "safe read-only access within worker allowlist"
	}

	// Category (b): file write/edit tools strictly within worktree or current session brain.
	if _, isWrite := writeFileTools[toolName]; isWrite {
		paths := extractPathArgs(rawArgs)
		if len(paths) == 0 {
			return false, ""
		}
		for _, p := range paths {
			if !inSafeWriteTarget(p) {
				return false, ""
			}
		}
		return true, "safe file edit within worktree or session brain"
	}

	// Category (c): shell commands strictly within the provably safe command allowlist.
	if toolName == "run_command" || toolName == "bash" || toolName == "shell" {
		cmd := strings.TrimSpace(extractCommandArg(rawArgs))
		if cmd == "" {
			return false, ""
		}
		if isAutoAllowSafeWorkerCommand(cmd, home, cwd, wsRoot, sessionBrainDir, wcfg.RexBotsHome, appDataDir) {
			return true, "safe worker command within auto-allow policy"
		}
		return false, ""
	}

	// Category (d): fail-closed on all unknown tools.
	return false, ""
}

func isAutoAllowSafeWorkerCommand(cmd, home, cwd, wsRoot, sessionBrainDir, rexBotsHome, appDataDir string) bool {
	segs := parseShellSegments(cmd)
	if len(segs) == 0 {
		return false
	}

	isSafeRedirect := func(target string) bool {
		if target == "/dev/null" {
			return true
		}
		resolved := resolveCandidatePath(target, home, cwd)
		if resolved == "" {
			return false
		}
		if wsRoot != "" && isWithinDir(resolved, wsRoot) {
			return true
		}
		return sessionBrainDir != "" && isWithinDir(resolved, sessionBrainDir)
	}

	isSafeReadArg := func(tok string) bool {
		resolved := resolveCandidatePath(tok, home, cwd)
		if resolved == "" {
			return false
		}
		if wsRoot != "" && isWithinDir(resolved, wsRoot) {
			return true
		}
		if sessionBrainDir != "" && isWithinDir(resolved, sessionBrainDir) {
			return true
		}
		return isWorkerReadableAllowlistedPath(tok, home, cwd, rexBotsHome, appDataDir)
	}

	for _, seg := range segs {
		if !isAutoAllowSafeSegment(seg, home, cwd, wsRoot, sessionBrainDir, isSafeRedirect, isSafeReadArg) {
			return false
		}
	}
	return true
}

func isAutoAllowSafeSegment(
	seg shellSegment,
	home, cwd, wsRoot, sessionBrainDir string,
	isSafeRedirect func(string) bool,
	isSafeReadArg func(string) bool,
) bool {
	for _, r := range seg.redirects {
		if !isSafeRedirect(r) {
			return false
		}
	}
	if len(seg.tokens) == 0 {
		return false
	}
	if hasUnsafeLeadingEnv(seg.tokens) {
		return false
	}
	args := stripLeadingWrappers(seg.tokens)
	if len(args) == 0 {
		return false
	}
	cmdName := filepath.Base(args[0])
	rest := args[1:]

	switch cmdName {
	case "git":
		return wsRoot != "" && isAutoAllowSafeGit(rest, home, cwd, wsRoot)
	case "go":
		return wsRoot != "" && isAutoAllowSafeGo(rest, home, cwd, wsRoot, sessionBrainDir)
	case "npm", "pnpm", "yarn", "bun":
		return wsRoot != "" && isAutoAllowSafeNodePM(rest, home, cwd, wsRoot)
	case "cargo":
		return wsRoot != "" && isAutoAllowSafeCargo(rest, home, cwd, wsRoot)
	case "make":
		return wsRoot != "" && isAutoAllowSafeMake(rest, home, cwd, wsRoot)
	case "pytest", "vitest", "jest", "tsc", "eslint", "ruff", "mypy", "golangci-lint", "gofmt":
		return wsRoot != "" && allPathArgsWithin(rest, home, cwd, wsRoot, sessionBrainDir)
	case "python", "python3", "node", "sh", "bash", "zsh":
		return isAutoAllowSessionBrainScript(cmdName, rest, home, cwd, sessionBrainDir, isSafeReadArg)
	case "grep", "rg":
		if wsRoot == "" && sessionBrainDir == "" {
			return false
		}
		return isAutoAllowSafeGrep(rest, isSafeReadArg)
	case "ls", "cat", "head", "tail", "wc", "pwd", "echo", "printf", "stat", "file", "which", "true", "diff":
		if wsRoot == "" && sessionBrainDir == "" {
			return false
		}
		for _, tok := range rest {
			for _, cand := range extractPathCandidatesFromToken(tok) {
				if strings.HasPrefix(cand, "-") {
					continue
				}
				if looksLikePathToken(cand) && !isSafeReadArg(cand) {
					return false
				}
			}
		}
		return true
	case "find":
		if wsRoot == "" && sessionBrainDir == "" {
			return false
		}
		for _, tok := range rest {
			switch tok {
			case "-delete", "-exec", "-execdir", "-ok", "-okdir", "-fprint", "-fprintf", "-fprint0", "-fls":
				return false
			}
			for _, cand := range extractPathCandidatesFromToken(tok) {
				if strings.HasPrefix(cand, "-") {
					continue
				}
				if looksLikePathToken(cand) && !isSafeReadArg(cand) {
					return false
				}
			}
		}
		return true
	default:
		return false
	}
}

// isAutoAllowSafeGrep validates grep/rg arguments so regex patterns containing '/'
// (e.g. `grep -E "https://example.com|foo"`) are not misclassified as out-of-bounds paths,
// while strictly checking all file-reading flags (-f, --file, --exclude-from, --ignore-file)
// and positional file targets against isSafeReadArg.
func isAutoAllowSafeGrep(args []string, isSafeReadArg func(string) bool) bool {
	hasExplicitPattern := false
	seenPositionalPattern := false
	endOpts := false

	for i := 0; i < len(args); i++ {
		tok := args[i]
		if !endOpts && tok == "--" {
			endOpts = true
			continue
		}
		if !endOpts && strings.HasPrefix(tok, "-") && tok != "-" {
			switch tok {
			case "-e", "--regexp":
				hasExplicitPattern = true
				i++ // skip regex value
				continue
			case "-f", "--file", "--exclude-from", "--include-from", "--ignore-file":
				if tok == "-f" || tok == "--file" {
					hasExplicitPattern = true
				}
				if i+1 >= len(args) {
					return false
				}
				i++
				if !isSafeReadArg(args[i]) {
					return false
				}
				continue
			case "-A", "-B", "-C", "-m", "--max-count", "-g", "--glob", "--iglob", "-t", "--type", "-T", "--type-not", "--max-depth":
				i++ // value is non-path option argument
				continue
			}
			if strings.HasPrefix(tok, "--regexp=") {
				hasExplicitPattern = true
				continue
			}
			if strings.HasPrefix(tok, "--file=") || strings.HasPrefix(tok, "--exclude-from=") ||
				strings.HasPrefix(tok, "--include-from=") || strings.HasPrefix(tok, "--ignore-file=") {
				if strings.HasPrefix(tok, "--file=") {
					hasExplicitPattern = true
				}
				val := tok[strings.IndexByte(tok, '=')+1:]
				if !isSafeReadArg(val) {
					return false
				}
				continue
			}
			if strings.HasPrefix(tok, "-e") && len(tok) > 2 {
				hasExplicitPattern = true
				continue
			}
			if strings.HasPrefix(tok, "-f") && len(tok) > 2 {
				hasExplicitPattern = true
				val := strings.TrimPrefix(tok[2:], "=")
				if !isSafeReadArg(val) {
					return false
				}
				continue
			}
			for _, cand := range extractPathCandidatesFromToken(tok) {
				if strings.HasPrefix(cand, "-") {
					continue
				}
				if looksLikePathToken(cand) && !isSafeReadArg(cand) {
					return false
				}
			}
			continue
		}
		if !hasExplicitPattern && !seenPositionalPattern {
			// First positional argument is the search pattern, not a file path.
			seenPositionalPattern = true
			continue
		}
		if looksLikePathToken(tok) && !isSafeReadArg(tok) {
			return false
		}
	}
	return true
}

func hasUnsafeLeadingEnv(tokens []string) bool {
	checkVar := func(tok string) bool {
		k, _, ok := strings.Cut(tok, "=")
		if !ok {
			return false
		}
		ku := strings.ToUpper(k)
		// Explicitly allow harmless non-interactive Git terminal flag.
		if ku == "GIT_TERMINAL_PROMPT" {
			return false
		}
		switch ku {
		case "PATH", "IFS", "ENV", "BASH_ENV", "SHELLOPTS", "PS4", "NODE_OPTIONS",
			"PYTHONPATH", "PYTHONSTARTUP", "PYTHONHOME", "BROWSER", "EDITOR", "VISUAL", "PAGER":
			return true
		}
		for _, prefix := range []string{"LD_", "DYLD_", "GIT_", "PERL", "RUBY", "PYTHON"} {
			if strings.HasPrefix(ku, prefix) {
				return true
			}
		}
		return false
	}

	i := 0
	for i < len(tokens) {
		tok := tokens[i]
		if isEnvAssignment(tok) {
			if checkVar(tok) {
				return true
			}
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
					if checkVar(tokens[i]) {
						return true
					}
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
	return false
}

func allPathArgsWithin(args []string, home, cwd, wsRoot, sessionBrainDir string) bool {
	inAllowed := func(raw string) bool {
		if raw == "/dev/null" {
			return true
		}
		resolved := resolveCandidatePath(raw, home, cwd)
		if resolved == "" {
			return false
		}
		if wsRoot != "" && isWithinDir(resolved, wsRoot) {
			return true
		}
		return sessionBrainDir != "" && isWithinDir(resolved, sessionBrainDir)
	}
	for _, tok := range args {
		for _, cand := range extractPathCandidatesFromToken(tok) {
			if strings.HasPrefix(cand, "-") {
				continue
			}
			if looksLikePathToken(cand) && !inAllowed(cand) {
				return false
			}
		}
	}
	return true
}

func looksLikePathToken(tok string) bool {
	return strings.HasPrefix(tok, "/") ||
		strings.HasPrefix(tok, "~") ||
		strings.HasPrefix(tok, "$HOME") ||
		strings.HasPrefix(tok, "${HOME}") ||
		strings.HasPrefix(tok, "../") ||
		tok == ".." ||
		strings.ContainsRune(tok, '/')
}

func isAutoAllowSafeGit(args []string, home, cwd, wsRoot string) bool {
	// Verify global flags before subcommand: reject arbitrary config/exec injection
	// (-c, --config-env, --exec-path) and keep -C/--work-tree/--git-dir inside wsRoot.
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" || !strings.HasPrefix(a, "-") {
			break
		}
		if a == "-c" || a == "--config-env" || a == "--exec-path" ||
			strings.HasPrefix(a, "-c") || strings.HasPrefix(a, "--config-env=") || strings.HasPrefix(a, "--exec-path=") {
			return false
		}
		if (a == "-C" || a == "--work-tree" || a == "--git-dir") && i+1 < len(args) {
			resolved := resolveCandidatePath(args[i+1], home, cwd)
			if resolved == "" || !isWithinDir(resolved, wsRoot) {
				return false
			}
			i++
		} else if strings.HasPrefix(a, "-C") && len(a) > 2 {
			val := strings.TrimPrefix(a[2:], "=")
			resolved := resolveCandidatePath(val, home, cwd)
			if resolved == "" || !isWithinDir(resolved, wsRoot) {
				return false
			}
		} else if strings.HasPrefix(a, "--work-tree=") || strings.HasPrefix(a, "--git-dir=") {
			val := a[strings.IndexByte(a, '=')+1:]
			resolved := resolveCandidatePath(val, home, cwd)
			if resolved == "" || !isWithinDir(resolved, wsRoot) {
				return false
			}
		} else if a == "--namespace" || a == "--super-prefix" {
			i++
		}
	}

	sub, subArgs, ok := extractGitSubcommand(args)
	if !ok {
		return false
	}
	for _, a := range subArgs {
		if a == "--upload-pack" || strings.HasPrefix(a, "--upload-pack=") ||
			a == "--exec" || strings.HasPrefix(a, "--exec=") ||
			a == "--ext-diff" || a == "--no-index" ||
			a == "--output" || strings.HasPrefix(a, "--output=") {
			return false
		}
	}
	switch sub {
	case "status", "diff", "log", "show", "rev-parse", "fetch", "ls-files", "ls-tree",
		"symbolic-ref", "describe", "shortlog", "blame", "merge-base", "check-ignore":
		return true
	case "branch":
		// Read-only listing flags only; reject branch deletion/renaming/creation.
		for _, a := range subArgs {
			switch a {
			case "-a", "--all", "-r", "--remotes", "-v", "-vv", "--list", "--show-current", "--merged", "--no-merged", "--contains":
				continue
			default:
				return false
			}
		}
		return true
	case "worktree":
		return len(subArgs) > 0 && subArgs[0] == "list"
	case "merge":
		return isFastForwardOnlyMerge(subArgs)
	default:
		return false
	}
}

func isAutoAllowSafeGo(args []string, home, cwd, wsRoot, sessionBrainDir string) bool {
	if len(args) == 0 {
		return false
	}
	outputAllowed := func(raw string) bool {
		if raw == "" {
			return false
		}
		if raw == "/dev/null" {
			return true
		}
		resolved := resolveCandidatePath(raw, home, cwd)
		if resolved == "" {
			return false
		}
		if wsRoot != "" && isWithinDir(resolved, wsRoot) {
			return true
		}
		return sessionBrainDir != "" && isWithinDir(resolved, sessionBrainDir)
	}
	for i := 1; i < len(args); i++ {
		a := args[i]
		if a == "-exec" || strings.HasPrefix(a, "-exec=") ||
			a == "-toolexec" || strings.HasPrefix(a, "-toolexec=") {
			return false
		}
		if a == "-o" {
			if i+1 >= len(args) || !outputAllowed(args[i+1]) {
				return false
			}
			i++
			continue
		}
		if strings.HasPrefix(a, "-o") && len(a) > 2 {
			val := strings.TrimPrefix(a[2:], "=")
			if !outputAllowed(val) {
				return false
			}
			continue
		}
	}
	if !allPathArgsWithin(args[1:], home, cwd, wsRoot, sessionBrainDir) {
		return false
	}
	switch args[0] {
	case "test", "vet", "build", "list", "fmt", "doc", "env", "version":
		return true
	case "mod":
		return len(args) >= 2 && (args[1] == "verify" || args[1] == "graph" || args[1] == "why")
	default:
		return false
	}
}

func isAutoAllowSafeNodePM(args []string, home, cwd, wsRoot string) bool {
	if len(args) == 0 {
		return false
	}
	for _, a := range args {
		if a == "--prefix" || strings.HasPrefix(a, "--prefix=") ||
			a == "-C" || (strings.HasPrefix(a, "-C") && len(a) > 2) ||
			a == "--dir" || strings.HasPrefix(a, "--dir=") {
			return false
		}
	}
	if !allPathArgsWithin(args[1:], home, cwd, wsRoot, "") {
		return false
	}
	switch args[0] {
	case "test", "lint", "typecheck", "check", "build", "fmt", "format":
		return true
	case "run":
		if len(args) < 2 {
			return false
		}
		script := strings.ToLower(strings.TrimSpace(args[1]))
		switch script {
		case "test", "lint", "typecheck", "check", "build", "fmt", "format", "vet", "ci", "unit", "test:unit", "type-check":
			return true
		default:
			return false
		}
	default:
		return false
	}
}

func isAutoAllowSafeCargo(args []string, home, cwd, wsRoot string) bool {
	if len(args) == 0 {
		return false
	}
	if !allPathArgsWithin(args[1:], home, cwd, wsRoot, "") {
		return false
	}
	switch args[0] {
	case "test", "check", "clippy", "build", "fmt", "doc", "metadata":
		return true
	default:
		return false
	}
}

func isAutoAllowSafeMake(args []string, home, cwd, wsRoot string) bool {
	hasTarget := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-C" || a == "-f" || a == "--file" || a == "--makefile" || a == "--directory" {
			if i+1 >= len(args) {
				return false
			}
			resolved := resolveCandidatePath(args[i+1], home, cwd)
			if resolved == "" || !isWithinDir(resolved, wsRoot) {
				return false
			}
			i++
			continue
		}
		if (strings.HasPrefix(a, "-C") || strings.HasPrefix(a, "-f")) && len(a) > 2 {
			val := strings.TrimPrefix(a[2:], "=")
			resolved := resolveCandidatePath(val, home, cwd)
			if resolved == "" || !isWithinDir(resolved, wsRoot) {
				return false
			}
			continue
		}
		if strings.HasPrefix(a, "--file=") || strings.HasPrefix(a, "--makefile=") || strings.HasPrefix(a, "--directory=") {
			val := a[strings.IndexByte(a, '=')+1:]
			resolved := resolveCandidatePath(val, home, cwd)
			if resolved == "" || !isWithinDir(resolved, wsRoot) {
				return false
			}
			continue
		}
		if strings.HasPrefix(a, "-") {
			if !allPathArgsWithin([]string{a}, home, cwd, wsRoot, "") {
				return false
			}
			continue
		}
		if k, _, ok := strings.Cut(a, "="); ok {
			ku := strings.ToUpper(strings.TrimSpace(k))
			if ku == "SHELL" || ku == "MAKE" || ku == "PATH" {
				return false
			}
			if !allPathArgsWithin([]string{a}, home, cwd, wsRoot, "") {
				return false
			}
			continue
		}
		hasTarget = true
		switch strings.ToLower(a) {
		case "test", "check", "lint", "build", "vet", "fmt", "format", "typecheck":
		default:
			return false
		}
	}
	return hasTarget
}

// isAutoAllowSessionBrainScript returns true iff an interpreter (python3/node/sh)
// invokes a script file residing strictly within the current session's brain
// directory, using only strictly allowlisted interpreter flags (no inline code
// execution or module/preload injection) and no out-of-bounds path arguments.
func isAutoAllowSessionBrainScript(cmdName string, args []string, home, cwd, sessionBrainDir string, isSafeReadArg func(string) bool) bool {
	if sessionBrainDir == "" || len(args) == 0 {
		return false
	}
	isAllowedFlag := func(flag string) bool {
		switch cmdName {
		case "python", "python3":
			if !strings.HasPrefix(flag, "-") || strings.HasPrefix(flag, "--") || len(flag) < 2 {
				return false
			}
			for _, ch := range flag[1:] {
				switch ch {
				case 'u', 'B', 'E', 's', 'S', 'I', 'O':
				default:
					return false
				}
			}
			return true
		case "sh", "bash", "zsh":
			if !strings.HasPrefix(flag, "-") || strings.HasPrefix(flag, "--") || len(flag) < 2 {
				return false
			}
			for _, ch := range flag[1:] {
				switch ch {
				case 'e', 'u', 'x':
				default:
					return false
				}
			}
			return true
		default:
			// node and others: reject all interpreter flags (e.g. -e, --eval, -r, --require, --import).
			return false
		}
	}

	scriptArg := ""
	scriptIdx := -1
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			if i+1 < len(args) {
				scriptArg = args[i+1]
				scriptIdx = i + 1
			}
			break
		}
		if strings.HasPrefix(a, "-") {
			if !isAllowedFlag(a) {
				return false
			}
			continue
		}
		scriptArg = a
		scriptIdx = i
		break
	}
	if scriptArg == "" {
		return false
	}
	resolved := resolveCandidatePath(scriptArg, home, cwd)
	if resolved == "" || !isWithinDir(resolved, sessionBrainDir) {
		return false
	}
	if scriptIdx >= 0 && scriptIdx+1 < len(args) {
		for _, tok := range args[scriptIdx+1:] {
			for _, cand := range extractPathCandidatesFromToken(tok) {
				if strings.HasPrefix(cand, "-") {
					continue
				}
				if looksLikePathToken(cand) && !isSafeReadArg(cand) {
					return false
				}
			}
		}
	}
	return true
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
			if v, blocked := evaluateDeviceOrNonRegularPath(p, home, cwd); blocked {
				return v
			}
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

func extractCWDArg(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	for _, key := range []string{"Cwd", "cwd", "WorkingDirectory", "workingDirectory"} {
		if v, ok := m[key].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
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

// staticBlockingDevicePaths lists blocking or infinite device paths that must
// never be read from or written to (preventing hangs and unbounded reads).
// /dev/null is intentionally NOT in this set and remains allowed.
var staticBlockingDevicePaths = map[string]struct{}{
	"/dev/zero":    {},
	"/dev/random":  {},
	"/dev/urandom": {},
	"/dev/tty":     {},
	"/dev/full":    {},
	"/dev/stdin":   {},
	"/dev/stdout":  {},
	"/dev/stderr":  {},
	"/dev/fd/0":    {},
	"/dev/fd/1":    {},
	"/dev/fd/2":    {},
}

// safeEnvExampleNames lists non-secret template/example .env.* filenames
// explicitly exempted from arbitrary-depth .env.* sensitive file protection.
var safeEnvExampleNames = map[string]struct{}{
	".env.example":  {},
	".env.sample":   {},
	".env.template": {},
	".env.dist":     {},
	".env.defaults": {},
}

func isBlockingDevicePath(raw, resolved string) (bool, string) {
	check := func(p string) (bool, string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return false, ""
		}
		cleaned := filepath.ToSlash(filepath.Clean(p))
		if cleaned == "/dev/null" {
			return false, ""
		}
		if _, ok := staticBlockingDevicePaths[cleaned]; ok {
			return true, cleaned
		}
		// Match /proc/<pid|self|thread-self>/fd/{0,1,2}.
		if strings.HasPrefix(cleaned, "/proc/") {
			parts := strings.Split(strings.TrimPrefix(cleaned, "/proc/"), "/")
			if len(parts) == 3 && parts[0] != "" && parts[1] == "fd" &&
				(parts[2] == "0" || parts[2] == "1" || parts[2] == "2") {
				return true, cleaned
			}
		}
		return false, ""
	}
	if hit, label := check(raw); hit {
		return true, label
	}
	if hit, label := check(resolved); hit {
		return true, label
	}
	return false, ""
}

func checkNonRegularFile(resolved string) (bool, string) {
	if resolved == "" || filepath.Clean(resolved) == "/dev/null" {
		return false, ""
	}
	info, err := os.Stat(resolved)
	if err != nil || info.IsDir() {
		return false, ""
	}
	mode := info.Mode()
	switch {
	case mode&os.ModeNamedPipe != 0:
		return true, "named pipe (FIFO)"
	case mode&os.ModeSocket != 0:
		return true, "Unix domain socket"
	case mode&os.ModeDevice != 0 || mode&os.ModeCharDevice != 0:
		return true, "device file"
	default:
		return false, ""
	}
}

func evaluateDeviceOrNonRegularPath(target, home, cwd string) (Verdict, bool) {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" || trimmed == "/dev/null" {
		return Verdict{}, false
	}
	resolved := resolveCandidatePath(trimmed, home, cwd)
	if hit, label := isBlockingDevicePath(trimmed, resolved); hit {
		return Verdict{
			Decision: DecisionDeny,
			Reason:   SanitizeTerminalText(fmt.Sprintf("access to blocking/infinite device path %s is forbidden", label)),
			RuleID:   "blocking-device",
		}, true
	}
	if hit, kind := checkNonRegularFile(resolved); hit {
		return Verdict{
			Decision: DecisionDeny,
			Reason:   SanitizeTerminalText(fmt.Sprintf("access to non-regular file (%s) %q is forbidden", kind, trimmed)),
			RuleID:   "non-regular-file",
		}, true
	}
	return Verdict{}, false
}

// matchSensitiveArbitraryDepthPath protects sensitive directories and secret
// file patterns at ANY repo or subdirectory depth:
//   - **/.ssh/**, **/.aws/**, **/.gnupg/**, **/.kube/**
//   - **/.env and **/.env.* (exempting safe templates: .env.example, .env.sample, .env.template, .env.dist, .env.defaults)
//   - **/*.key, **/*.pem, **/*.p12, **/*.pfx
//   - **/.npmrc, **/id_rsa, **/id_ed25519, **/id_dsa, **/id_ecdsa
func matchSensitiveArbitraryDepthPath(raw, resolved string) (bool, string) {
	check := func(p string) (bool, string) {
		p = strings.TrimSpace(p)
		if p == "" || strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://") {
			return false, ""
		}
		slash := filepath.ToSlash(filepath.Clean(p))
		if slash == "" || slash == "." || slash == "/" {
			return false, ""
		}
		parts := strings.Split(slash, "/")
		for _, seg := range parts {
			low := strings.ToLower(seg)
			switch low {
			case ".ssh":
				return true, "**/.ssh/**"
			case ".aws":
				return true, "**/.aws/**"
			case ".gnupg":
				return true, "**/.gnupg/**"
			case ".kube":
				return true, "**/.kube/**"
			}
		}
		base := strings.ToLower(parts[len(parts)-1])
		switch base {
		case ".env":
			return true, "**/.env"
		case ".npmrc":
			return true, "**/.npmrc"
		case "id_rsa":
			return true, "**/id_rsa"
		case "id_ed25519":
			return true, "**/id_ed25519"
		case "id_dsa":
			return true, "**/id_dsa"
		case "id_ecdsa":
			return true, "**/id_ecdsa"
		}
		if strings.HasPrefix(base, ".env.") && len(base) > len(".env.") {
			if _, safe := safeEnvExampleNames[base]; !safe {
				return true, "**/.env.*"
			}
		}
		for _, ext := range []string{".key", ".pem", ".p12", ".pfx"} {
			if strings.HasSuffix(base, ext) && len(base) > len(ext) {
				return true, "**/*" + ext
			}
		}
		return false, ""
	}
	if hit, label := check(resolved); hit {
		return true, label
	}
	return check(raw)
}

func matchProtectedPath(raw, home, cwd string, protectedRoots, allowedSubpaths []string) (bool, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false, ""
	}

	resolved := resolveCandidatePath(trimmed, home, cwd)

	// Arbitrary-depth sensitive files/directories are always protected, even inside
	// a worker worktree or allowed subpath.
	if hit, label := matchSensitiveArbitraryDepthPath(trimmed, resolved); hit {
		return true, label
	}

	// Literal home-relative match first so expressions like "~/.ssh/id_rsa" or
	// "$HOME/.gemini/config" match even when HomeDir differs or is empty.
	if rel, ok := stripHomeVarPrefix(trimmed); ok {
		cleanRel := cleanRelativePath(rel)
		if home != "" {
			homeResolved := resolveCandidatePath(filepath.Join(home, cleanRel), home, "")
			if isAllowedSubpath(homeResolved, allowedSubpaths) {
				return false, ""
			}
		}
		for _, protRel := range defaultProtectedRelPaths {
			if cleanRel == protRel || strings.HasPrefix(cleanRel, protRel+"/") {
				return true, "~/" + protRel
			}
		}
	}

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
	// Handle attached short-flag paths like -i~/.ssh/id_rsa, -f/etc/passwd, -f../secret.
	if len(tok) > 2 && tok[0] == '-' && tok[1] != '-' {
		rest := tok[2:]
		if looksLikePathToken(rest) {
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
