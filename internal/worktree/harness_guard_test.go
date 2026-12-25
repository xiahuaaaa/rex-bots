package worktree

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCreate_HarnessAwareGuardInjection(t *testing.T) {
	ctx := context.Background()
	repo := initTempGitRepo(t)
	mgr := NewManager(filepath.Join(t.TempDir(), "worktrees"))

	t.Run("claude injects .claude/settings.json excluded cleanly", func(t *testing.T) {
		wt, err := mgr.Create(ctx, CreateSpec{
			RepoPath:    repo,
			SpaceSlug:   "demo",
			DispatchID:  "dsp_cl01ab",
			Harness:     "claude",
			InjectGuard: true,
			HookArgs:    []string{"rex-bots", "guard-hook", "--role", "worker"},
		})
		if err != nil {
			t.Fatalf("Create(claude) error: %v", err)
		}
		if !wt.GuardInjected {
			t.Fatal("expected GuardInjected=true for claude")
		}
		if _, err := os.Stat(filepath.Join(wt.Path, ".claude", "settings.json")); err != nil {
			t.Fatalf("expected .claude/settings.json: %v", err)
		}
		if _, err := os.Stat(filepath.Join(wt.Path, ".claude", "rexbots-guard.sh")); err != nil {
			t.Fatalf("expected .claude/rexbots-guard.sh: %v", err)
		}
		if _, err := os.Stat(filepath.Join(wt.Path, ".agents", "hooks.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("did not expect .agents/hooks.json for claude worktree")
		}
		status, err := StatusPorcelain(ctx, wt.Path)
		if err != nil || status != "" {
			t.Fatalf("expected clean git status, got %q (err=%v)", status, err)
		}
		exclRaw, err := os.ReadFile(wt.ExcludeFile)
		if err != nil {
			t.Fatalf("read exclude file: %v", err)
		}
		if !strings.Contains(string(exclRaw), ".claude/settings.json") {
			t.Fatalf("expected .claude/settings.json in info/exclude, got:\n%s", string(exclRaw))
		}
	})

	t.Run("codex skips hook file injection cleanly", func(t *testing.T) {
		wt, err := mgr.Create(ctx, CreateSpec{
			RepoPath:    repo,
			SpaceSlug:   "demo",
			DispatchID:  "dsp_codex01",
			Harness:     "codex",
			InjectGuard: true,
			HookArgs:    []string{"rex-bots", "guard-hook", "--role", "worker"},
		})
		if err != nil {
			t.Fatalf("Create(codex) error: %v", err)
		}
		if wt.GuardInjected {
			t.Fatal("expected GuardInjected=false for codex")
		}
		if _, err := os.Stat(filepath.Join(wt.Path, ".agents")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("did not expect .agents dir for codex")
		}
		if _, err := os.Stat(filepath.Join(wt.Path, ".claude")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("did not expect .claude dir for codex")
		}
		status, err := StatusPorcelain(ctx, wt.Path)
		if err != nil || status != "" {
			t.Fatalf("expected clean git status, got %q (err=%v)", status, err)
		}
	})

	t.Run("claude refuses to overwrite unmanaged .claude/settings.json", func(t *testing.T) {
		wt, err := mgr.Create(ctx, CreateSpec{
			RepoPath:    repo,
			SpaceSlug:   "demo",
			DispatchID:  "dsp_claude02",
			Harness:     "codex",
			InjectGuard: false,
		})
		if err != nil {
			t.Fatalf("Create error: %v", err)
		}
		claudeDir := filepath.Join(wt.Path, ".claude")
		if err := os.MkdirAll(claudeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(`{"permissions":{"allow":["Bash"]}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err = InjectLocalGuardForHarness(ctx, wt.Path, "claude", "", "")
		if !errors.Is(err, ErrTrackedHooksConflict) {
			t.Fatalf("expected ErrTrackedHooksConflict, got %v", err)
		}
	})
}
