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
	"runtime"
	"strings"
	"sync"
	"testing"
)

func initTempGitRepo(t *testing.T) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "sample-repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "Rex Test")
	runGit("config", "user.email", "rex-test@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# sample\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("node_modules/\n"), 0o644); err != nil {
		t.Fatalf("write .gitignore: %v", err)
	}
	runGit("add", "README.md", ".gitignore")
	runGit("commit", "-m", "initial commit")
	return repo
}

func TestBranchNameFormatting(t *testing.T) {
	got, err := BranchName("auth-refactor", "dsp_a1b2c3d4")
	if err != nil {
		t.Fatalf("BranchName: %v", err)
	}
	if got != "rexbots/auth-refactor-a1b2c3" {
		t.Fatalf("BranchName = %q, want rexbots/auth-refactor-a1b2c3", got)
	}

	got2, err := BranchName("feat/my space", "12345678-abcd")
	if err != nil {
		t.Fatalf("BranchName sanitized: %v", err)
	}
	if got2 != "rexbots/feat-my-space-123456" {
		t.Fatalf("BranchName sanitized = %q", got2)
	}

	if _, err := BranchName("", "dsp_123456"); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("empty slug err = %v, want ErrInvalidSpec", err)
	}
}

func TestCreateGuardInjectionZeroPollutionAndRemove(t *testing.T) {
	ctx := context.Background()
	repo := initTempGitRepo(t)
	wtRoot := filepath.Join(t.TempDir(), "worktrees")
	mgr := NewManager(wtRoot)

	// Populate an ignored node_modules directory with nested file and symlink.
	nmDir := filepath.Join(repo, "node_modules", "pkg")
	if err := os.MkdirAll(nmDir, 0o755); err != nil {
		t.Fatalf("mkdir node_modules: %v", err)
	}
	if err := os.WriteFile(filepath.Join(nmDir, "index.js"), []byte("module.exports = 42;\n"), 0o644); err != nil {
		t.Fatalf("write pkg/index.js: %v", err)
	}
	if err := os.Symlink("index.js", filepath.Join(nmDir, "main.js")); err != nil {
		t.Fatalf("symlink main.js: %v", err)
	}

	// Fake external hook binary in a directory WITH SPACES to verify safe argv quoting (no shell splitting).
	binDir := filepath.Join(t.TempDir(), "my bin dir")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir binDir: %v", err)
	}
	fakeHookBin := filepath.Join(binDir, "fake-guard")
	if err := os.WriteFile(fakeHookBin, []byte("#!/bin/sh\nprintf '{\"decision\":\"allow\",\"reason\":\"ok from fake hook\"}\\n'\n"), 0o755); err != nil {
		t.Fatalf("write fake-guard: %v", err)
	}

	wt, err := mgr.Create(ctx, CreateSpec{
		RepoPath:          repo,
		SpaceSlug:         "auth-refactor",
		DispatchID:        "dsp_a1b2c3d4",
		SharedIgnoredDirs: []string{"node_modules", "nonexistent_ignored"},
		InjectGuard:       true,
		HookArgs:          []string{fakeHookBin, "--role", "worker"},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if wt.Branch != "rexbots/auth-refactor-a1b2c3" {
		t.Fatalf("Branch = %q, want rexbots/auth-refactor-a1b2c3", wt.Branch)
	}
	if !wt.GuardInjected {
		t.Fatalf("expected GuardInjected=true")
	}
	if len(wt.ClonedDirs) != 1 || wt.ClonedDirs[0] != "node_modules" {
		t.Fatalf("ClonedDirs = %v, want [node_modules]", wt.ClonedDirs)
	}

	// Verify git status --porcelain is 100% clean (zero pollution!).
	status, err := StatusPorcelain(ctx, wt.Path)
	if err != nil {
		t.Fatalf("StatusPorcelain: %v", err)
	}
	if status != "" {
		t.Fatalf("expected clean git status in worktree, got:\n%s", status)
	}
	// Main repo status must also stay clean.
	mainStatus, err := StatusPorcelain(ctx, repo)
	if err != nil || mainStatus != "" {
		t.Fatalf("expected clean git status in main repo, got %q (err=%v)", mainStatus, err)
	}

	// Verify shared ignored dir copied cleanly including symlink.
	copiedBytes, err := os.ReadFile(filepath.Join(wt.Path, "node_modules", "pkg", "index.js"))
	if err != nil || string(copiedBytes) != "module.exports = 42;\n" {
		t.Fatalf("copied node_modules file mismatch: %q err=%v", string(copiedBytes), err)
	}
	linkTarget, err := os.Readlink(filepath.Join(wt.Path, "node_modules", "pkg", "main.js"))
	if err != nil || linkTarget != "index.js" {
		t.Fatalf("copied symlink = %q (err=%v), want index.js", linkTarget, err)
	}

	// Verify .agents/hooks.json structure and permissions.
	hooksPath := filepath.Join(wt.Path, ".agents", "hooks.json")
	hooksRaw, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatalf("read hooks.json: %v", err)
	}
	var parsed map[string]namedHookSpec
	if err := json.Unmarshal(hooksRaw, &parsed); err != nil {
		t.Fatalf("invalid hooks.json: %v", err)
	}
	specEntry, ok := parsed["rexbots-worker-guard"]
	if !ok || len(specEntry.PreToolUse) != 1 || specEntry.PreToolUse[0].Hooks[0].Command != "./rexbots-guard.sh" {
		t.Fatalf("unexpected hooks.json structure: %s", string(hooksRaw))
	}

	// Execute .agents/rexbots-guard.sh from .agents dir (matching agy semantics).
	scriptCmd := exec.Command("./rexbots-guard.sh")
	scriptCmd.Dir = filepath.Join(wt.Path, ".agents")
	scriptCmd.Stdin = bytes.NewBufferString(`{"toolCall":{"name":"run_command","args":{"CommandLine":"go test"}}}`)
	out, err := scriptCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run rexbots-guard.sh failed: %v\n%s", err, string(out))
	}
	var hookDecision map[string]string
	if err := json.Unmarshal(bytes.TrimSpace(out), &hookDecision); err != nil || hookDecision["decision"] != "allow" {
		t.Fatalf("unexpected hook script output: %q (err=%v)", string(out), err)
	}

	// Verify Diff captures edits inside the worktree.
	if err := os.WriteFile(filepath.Join(wt.Path, "README.md"), []byte("# sample updated\n"), 0o644); err != nil {
		t.Fatalf("edit README in worktree: %v", err)
	}
	diffText, err := Diff(ctx, wt.Path, wt.BaseCommit)
	if err != nil || !strings.Contains(diffText, "+# sample updated") {
		t.Fatalf("expected diff to contain edit, got %q (err=%v)", diffText, err)
	}

	// Verify List sees main + worktree.
	listed, err := List(ctx, repo)
	if err != nil || len(listed) != 2 {
		t.Fatalf("List worktrees len = %d (err=%v), want 2", len(listed), err)
	}

	// Safety check: refuse deleting non-rexbots branch.
	if err := mgr.Remove(ctx, RemoveSpec{
		RepoPath:     repo,
		WorktreePath: wt.Path,
		Branch:       "main",
		DeleteBranch: true,
	}); !errors.Is(err, ErrUnsafeBranch) {
		t.Fatalf("Remove with main branch err = %v, want ErrUnsafeBranch", err)
	}

	// Clean removal including branch deletion.
	if err := mgr.Remove(ctx, RemoveSpec{
		RepoPath:     repo,
		WorktreePath: wt.Path,
		Branch:       wt.Branch,
		DeleteBranch: true,
	}); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := os.Stat(wt.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree path still exists after Remove: %v", err)
	}
	if branchExists(ctx, repo, wt.Branch) {
		t.Fatalf("branch %s still exists after Remove", wt.Branch)
	}
}

func TestRefusesOverwriteTrackedHooksJSONAndRollsBack(t *testing.T) {
	ctx := context.Background()
	repo := initTempGitRepo(t)

	// Commit a tracked .agents/hooks.json in the repository.
	agentsDir := filepath.Join(repo, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatalf("mkdir .agents: %v", err)
	}
	trackedContent := `{"user-custom-hook":{"PreToolUse":[]}}` + "\n"
	if err := os.WriteFile(filepath.Join(agentsDir, "hooks.json"), []byte(trackedContent), 0o644); err != nil {
		t.Fatalf("write tracked hooks.json: %v", err)
	}
	cmd := exec.Command("git", "-C", repo, "add", ".agents/hooks.json")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add hooks.json: %v\n%s", err, string(out))
	}
	cmd = exec.Command("git", "-C", repo, "commit", "-m", "track custom hooks")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit hooks.json: %v\n%s", err, string(out))
	}

	mgr := NewManager(filepath.Join(t.TempDir(), "worktrees"))
	_, err := mgr.Create(ctx, CreateSpec{
		RepoPath:    repo,
		SpaceSlug:   "tracked-test",
		DispatchID:  "dsp_99887766",
		InjectGuard: true,
		HookCommand: "echo '{}'",
	})
	if !errors.Is(err, ErrTrackedHooksConflict) {
		t.Fatalf("expected ErrTrackedHooksConflict, got %v", err)
	}

	// Ensure no leftover worktree or branch was created.
	listed, err := List(ctx, repo)
	if err != nil || len(listed) != 1 {
		t.Fatalf("expected only main worktree after refusal, got %d (err=%v)", len(listed), err)
	}
	if branchExists(ctx, repo, "rexbots/tracked-test-998877") {
		t.Fatalf("branch should not exist after conflict refusal")
	}
	// Verify original tracked hooks.json untouched.
	gotRaw, err := os.ReadFile(filepath.Join(repo, ".agents", "hooks.json"))
	if err != nil || string(gotRaw) != trackedContent {
		t.Fatalf("tracked hooks.json was modified: %q", string(gotRaw))
	}

	// Also verify InjectLocalGuard refuses to overwrite an untracked, manually authored .agents/hooks.json.
	repo2 := initTempGitRepo(t)
	wt2, err := mgr.Create(ctx, CreateSpec{
		RepoPath:    repo2,
		SpaceSlug:   "untracked-hooks",
		DispatchID:  "dsp_55667788",
		InjectGuard: false,
	})
	if err != nil {
		t.Fatalf("Create wt2 without guard: %v", err)
	}
	defer func() {
		_ = mgr.Remove(ctx, RemoveSpec{RepoPath: repo2, WorktreePath: wt2.Path, Branch: wt2.Branch, DeleteBranch: true})
	}()
	manualHooks := filepath.Join(wt2.Path, ".agents", "hooks.json")
	if err := os.MkdirAll(filepath.Dir(manualHooks), 0o755); err != nil {
		t.Fatalf("mkdir .agents: %v", err)
	}
	manualBody := `{"custom-untracked":{"PreToolUse":[]}}` + "\n"
	if err := os.WriteFile(manualHooks, []byte(manualBody), 0o644); err != nil {
		t.Fatalf("write untracked hooks.json: %v", err)
	}
	if _, err := InjectLocalGuard(ctx, wt2.Path, "rex-bots guard-hook --role worker", ""); !errors.Is(err, ErrTrackedHooksConflict) {
		t.Fatalf("expected ErrTrackedHooksConflict for untracked unmanaged hooks.json, got %v", err)
	}
	afterBody, _ := os.ReadFile(manualHooks)
	if string(afterBody) != manualBody {
		t.Fatalf("untracked unmanaged hooks.json was overwritten: %q", string(afterBody))
	}

	// Verify shell metacharacters in HookCommand are rejected cleanly.
	if _, err := parseSafeHookCommand("rex-bots guard-hook; rm -rf /"); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec for shell metacharacters in HookCommand, got %v", err)
	}
}

func TestRejectsNonIgnoredSharedDirAndRollsBack(t *testing.T) {
	ctx := context.Background()
	repo := initTempGitRepo(t)
	if err := os.MkdirAll(filepath.Join(repo, "unignored_dir"), 0o755); err != nil {
		t.Fatalf("mkdir unignored_dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "unignored_dir", "a.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}

	mgr := NewManager(filepath.Join(t.TempDir(), "worktrees"))
	_, err := mgr.Create(ctx, CreateSpec{
		RepoPath:          repo,
		SpaceSlug:         "bad-share",
		DispatchID:        "dsp_11223344",
		SharedIgnoredDirs: []string{"unignored_dir"},
		InjectGuard:       true,
		HookCommand:       "echo '{}'",
	})
	if !errors.Is(err, ErrNotIgnoredDir) {
		t.Fatalf("expected ErrNotIgnoredDir, got %v", err)
	}
	listed, err := List(ctx, repo)
	if err != nil || len(listed) != 1 {
		t.Fatalf("expected rollback to leave only 1 worktree, got %d (err=%v)", len(listed), err)
	}
}

func TestConcurrentWorktreesAndExcludeIdempotency(t *testing.T) {
	ctx := context.Background()
	repo := initTempGitRepo(t)
	mgr := NewManager(filepath.Join(t.TempDir(), "worktrees"))

	// Seed user's own info/exclude line to verify it is preserved.
	excludePath, err := resolveExcludePath(ctx, repo)
	if err != nil {
		t.Fatalf("resolveExcludePath: %v", err)
	}
	if err := os.WriteFile(excludePath, []byte("# user custom exclude\n*.local\n"), 0o644); err != nil {
		t.Fatalf("seed info/exclude: %v", err)
	}

	var wg sync.WaitGroup
	wts := make([]*Worktree, 4)
	errs := make([]error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		idx := i
		go func() {
			defer wg.Done()
			wt, cErr := mgr.Create(ctx, CreateSpec{
				RepoPath:    repo,
				SpaceSlug:   "parallel",
				DispatchID:  fmt.Sprintf("dsp_aa00%02d99", idx),
				InjectGuard: true,
				HookCommand: "rex-bots guard-hook --role worker",
			})
			wts[idx] = wt
			errs[idx] = cErr
		}()
	}
	wg.Wait()

	for i, cErr := range errs {
		if cErr != nil {
			t.Fatalf("concurrent Create #%d failed: %v", i, cErr)
		}
		status, err := StatusPorcelain(ctx, wts[i].Path)
		if err != nil || status != "" {
			t.Fatalf("worktree #%d dirty: %q (err=%v)", i, status, err)
		}
	}

	// Verify info/exclude preserved user lines and deduplicated injected rules.
	rawExclude, err := os.ReadFile(excludePath)
	if err != nil {
		t.Fatalf("read info/exclude: %v", err)
	}
	excludeStr := string(rawExclude)
	if !strings.Contains(excludeStr, "*.local") {
		t.Fatalf("user info/exclude entry lost:\n%s", excludeStr)
	}
	if strings.Count(excludeStr, hooksRelPath) != 1 || strings.Count(excludeStr, scriptRelPath) != 1 {
		t.Fatalf("expected deduplicated exclude entries, got:\n%s", excludeStr)
	}

	// Cleanup all 4 worktrees.
	for _, wt := range wts {
		if err := mgr.Remove(ctx, RemoveSpec{
			RepoPath:     repo,
			WorktreePath: wt.Path,
			Branch:       wt.Branch,
			DeleteBranch: true,
		}); err != nil {
			t.Fatalf("Remove %s: %v", wt.Path, err)
		}
	}
}

func TestCopyDirCloneAndFallback(t *testing.T) {
	ctx := context.Background()
	src := filepath.Join(t.TempDir(), "src")
	if err := os.MkdirAll(filepath.Join(src, "nested"), 0o755); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}
	if err := os.WriteFile(filepath.Join(src, "nested", "data.txt"), []byte("hello clone"), 0o600); err != nil {
		t.Fatalf("write data.txt: %v", err)
	}

	dstClone := filepath.Join(t.TempDir(), "dst-clone")
	usedAPFS, err := CopyDirCloneOrFallback(ctx, src, dstClone)
	if err != nil {
		t.Fatalf("CopyDirCloneOrFallback: %v", err)
	}
	if runtime.GOOS == "darwin" && !usedAPFS {
		t.Logf("note: APFS cp -cR fell back on this volume")
	}
	got, err := os.ReadFile(filepath.Join(dstClone, "nested", "data.txt"))
	if err != nil || string(got) != "hello clone" {
		t.Fatalf("cloned file content = %q (err=%v)", string(got), err)
	}

	// Directly verify fallback copier as well, including read-only subdirectories (0555).
	roDir := filepath.Join(src, "ro_sub")
	if err := os.MkdirAll(roDir, 0o755); err != nil {
		t.Fatalf("mkdir ro_sub: %v", err)
	}
	if err := os.WriteFile(filepath.Join(roDir, "ro.txt"), []byte("immutable"), 0o444); err != nil {
		t.Fatalf("write ro.txt: %v", err)
	}
	if err := os.Chmod(roDir, 0o555); err != nil {
		t.Fatalf("chmod ro_sub 0555: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(roDir, 0o755)
	})

	dstFallback := filepath.Join(t.TempDir(), "dst-fallback")
	if err := copyDirFallback(ctx, src, dstFallback); err != nil {
		t.Fatalf("copyDirFallback: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(filepath.Join(dstFallback, "ro_sub"), 0o755)
	})
	gotFb, err := os.ReadFile(filepath.Join(dstFallback, "nested", "data.txt"))
	if err != nil || string(gotFb) != "hello clone" {
		t.Fatalf("fallback file content = %q (err=%v)", string(gotFb), err)
	}
	gotRO, err := os.ReadFile(filepath.Join(dstFallback, "ro_sub", "ro.txt"))
	if err != nil || string(gotRO) != "immutable" {
		t.Fatalf("fallback ro file content = %q (err=%v)", string(gotRO), err)
	}
	roInfo, err := os.Stat(filepath.Join(dstFallback, "ro_sub"))
	if err != nil || roInfo.Mode().Perm() != 0o555 {
		t.Fatalf("fallback ro_sub perm = %o (err=%v), want 0555", roInfo.Mode().Perm(), err)
	}

	// Verify Remove refuses removing main repository root itself.
	repo := initTempGitRepo(t)
	mgr := NewManager(filepath.Join(t.TempDir(), "worktrees"))
	if err := mgr.Remove(ctx, RemoveSpec{RepoPath: repo, WorktreePath: repo}); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("Remove(main repo) err = %v, want ErrInvalidSpec", err)
	}
}
