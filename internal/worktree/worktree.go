package worktree

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"rex-bots/internal/config"
)

const (
	// BranchPrefix namespaces all worktree branches managed by rex-bots.
	BranchPrefix = "rexbots/"

	guardRelDir           = ".agents"
	hooksRelPath          = ".agents/hooks.json"
	scriptRelPath         = ".agents/rexbots-guard.sh"
	claudeGuardRelDir     = ".claude"
	claudeSettingsRelPath = ".claude/settings.json"
	claudeScriptRelPath   = ".claude/rexbots-guard.sh"
	excludeHeading        = "# rex-bots local guard excludes"
)

var (
	// ErrInvalidSpec indicates invalid input parameters.
	ErrInvalidSpec = errors.New("worktree: invalid spec")

	// ErrNotGitRepo indicates the target path is not inside a valid git repository.
	ErrNotGitRepo = errors.New("worktree: not a git repository")

	// ErrTrackedHooksConflict indicates the repository already tracks .agents/hooks.json
	// or .agents/rexbots-guard.sh, or an unmanaged .agents/hooks.json already exists;
	// rex-bots refuses to overwrite existing non-managed guard files.
	ErrTrackedHooksConflict = errors.New("worktree: refusing to overwrite existing guard file")

	// ErrNotIgnoredDir indicates a requested shared directory is not git-ignored
	// and copying it would pollute git status.
	ErrNotIgnoredDir = errors.New("worktree: shared directory is not git-ignored")

	// ErrUnsafeBranch indicates a refusal to delete a branch not owned by rex-bots.
	ErrUnsafeBranch = errors.New("worktree: refusing to delete non-rexbots branch")
)

// excludeLocks serializes concurrent updates to the same git info/exclude file
// across multiple worktrees sharing a repository's common git directory.
var excludeLocks sync.Map // map[string]*sync.Mutex

func lockExcludeFile(path string) func() {
	clean := filepath.Clean(path)
	v, _ := excludeLocks.LoadOrStore(clean, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// CreateSpec describes how to create an isolated worker git worktree.
type CreateSpec struct {
	// RepoPath is the path to the source git repository.
	RepoPath string

	// RepoSlug is a safe identifier for organizing worktrees under WorktreesRoot.
	// When empty, it is derived from the repository's base directory name.
	RepoSlug string

	// SpaceSlug is the space slug used in the branch name: rexbots/<slug>-<id6>.
	SpaceSlug string

	// DispatchID uniquely identifies this worker dispatch (e.g. "dsp_a1b2c3d4").
	DispatchID string

	// BaseRef is the git ref to branch from (defaults to "HEAD").
	BaseRef string

	// WorktreePath optionally overrides the destination path. When empty, it is
	// computed under Manager.WorktreesRoot/<repoSlug>/<dispatchID>.
	WorktreePath string

	// SharedIgnoredDirs lists repository-relative ignored directories (e.g.
	// "node_modules") to clone via APFS `cp -cR` (with safe fallback copy).
	// Missing directories in RepoPath are skipped.
	SharedIgnoredDirs []string

	// InjectGuard controls whether local harness PreToolUse guard files
	// + git info/exclude rules are installed. Defaults to true when HookCommand
	// or HookScript is non-empty.
	InjectGuard bool

	// Harness specifies which agent harness will run in this worktree
	// ("agy", "claude", "codex", "gemini", "opencode"). Empty defaults to "agy".
	// Harnesses that do not support PreToolUse hooks skip file injection cleanly.
	Harness string

	// HookCommand is the binary + optional arguments invoked by .agents/rexbots-guard.sh
	// (for example, `rex-bots guard-hook --role worker`). Prefer HookArgs when the
	// binary path may contain spaces. Ignored if HookScript is set.
	HookCommand string

	// HookArgs specifies the exact argv (executable + args) for .agents/rexbots-guard.sh,
	// safely shell-quoted per argument to prevent shell word-splitting or injection.
	// Takes precedence over HookCommand when non-empty; ignored if HookScript is set.
	HookArgs []string

	// HookScript allows callers (such as orchestrator using guard.RenderWorkerGuardScript)
	// to supply the exact executable script written to .agents/rexbots-guard.sh.
	HookScript string
}

// Worktree describes a created isolated git worktree.
type Worktree struct {
	RepoRoot     string
	Path         string
	Branch       string
	BaseRef      string
	BaseCommit   string
	ExcludeFile  string
	GuardInjected bool
	ClonedDirs   []string
}

// RemoveSpec configures worktree teardown.
type RemoveSpec struct {
	RepoPath     string
	WorktreePath string
	Branch       string
	DeleteBranch bool
}

// Info represents one entry from `git worktree list --porcelain`.
type Info struct {
	Path   string
	Head   string
	Branch string
	Bare   bool
}

// Manager manages git worktree creation, guard injection, APFS cloning, and cleanup.
type Manager struct {
	WorktreesRoot string
}

// NewManager creates a Manager rooted at worktreesRoot (typically config.Paths.Worktrees).
func NewManager(worktreesRoot string) *Manager {
	return &Manager{
		WorktreesRoot: filepath.Clean(strings.TrimSpace(worktreesRoot)),
	}
}

// BranchName computes the canonical branch name `rexbots/<slug>-<id6>`.
func BranchName(slug, dispatchID string) (string, error) {
	cleanSlug := sanitizeRefToken(slug)
	if cleanSlug == "" {
		return "", fmt.Errorf("%w: invalid space slug %q for branch name", ErrInvalidSpec, slug)
	}
	idToken := strings.TrimPrefix(strings.TrimSpace(dispatchID), "dsp_")
	idToken = strings.ReplaceAll(idToken, "-", "")
	idToken = sanitizeRefToken(idToken)
	if idToken == "" {
		return "", fmt.Errorf("%w: invalid dispatch id %q for branch name", ErrInvalidSpec, dispatchID)
	}
	if len(idToken) > 6 {
		idToken = idToken[:6]
	}
	return BranchPrefix + cleanSlug + "-" + idToken, nil
}

// Create creates an isolated git worktree on branch `rexbots/<slug>-<id6>`,
// optionally clones shared ignored directories via APFS `cp -cR`, and injects
// non-polluting local `.agents/hooks.json` + `.agents/rexbots-guard.sh` via
// `git rev-parse --git-path info/exclude`.
// If any step after `git worktree add` fails, the worktree and branch are
// rolled back cleanly.
func (m *Manager) Create(ctx context.Context, spec CreateSpec) (*Worktree, error) {
	if strings.TrimSpace(spec.RepoPath) == "" {
		return nil, fmt.Errorf("%w: repo_path is required", ErrInvalidSpec)
	}
	if strings.TrimSpace(spec.DispatchID) == "" {
		return nil, fmt.Errorf("%w: dispatch_id is required", ErrInvalidSpec)
	}

	repoRoot, err := resolveRepoRoot(ctx, spec.RepoPath)
	if err != nil {
		return nil, err
	}

	branch, err := BranchName(spec.SpaceSlug, spec.DispatchID)
	if err != nil {
		return nil, err
	}

	baseRef := strings.TrimSpace(spec.BaseRef)
	if baseRef == "" {
		baseRef = "HEAD"
	}
	baseCommit, err := gitOutput(ctx, repoRoot, "rev-parse", "--verify", baseRef+"^{commit}")
	if err != nil {
		return nil, fmt.Errorf("%w: invalid base_ref %q: %v", ErrInvalidSpec, baseRef, err)
	}

	wtPath := strings.TrimSpace(spec.WorktreePath)
	if wtPath == "" {
		if m == nil || strings.TrimSpace(m.WorktreesRoot) == "" || m.WorktreesRoot == "." {
			return nil, fmt.Errorf("%w: worktree path or Manager.WorktreesRoot is required", ErrInvalidSpec)
		}
		repoSlug := strings.TrimSpace(spec.RepoSlug)
		if repoSlug == "" {
			repoSlug = sanitizeRefToken(filepath.Base(repoRoot))
		}
		if repoSlug == "" {
			repoSlug = "repo"
		}
		wtPath = filepath.Join(m.WorktreesRoot, repoSlug, sanitizeRefToken(spec.DispatchID))
	}
	wtPath, err = filepath.Abs(wtPath)
	if err != nil {
		return nil, fmt.Errorf("worktree: resolve worktree path: %w", err)
	}
	wtPath = filepath.Clean(wtPath)

	if _, statErr := os.Stat(wtPath); statErr == nil {
		return nil, fmt.Errorf("%w: target worktree path already exists: %s", ErrInvalidSpec, wtPath)
	}
	if err := config.EnsureDir(filepath.Dir(wtPath), config.DirPerm); err != nil {
		return nil, fmt.Errorf("worktree: prepare parent dir: %w", err)
	}

	harnessName := normalizeHarnessName(spec.Harness)
	injectGuard := (spec.InjectGuard || strings.TrimSpace(spec.HookCommand) != "" || len(spec.HookArgs) > 0 || strings.TrimSpace(spec.HookScript) != "") && harnessSupportsPreToolHooks(harnessName)
	if injectGuard {
		// Fail fast before creating the worktree if baseRef already tracks guard files.
		for _, rel := range guardRelPathsForHarness(harnessName) {
			if tracked, err := isTrackedInRef(ctx, repoRoot, baseRef, rel); err != nil {
				return nil, err
			} else if tracked {
				return nil, fmt.Errorf("%w: %s is already tracked in %s", ErrTrackedHooksConflict, rel, baseRef)
			}
		}
	}

	if _, err := gitOutput(ctx, repoRoot, "worktree", "add", "-b", branch, wtPath, baseRef); err != nil {
		return nil, fmt.Errorf("worktree: git worktree add failed: %w", err)
	}

	rollback := func() {
		_ = m.Remove(context.Background(), RemoveSpec{
			RepoPath:     repoRoot,
			WorktreePath: wtPath,
			Branch:       branch,
			DeleteBranch: true,
		})
	}

	var cloned []string
	for _, rel := range spec.SharedIgnoredDirs {
		cleanRel, err := validateRelativeSubpath(rel)
		if err != nil {
			rollback()
			return nil, err
		}
		src := filepath.Join(repoRoot, cleanRel)
		info, statErr := os.Stat(src)
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if statErr != nil {
			rollback()
			return nil, fmt.Errorf("worktree: stat shared dir %s: %w", cleanRel, statErr)
		}
		if !info.IsDir() {
			rollback()
			return nil, fmt.Errorf("%w: shared path %q is not a directory", ErrInvalidSpec, cleanRel)
		}
		ignored, err := isGitIgnored(ctx, repoRoot, cleanRel)
		if err != nil {
			rollback()
			return nil, err
		}
		if !ignored {
			rollback()
			return nil, fmt.Errorf("%w: %q is not ignored by git in %s", ErrNotIgnoredDir, cleanRel, repoRoot)
		}
		dst := filepath.Join(wtPath, cleanRel)
		if err := os.MkdirAll(filepath.Dir(dst), config.DirPerm); err != nil {
			rollback()
			return nil, fmt.Errorf("worktree: mkdir for shared dir %s: %w", cleanRel, err)
		}
		if _, err := CopyDirCloneOrFallback(ctx, src, dst); err != nil {
			rollback()
			return nil, fmt.Errorf("worktree: copy shared dir %s: %w", cleanRel, err)
		}
		cloned = append(cloned, cleanRel)
	}

	var excludeFile string
	if injectGuard {
		excludeFile, err = injectLocalGuardForHarness(ctx, wtPath, harnessName, spec.HookArgs, spec.HookCommand, spec.HookScript)
		if err != nil {
			rollback()
			return nil, err
		}
	}

	return &Worktree{
		RepoRoot:      repoRoot,
		Path:          wtPath,
		Branch:        branch,
		BaseRef:       baseRef,
		BaseCommit:    baseCommit,
		ExcludeFile:   excludeFile,
		GuardInjected: injectGuard,
		ClonedDirs:    cloned,
	}, nil
}

// InjectLocalGuard installs `.agents/hooks.json` and `.agents/rexbots-guard.sh`
// inside worktreePath and registers them in `git rev-parse --git-path info/exclude`
// so `git status --porcelain` remains clean. It refuses to overwrite tracked or
// pre-existing unmanaged `.agents/hooks.json` files.
func InjectLocalGuard(ctx context.Context, worktreePath, hookCommand, hookScript string) (string, error) {
	return injectLocalGuardForHarness(ctx, worktreePath, "agy", nil, hookCommand, hookScript)
}

// InjectLocalGuardForHarness installs harness-appropriate PreToolUse guard files
// (`.agents/hooks.json` for agy, `.claude/settings.json` for claude) excluded via
// `.git/info/exclude`. For harnesses without PreToolUse hook support, it is a no-op.
func InjectLocalGuardForHarness(ctx context.Context, worktreePath, harnessName, hookCommand, hookScript string) (string, error) {
	return injectLocalGuardForHarness(ctx, worktreePath, harnessName, nil, hookCommand, hookScript)
}

func normalizeHarnessName(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return "agy"
	}
	return n
}

func harnessSupportsPreToolHooks(harnessName string) bool {
	switch normalizeHarnessName(harnessName) {
	case "codex", "gemini", "opencode":
		return false
	default:
		return true
	}
}

func guardRelPathsForHarness(harnessName string) []string {
	switch normalizeHarnessName(harnessName) {
	case "claude":
		return []string{claudeSettingsRelPath, claudeScriptRelPath}
	case "codex", "gemini", "opencode":
		return nil
	default:
		return []string{hooksRelPath, scriptRelPath}
	}
}

func injectLocalGuardForHarness(ctx context.Context, worktreePath, harnessName string, hookArgs []string, hookCommand, hookScript string) (string, error) {
	h := normalizeHarnessName(harnessName)
	if !harnessSupportsPreToolHooks(h) {
		return "", nil
	}
	if h == "claude" {
		return injectClaudeLocalGuard(ctx, worktreePath, hookArgs, hookCommand, hookScript)
	}
	return injectLocalGuard(ctx, worktreePath, hookArgs, hookCommand, hookScript)
}

func injectClaudeLocalGuard(ctx context.Context, worktreePath string, hookArgs []string, hookCommand, hookScript string) (string, error) {
	wtAbs, err := filepath.Abs(strings.TrimSpace(worktreePath))
	if err != nil {
		return "", fmt.Errorf("worktree: resolve path: %w", err)
	}

	for _, rel := range []string{claudeSettingsRelPath, claudeScriptRelPath} {
		tracked, err := isTrackedInWorktree(ctx, wtAbs, rel)
		if err != nil {
			return "", err
		}
		if tracked {
			return "", fmt.Errorf("%w: %s is tracked in worktree %s", ErrTrackedHooksConflict, rel, wtAbs)
		}
	}

	claudeDir := filepath.Join(wtAbs, claudeGuardRelDir)
	scriptAbs := filepath.Join(wtAbs, claudeScriptRelPath)
	settingsAbs := filepath.Join(wtAbs, claudeSettingsRelPath)
	for _, p := range []string{claudeDir, scriptAbs, settingsAbs} {
		if info, err := os.Lstat(p); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: refusing to write through symlink %s", ErrInvalidSpec, p)
		}
	}

	// Refuse to silently overwrite an existing untracked, unmanaged .claude/settings.json.
	if rawExisting, err := os.ReadFile(settingsAbs); err == nil {
		trimmed := bytes.TrimSpace(rawExisting)
		if len(trimmed) > 0 && !isManagedClaudeSettingsJSON(trimmed) {
			return "", fmt.Errorf("%w: untracked unmanaged %s already exists in %s", ErrTrackedHooksConflict, claudeSettingsRelPath, wtAbs)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("worktree: inspect existing %s: %w", claudeSettingsRelPath, err)
	}

	scriptContent, err := resolveGuardScriptContent(hookArgs, hookCommand, hookScript)
	if err != nil {
		return "", err
	}

	settingsBytes, err := renderClaudeSettingsJSON("./" + claudeScriptRelPath)
	if err != nil {
		return "", fmt.Errorf("worktree: render claude settings.json: %w", err)
	}

	excludePath, err := resolveExcludePath(ctx, wtAbs)
	if err != nil {
		return "", err
	}
	if err := ensureExcludeEntries(excludePath, []string{claudeSettingsRelPath, claudeScriptRelPath}); err != nil {
		return "", err
	}

	if err := config.EnsureDir(claudeDir, config.DirPerm); err != nil {
		return "", fmt.Errorf("worktree: mkdir .claude: %w", err)
	}
	if err := config.WriteFileAtomic(scriptAbs, []byte(scriptContent), 0o700); err != nil {
		return "", fmt.Errorf("worktree: write claude guard script: %w", err)
	}
	if err := config.WriteFileAtomic(settingsAbs, settingsBytes, config.FilePerm); err != nil {
		return "", fmt.Errorf("worktree: write claude settings.json: %w", err)
	}

	return excludePath, nil
}

func resolveGuardScriptContent(hookArgs []string, hookCommand, hookScript string) (string, error) {
	if strings.TrimSpace(hookScript) != "" {
		return hookScript, nil
	}
	argv := hookArgs
	if len(argv) == 0 {
		cmdStr := strings.TrimSpace(hookCommand)
		if cmdStr == "" {
			argv = []string{"rex-bots", "guard-hook", "--role", "worker"}
		} else {
			var parseErr error
			argv, parseErr = parseSafeHookCommand(cmdStr)
			if parseErr != nil {
				return "", parseErr
			}
		}
	}
	return renderCommandWrapperScript(argv)
}

func isManagedClaudeSettingsJSON(raw []byte) bool {
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal(raw, &parsed); err != nil || len(parsed) != 1 {
		return false
	}
	hooksRaw, ok := parsed["hooks"]
	if !ok {
		return false
	}
	var hooks struct {
		PreToolUse []hookMatcherGroup `json:"PreToolUse"`
	}
	if err := json.Unmarshal(hooksRaw, &hooks); err != nil || len(hooks.PreToolUse) != 1 {
		return false
	}
	if len(hooks.PreToolUse[0].Hooks) != 1 {
		return false
	}
	return strings.Contains(hooks.PreToolUse[0].Hooks[0].Command, "rexbots-guard.sh")
}

func renderClaudeSettingsJSON(command string) ([]byte, error) {
	cfg := map[string]any{
		"hooks": map[string]any{
			"PreToolUse": []hookMatcherGroup{
				{
					Matcher: "*",
					Hooks: []hookHandlerEntry{
						{
							Type:    "command",
							Command: command,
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

func injectLocalGuard(ctx context.Context, worktreePath string, hookArgs []string, hookCommand, hookScript string) (string, error) {
	wtAbs, err := filepath.Abs(strings.TrimSpace(worktreePath))
	if err != nil {
		return "", fmt.Errorf("worktree: resolve path: %w", err)
	}

	for _, rel := range []string{hooksRelPath, scriptRelPath} {
		tracked, err := isTrackedInWorktree(ctx, wtAbs, rel)
		if err != nil {
			return "", err
		}
		if tracked {
			return "", fmt.Errorf("%w: %s is tracked in worktree %s", ErrTrackedHooksConflict, rel, wtAbs)
		}
	}

	agentsDir := filepath.Join(wtAbs, guardRelDir)
	scriptAbs := filepath.Join(wtAbs, scriptRelPath)
	hooksAbs := filepath.Join(wtAbs, hooksRelPath)
	for _, p := range []string{agentsDir, scriptAbs, hooksAbs} {
		if info, err := os.Lstat(p); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: refusing to write through symlink %s", ErrInvalidSpec, p)
		}
	}

	// Refuse to silently overwrite an existing untracked, unmanaged .agents/hooks.json.
	if rawExisting, err := os.ReadFile(hooksAbs); err == nil {
		trimmed := bytes.TrimSpace(rawExisting)
		if len(trimmed) > 0 && !isManagedHooksJSON(trimmed) {
			return "", fmt.Errorf("%w: untracked unmanaged %s already exists in %s", ErrTrackedHooksConflict, hooksRelPath, wtAbs)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("worktree: inspect existing %s: %w", hooksRelPath, err)
	}

	scriptContent := hookScript
	if strings.TrimSpace(scriptContent) == "" {
		argv := hookArgs
		if len(argv) == 0 {
			cmdStr := strings.TrimSpace(hookCommand)
			if cmdStr == "" {
				argv = []string{"rex-bots", "guard-hook", "--role", "worker"}
			} else {
				var parseErr error
				argv, parseErr = parseSafeHookCommand(cmdStr)
				if parseErr != nil {
					return "", parseErr
				}
			}
		}
		var renderErr error
		scriptContent, renderErr = renderCommandWrapperScript(argv)
		if renderErr != nil {
			return "", renderErr
		}
	}

	hooksBytes, err := renderHooksJSON("./rexbots-guard.sh")
	if err != nil {
		return "", fmt.Errorf("worktree: render hooks.json: %w", err)
	}

	excludePath, err := resolveExcludePath(ctx, wtAbs)
	if err != nil {
		return "", err
	}
	if err := ensureExcludeEntries(excludePath, []string{hooksRelPath, scriptRelPath}); err != nil {
		return "", err
	}

	if err := config.EnsureDir(agentsDir, config.DirPerm); err != nil {
		return "", fmt.Errorf("worktree: mkdir .agents: %w", err)
	}

	if err := config.WriteFileAtomic(scriptAbs, []byte(scriptContent), 0o700); err != nil {
		return "", fmt.Errorf("worktree: write guard script: %w", err)
	}
	if err := config.WriteFileAtomic(hooksAbs, hooksBytes, config.FilePerm); err != nil {
		return "", fmt.Errorf("worktree: write hooks.json: %w", err)
	}

	return excludePath, nil
}

func isManagedHooksJSON(raw []byte) bool {
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return false
	}
	if len(parsed) != 1 {
		return false
	}
	_, ok := parsed["rexbots-worker-guard"]
	return ok
}

// Remove tears down a worktree via `git worktree remove --force` (falling back
// to directory cleanup + `git worktree prune`) and optionally deletes the
// managed `rexbots/*` branch.
func (m *Manager) Remove(ctx context.Context, spec RemoveSpec) error {
	if strings.TrimSpace(spec.RepoPath) == "" || strings.TrimSpace(spec.WorktreePath) == "" {
		return fmt.Errorf("%w: repo_path and worktree_path are required", ErrInvalidSpec)
	}
	repoRoot, err := resolveRepoRoot(ctx, spec.RepoPath)
	if err != nil {
		return err
	}
	wtPath, err := filepath.Abs(spec.WorktreePath)
	if err != nil {
		return fmt.Errorf("worktree: resolve worktree_path: %w", err)
	}
	wtPath = filepath.Clean(wtPath)

	// Never allow removing the primary repository root itself.
	evalRepo, _ := filepath.EvalSymlinks(repoRoot)
	evalWT, _ := filepath.EvalSymlinks(wtPath)
	if wtPath == repoRoot || (evalRepo != "" && evalWT != "" && evalRepo == evalWT) {
		return fmt.Errorf("%w: refusing to remove main repository root %s", ErrInvalidSpec, repoRoot)
	}

	if spec.DeleteBranch && strings.TrimSpace(spec.Branch) != "" {
		if !strings.HasPrefix(spec.Branch, BranchPrefix) {
			return fmt.Errorf("%w: %q", ErrUnsafeBranch, spec.Branch)
		}
	}

	if _, err := gitOutput(ctx, repoRoot, "worktree", "remove", "--force", wtPath); err != nil {
		// If the directory was already removed externally, prune stale admin metadata.
		if _, statErr := os.Stat(wtPath); errors.Is(statErr, os.ErrNotExist) {
			if _, pruneErr := gitOutput(ctx, repoRoot, "worktree", "prune"); pruneErr != nil {
				return fmt.Errorf("worktree: prune after missing path: %w", pruneErr)
			}
		} else {
			return fmt.Errorf("worktree: git worktree remove failed: %w", err)
		}
	}
	// Ensure no empty leftover directory remains.
	_ = os.RemoveAll(wtPath)
	_, _ = gitOutput(ctx, repoRoot, "worktree", "prune")

	if spec.DeleteBranch && strings.TrimSpace(spec.Branch) != "" {
		// Ignore error if branch was already deleted or never created.
		if branchExists(ctx, repoRoot, spec.Branch) {
			if _, err := gitOutput(ctx, repoRoot, "branch", "-D", spec.Branch); err != nil {
				return fmt.Errorf("worktree: delete branch %s: %w", spec.Branch, err)
			}
		}
	}
	return nil
}

// StatusPorcelain returns `git status --porcelain` output for a worktree.
func StatusPorcelain(ctx context.Context, worktreePath string) (string, error) {
	out, err := gitOutputRaw(ctx, worktreePath, "status", "--porcelain")
	if err != nil {
		return "", fmt.Errorf("worktree: git status: %w", err)
	}
	return strings.TrimRight(out, "\r\n"), nil
}

// Diff returns the unified git diff relative to baseRef (defaults to HEAD).
func Diff(ctx context.Context, worktreePath, baseRef string) (string, error) {
	ref := strings.TrimSpace(baseRef)
	if ref == "" {
		ref = "HEAD"
	}
	out, err := gitOutputRaw(ctx, worktreePath, "diff", ref)
	if err != nil {
		return "", fmt.Errorf("worktree: git diff %s: %w", ref, err)
	}
	return out, nil
}

// List returns all registered worktrees for repoPath.
func List(ctx context.Context, repoPath string) ([]Info, error) {
	repoRoot, err := resolveRepoRoot(ctx, repoPath)
	if err != nil {
		return nil, err
	}
	raw, err := gitOutputRaw(ctx, repoRoot, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, fmt.Errorf("worktree: git worktree list: %w", err)
	}
	return parseWorktreeList(raw), nil
}

func parseWorktreeList(raw string) []Info {
	var (
		out []Info
		cur *Info
	)
	flush := func() {
		if cur != nil && cur.Path != "" {
			out = append(out, *cur)
		}
		cur = nil
	}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			flush()
			continue
		}
		switch {
		case strings.HasPrefix(line, "worktree "):
			flush()
			cur = &Info{Path: strings.TrimPrefix(line, "worktree ")}
		case cur == nil:
			continue
		case strings.HasPrefix(line, "HEAD "):
			cur.Head = strings.TrimPrefix(line, "HEAD ")
		case strings.HasPrefix(line, "branch "):
			cur.Branch = strings.TrimPrefix(strings.TrimPrefix(line, "branch "), "refs/heads/")
		case line == "bare":
			cur.Bare = true
		}
	}
	flush()
	return out
}

func resolveRepoRoot(ctx context.Context, repoPath string) (string, error) {
	abs, err := filepath.Abs(strings.TrimSpace(repoPath))
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrNotGitRepo, err)
	}
	out, err := gitOutput(ctx, abs, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("%w: %s: %v", ErrNotGitRepo, abs, err)
	}
	return filepath.Clean(out), nil
}

func resolveExcludePath(ctx context.Context, worktreePath string) (string, error) {
	raw, err := gitOutput(ctx, worktreePath, "rev-parse", "--git-path", "info/exclude")
	if err != nil {
		return "", fmt.Errorf("worktree: resolve info/exclude: %w", err)
	}
	if !filepath.IsAbs(raw) {
		raw = filepath.Join(worktreePath, raw)
	}
	return filepath.Clean(raw), nil
}

func ensureExcludeEntries(excludePath string, entries []string) error {
	unlock := lockExcludeFile(excludePath)
	defer unlock()

	if err := os.MkdirAll(filepath.Dir(excludePath), 0o755); err != nil {
		return fmt.Errorf("worktree: mkdir for info/exclude: %w", err)
	}

	var existing []byte
	if raw, err := os.ReadFile(excludePath); err == nil {
		existing = raw
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("worktree: read info/exclude: %w", err)
	}

	present := make(map[string]bool)
	for _, line := range strings.Split(string(existing), "\n") {
		present[strings.TrimSpace(line)] = true
	}

	var missing []string
	for _, e := range entries {
		norm := filepath.ToSlash(strings.TrimSpace(e))
		if norm == "" || present[norm] {
			continue
		}
		missing = append(missing, norm)
	}
	if len(missing) == 0 {
		return nil
	}

	var buf bytes.Buffer
	buf.Write(existing)
	if len(existing) > 0 && existing[len(existing)-1] != '\n' {
		buf.WriteByte('\n')
	}
	if !present[excludeHeading] {
		buf.WriteString(excludeHeading)
		buf.WriteByte('\n')
	}
	for _, m := range missing {
		buf.WriteString(m)
		buf.WriteByte('\n')
	}

	perm := os.FileMode(0o644)
	if info, err := os.Stat(excludePath); err == nil {
		perm = info.Mode().Perm()
	}
	return writeFileAtomicPreserveDirPerm(excludePath, buf.Bytes(), perm)
}

func writeFileAtomicPreserveDirPerm(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".exclude.tmp-*")
	if err != nil {
		return fmt.Errorf("worktree: create temp exclude file: %w", err)
	}
	tmpPath := f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmpPath)
	}
	if err := f.Chmod(perm); err != nil {
		cleanup()
		return err
	}
	if _, err := f.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("worktree: rename exclude file: %w", err)
	}
	return nil
}

func isTrackedInRef(ctx context.Context, repoRoot, ref, relPath string) (bool, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", repoRoot, "ls-tree", "-r", "--name-only", ref, "--", relPath)
	out, err := cmd.Output()
	if err != nil {
		return false, fmt.Errorf("worktree: check tracked file %s in %s: %w", relPath, ref, err)
	}
	return strings.TrimSpace(string(out)) != "", nil
}

func isTrackedInWorktree(ctx context.Context, worktreePath, relPath string) (bool, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", worktreePath, "ls-files", "--error-unmatch", "--", relPath)
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("worktree: git ls-files %s: %w", relPath, err)
}

func isGitIgnored(ctx context.Context, repoRoot, relPath string) (bool, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", repoRoot, "check-ignore", "-q", "--", relPath)
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("worktree: git check-ignore %s: %w", relPath, err)
}

func branchExists(ctx context.Context, repoRoot, branch string) bool {
	cmd := exec.CommandContext(ctx, "git", "-C", repoRoot, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	return cmd.Run() == nil
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := gitOutputRaw(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func gitOutputRaw(ctx context.Context, dir string, args ...string) (string, error) {
	fullArgs := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return stdout.String(), nil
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
	PreToolUse []hookMatcherGroup `json:"PreToolUse"`
}

func renderHooksJSON(command string) ([]byte, error) {
	cfg := map[string]namedHookSpec{
		"rexbots-worker-guard": {
			PreToolUse: []hookMatcherGroup{
				{
					Matcher: "*",
					Hooks: []hookHandlerEntry{
						{
							Type:    "command",
							Command: command,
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

func parseSafeHookCommand(cmdStr string) ([]string, error) {
	if strings.ContainsAny(cmdStr, "\r\n;&|<>`$") {
		return nil, fmt.Errorf("%w: hook command must not contain shell metacharacters (use HookArgs or HookScript): %q", ErrInvalidSpec, cmdStr)
	}
	var (
		args    []string
		cur     strings.Builder
		inQuote rune
	)
	flush := func() {
		if cur.Len() > 0 {
			args = append(args, cur.String())
			cur.Reset()
		}
	}
	for _, r := range cmdStr {
		switch {
		case inQuote != 0:
			if r == inQuote {
				inQuote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			inQuote = r
		case r == ' ' || r == '\t':
			flush()
		default:
			cur.WriteRune(r)
		}
	}
	if inQuote != 0 {
		return nil, fmt.Errorf("%w: unterminated quote in hook command: %q", ErrInvalidSpec, cmdStr)
	}
	flush()
	if len(args) == 0 {
		return nil, fmt.Errorf("%w: empty hook command", ErrInvalidSpec)
	}
	return args, nil
}

func shellQuoteArg(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func renderCommandWrapperScript(argv []string) (string, error) {
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return "", fmt.Errorf("%w: hook command argv must be non-empty", ErrInvalidSpec)
	}
	quoted := make([]string, len(argv))
	for i, a := range argv {
		if strings.ContainsAny(a, "\r\n\x00") {
			return "", fmt.Errorf("%w: hook argument must not contain control characters", ErrInvalidSpec)
		}
		quoted[i] = shellQuoteArg(a)
	}
	// Stream directly via exec when the executable is available (no memory buffering
	// and no trailing newline stripping); fail closed with force_ask otherwise.
	binQuoted := quoted[0]
	cmdLine := strings.Join(quoted, " ")
	return fmt.Sprintf(`#!/bin/sh
set -u
if command -v %s >/dev/null 2>&1 || [ -x %s ]; then
  exec %s
fi
printf '{"decision":"force_ask","reason":"rex-bots worker guard command unavailable"}\n'
exit 0
`, binQuoted, binQuoted, cmdLine), nil
}

func validateRelativeSubpath(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || filepath.IsAbs(s) {
		return "", fmt.Errorf("%w: shared directory must be a non-empty relative path, got %q", ErrInvalidSpec, raw)
	}
	clean := filepath.Clean(s)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || clean == ".git" || strings.HasPrefix(clean, ".git"+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: unsafe shared directory %q", ErrInvalidSpec, raw)
	}
	return clean, nil
}

func sanitizeRefToken(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	var b strings.Builder
	prevDash := false
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_':
			b.WriteRune(r)
			prevDash = false
		case r == '-' || r == '.' || r == '/' || r == ' ':
			if !prevDash && b.Len() > 0 {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-.")
	return out
}
