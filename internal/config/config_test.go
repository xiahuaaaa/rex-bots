package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestResolveUsesEnvAndDefault(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv(EnvHome, tmp)

	p, err := Resolve()
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if p.Home != filepath.Clean(tmp) {
		t.Fatalf("Home = %q, want %q", p.Home, filepath.Clean(tmp))
	}
	if p.StateDB != filepath.Join(p.Home, "state.sqlite") {
		t.Fatalf("StateDB = %q", p.StateDB)
	}
	if p.DaemonSock != filepath.Join(p.Home, "daemon.sock") {
		t.Fatalf("DaemonSock = %q", p.DaemonSock)
	}
	if p.DaemonPID != filepath.Join(p.Home, "daemon.pid") {
		t.Fatalf("DaemonPID = %q", p.DaemonPID)
	}
	if p.SoulMD != filepath.Join(p.Home, "SOUL.md") {
		t.Fatalf("SoulMD = %q", p.SoulMD)
	}
	if p.MemoryMD != filepath.Join(p.Home, "MEMORY.md") {
		t.Fatalf("MemoryMD = %q", p.MemoryMD)
	}
	if p.ForgottenMD != filepath.Join(p.Home, "forgotten.md") {
		t.Fatalf("ForgottenMD = %q", p.ForgottenMD)
	}
	if p.ChiefHome != filepath.Join(p.Home, "chief-home") {
		t.Fatalf("ChiefHome = %q", p.ChiefHome)
	}
	if p.SpacesDir != filepath.Join(p.Home, "spaces") {
		t.Fatalf("SpacesDir = %q", p.SpacesDir)
	}
	if p.Worktrees != filepath.Join(p.Home, "worktrees") {
		t.Fatalf("Worktrees = %q", p.Worktrees)
	}

	// Default resolution when REX_BOTS_HOME is unset (isolated via HOME).
	fakeUserHome := t.TempDir()
	t.Setenv(EnvHome, "")
	t.Setenv("HOME", fakeUserHome)
	defPaths, err := Resolve()
	if err != nil {
		t.Fatalf("Resolve() default error = %v", err)
	}
	wantDefault := filepath.Join(fakeUserHome, ".local", "share", "rex-bots")
	if defPaths.Home != wantDefault {
		t.Fatalf("default Home = %q, want %q", defPaths.Home, wantDefault)
	}
}

func TestFromHomeValidationAndTilde(t *testing.T) {
	if _, err := FromHome("   "); !errors.Is(err, ErrEmptyHome) {
		t.Fatalf("FromHome empty err = %v, want ErrEmptyHome", err)
	}

	fakeUserHome := t.TempDir()
	t.Setenv("HOME", fakeUserHome)
	p, err := FromHome("~/custom-rexbots")
	if err != nil {
		t.Fatalf("FromHome tilde err = %v", err)
	}
	want := filepath.Join(fakeUserHome, "custom-rexbots")
	if p.Home != want {
		t.Fatalf("Home = %q, want %q", p.Home, want)
	}
}

func TestInitPermissionsAndIdempotency(t *testing.T) {
	home := filepath.Join(t.TempDir(), "rex-bots-home")
	p, err := FromHome(home)
	if err != nil {
		t.Fatalf("FromHome() error = %v", err)
	}

	if err := p.Init(); err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	for _, dir := range []string{p.Home, p.ChiefHome, p.ChiefAgentsDir(), p.SpacesDir, p.Worktrees} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat dir %s: %v", dir, err)
		}
		if !info.IsDir() {
			t.Fatalf("%s is not a directory", dir)
		}
		if got := info.Mode().Perm(); got != DirPerm {
			t.Fatalf("dir %s perm = %o, want %o", dir, got, DirPerm)
		}
	}

	for _, file := range []string{p.SoulMD, p.MemoryMD, p.ForgottenMD} {
		info, err := os.Stat(file)
		if err != nil {
			t.Fatalf("stat file %s: %v", file, err)
		}
		if got := info.Mode().Perm(); got != FilePerm {
			t.Fatalf("file %s perm = %o, want %o", file, got, FilePerm)
		}
	}

	// Custom user edits must survive a subsequent Init(), and loose permissions must be tightened.
	customSoul := "# custom soul rules\n"
	if err := os.WriteFile(p.SoulMD, []byte(customSoul), 0o644); err != nil {
		t.Fatalf("write custom SOUL.md: %v", err)
	}
	if err := os.Chmod(p.SoulMD, 0o644); err != nil {
		t.Fatalf("chmod SOUL.md: %v", err)
	}
	if err := p.Init(); err != nil {
		t.Fatalf("second Init() error = %v", err)
	}

	gotBytes, err := os.ReadFile(p.SoulMD)
	if err != nil {
		t.Fatalf("read SOUL.md: %v", err)
	}
	if string(gotBytes) != customSoul {
		t.Fatalf("SOUL.md was overwritten: got %q, want %q", string(gotBytes), customSoul)
	}
	info, err := os.Stat(p.SoulMD)
	if err != nil {
		t.Fatalf("stat SOUL.md: %v", err)
	}
	if got := info.Mode().Perm(); got != FilePerm {
		t.Fatalf("SOUL.md perm after second Init = %o, want %o", got, FilePerm)
	}
}

func TestValidateAndSafeSocketPath(t *testing.T) {
	shortHome := "/tmp/rb-short"
	shortPaths, err := FromHome(shortHome)
	if err != nil {
		t.Fatalf("FromHome(short): %v", err)
	}
	if err := ValidateSocketPath(shortPaths.DaemonSock); err != nil {
		t.Fatalf("ValidateSocketPath(short) = %v", err)
	}
	gotShort, err := shortPaths.SafeSocketPath()
	if err != nil {
		t.Fatalf("SafeSocketPath(short) = %v", err)
	}
	if gotShort != shortPaths.DaemonSock {
		t.Fatalf("SafeSocketPath(short) = %q, want %q", gotShort, shortPaths.DaemonSock)
	}

	// Exactly 94 bytes passes; 95 bytes fails (including multibyte UTF-8 paths counted in bytes).
	exact94 := "/" + strings.Repeat("a", 93)
	if err := ValidateSocketPath(exact94); err != nil {
		t.Fatalf("ValidateSocketPath(94B) unexpected error: %v", err)
	}
	exact95 := "/" + strings.Repeat("a", 94)
	if err := ValidateSocketPath(exact95); !errors.Is(err, ErrSocketPathTooLong) {
		t.Fatalf("ValidateSocketPath(95B) = %v, want ErrSocketPathTooLong", err)
	}
	utf8TooLong := "/" + strings.Repeat("中", 32) // 1 + 96 = 97 bytes (> 94B) despite only 33 runes
	if err := ValidateSocketPath(utf8TooLong); !errors.Is(err, ErrSocketPathTooLong) {
		t.Fatalf("ValidateSocketPath(utf8 97B) = %v, want ErrSocketPathTooLong", err)
	}

	// Long home path triggers deterministic short fallback (< 95B).
	longHome := filepath.Join(t.TempDir(), strings.Repeat("nested-dir-", 10))
	longPaths, err := FromHome(longHome)
	if err != nil {
		t.Fatalf("FromHome(long): %v", err)
	}
	if err := ValidateSocketPath(longPaths.DaemonSock); !errors.Is(err, ErrSocketPathTooLong) {
		t.Fatalf("expected long DaemonSock to fail validation, got err=%v path=%q (len=%d)", err, longPaths.DaemonSock, len(longPaths.DaemonSock))
	}

	safeSock, err := longPaths.EnsureSafeSocketPath()
	if err != nil {
		t.Fatalf("EnsureSafeSocketPath(long) = %v", err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(filepath.Dir(safeSock))
	})
	if len(safeSock) >= 95 {
		t.Fatalf("safeSock too long (%dB): %s", len(safeSock), safeSock)
	}
	if err := ValidateSocketPath(safeSock); err != nil {
		t.Fatalf("ValidateSocketPath(safeSock) = %v", err)
	}
	parentInfo, err := os.Stat(filepath.Dir(safeSock))
	if err != nil {
		t.Fatalf("stat safeSock parent: %v", err)
	}
	if got := parentInfo.Mode().Perm(); got != DirPerm {
		t.Fatalf("safeSock parent perm = %o, want %o", got, DirPerm)
	}
	// Deterministic across calls.
	safeSock2, err := longPaths.SafeSocketPath()
	if err != nil {
		t.Fatalf("second SafeSocketPath(long) = %v", err)
	}
	if safeSock2 != safeSock {
		t.Fatalf("SafeSocketPath not deterministic: %q vs %q", safeSock, safeSock2)
	}
}

func TestSpaceAndWorktreePaths(t *testing.T) {
	p, err := FromHome(t.TempDir())
	if err != nil {
		t.Fatalf("FromHome: %v", err)
	}

	rel, err := SpaceContextRelPath("auth-refactor", "12345678-90ab-cdef-1234-567890abcdef")
	if err != nil {
		t.Fatalf("SpaceContextRelPath: %v", err)
	}
	if rel != "spaces/auth-refactor-12345678/context.md" {
		t.Fatalf("rel = %q", rel)
	}

	abs, err := p.SpaceContextPath("auth-refactor", "12345678-90ab-cdef-1234-567890abcdef")
	if err != nil {
		t.Fatalf("SpaceContextPath: %v", err)
	}
	wantAbs := filepath.Join(p.SpacesDir, "auth-refactor-12345678", "context.md")
	if abs != wantAbs {
		t.Fatalf("abs = %q, want %q", abs, wantAbs)
	}

	wt, err := p.WorktreePath("rex-bots", "dsp_a1b2c3d4")
	if err != nil {
		t.Fatalf("WorktreePath: %v", err)
	}
	wantWT := filepath.Join(p.Worktrees, "rex-bots", "dsp_a1b2c3d4")
	if wt != wantWT {
		t.Fatalf("wt = %q, want %q", wt, wantWT)
	}

	// Reject path traversal.
	for _, bad := range []string{"", ".", "..", "../escape", "a/b", "a\\b", "foo..bar", "space name"} {
		if _, err := p.WorktreePath(bad, "dsp_1"); !errors.Is(err, ErrInvalidIdentifier) {
			t.Fatalf("WorktreePath(%q) err = %v, want ErrInvalidIdentifier", bad, err)
		}
		if _, err := p.SpaceContextPath(bad, "12345678"); !errors.Is(err, ErrInvalidIdentifier) {
			t.Fatalf("SpaceContextPath(%q) err = %v, want ErrInvalidIdentifier", bad, err)
		}
	}
}

func TestConcurrentInitAndAtomicWrite(t *testing.T) {
	p, err := FromHome(filepath.Join(t.TempDir(), "concurrent"))
	if err != nil {
		t.Fatalf("FromHome: %v", err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := p.Init(); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Init error: %v", err)
	}

	pidPath := p.DaemonPID
	if err := WriteFileAtomic(pidPath, []byte("12345\n"), FilePerm); err != nil {
		t.Fatalf("WriteFileAtomic: %v", err)
	}
	info, err := os.Stat(pidPath)
	if err != nil {
		t.Fatalf("stat pid: %v", err)
	}
	if info.Mode().Perm() != FilePerm {
		t.Fatalf("pid perm = %o, want %o", info.Mode().Perm(), FilePerm)
	}
	raw, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatalf("read pid: %v", err)
	}
	if string(raw) != "12345\n" {
		t.Fatalf("pid content = %q", string(raw))
	}
}

func TestRuntimeConfigLoadSaveAndValidation(t *testing.T) {
	home := filepath.Join(t.TempDir(), "rexbots")
	p, err := FromHome(home)
	if err != nil {
		t.Fatalf("FromHome: %v", err)
	}
	if p.ConfigJSON != filepath.Join(p.Home, "config.json") {
		t.Fatalf("ConfigJSON = %q", p.ConfigJSON)
	}

	// Missing config.json returns clean defaults without error.
	defCfg, err := p.LoadRuntimeConfig()
	if err != nil {
		t.Fatalf("LoadRuntimeConfig(missing): %v", err)
	}
	if !defCfg.Reviewer.Enabled || defCfg.Reviewer.Model != DefaultReviewerModel || defCfg.Reviewer.ThoughtLevel != DefaultReviewerThoughtLevel {
		t.Fatalf("unexpected default reviewer config: %+v", defCfg.Reviewer)
	}
	if defCfg.IMessage.Enabled || defCfg.IMessage.SelfHandle != "" || defCfg.IMessage.IdleThresholdSec != 600 {
		t.Fatalf("unexpected default imessage config: %+v", defCfg.IMessage)
	}
	if !defCfg.StitchLoop.Enabled || defCfg.StitchLoop.BaseURL != "http://127.0.0.1:18791" {
		t.Fatalf("unexpected default stitch_loop config: %+v", defCfg.StitchLoop)
	}
	if defCfg.Quota.LowThresholdPct != 20 || defCfg.Quota.CheckIntervalSec != 120 || defCfg.Quota.CooldownSec != 300 {
		t.Fatalf("unexpected default quota config: %+v", defCfg.Quota)
	}
	if defCfg.Workspace.DefaultMode != "auto" {
		t.Fatalf("unexpected default workspace config: %+v", defCfg.Workspace)
	}

	// Invalid Quota threshold and Workspace mode must fail validation.
	badQuota := defCfg
	badQuota.Quota.LowThresholdPct = 100
	if err := p.SaveRuntimeConfig(badQuota); err == nil {
		t.Fatalf("expected error for quota.low_threshold_pct=100")
	}
	badQuotaNeg := defCfg
	badQuotaNeg.Quota.LowThresholdPct = -5
	if err := p.SaveRuntimeConfig(badQuotaNeg); err == nil {
		t.Fatalf("expected error for negative quota.low_threshold_pct")
	}
	badWS := defCfg
	badWS.Workspace.DefaultMode = "bogus"
	if err := p.SaveRuntimeConfig(badWS); err == nil {
		t.Fatalf("expected error for invalid workspace.default_mode")
	}

	// Enabling iMessage without SelfHandle must fail validation.
	bad := defCfg
	bad.IMessage.Enabled = true
	if err := p.SaveRuntimeConfig(bad); err == nil {
		t.Fatalf("expected error when imessage enabled without self_handle")
	}

	// Invalid StitchLoop BaseURL must fail validation.
	badURL := defCfg
	badURL.StitchLoop.BaseURL = "ftp://example.com"
	if err := p.SaveRuntimeConfig(badURL); err == nil {
		t.Fatalf("expected error for non-http stitch_loop.base_url")
	}

	// Valid save enforces 0600 permissions and preserves explicit false toggles on reload.
	custom := DefaultRuntimeConfig()
	custom.Reviewer.Enabled = false
	custom.Reviewer.Model = "gemini-helium"
	custom.Reviewer.ThoughtLevel = "medium"
	custom.IMessage.Enabled = true
	custom.IMessage.SelfHandle = "alice@example.com"
	custom.IMessage.IdleThresholdSec = 900
	custom.StitchLoop.Enabled = false
	custom.StitchLoop.BaseURL = "http://127.0.0.1:19999/"
	custom.Quota.LowThresholdPct = 15
	custom.Quota.CheckIntervalSec = 60
	custom.Quota.CooldownSec = 180
	custom.Workspace.DefaultMode = "DIRECT"

	if err := p.SaveRuntimeConfig(custom); err != nil {
		t.Fatalf("SaveRuntimeConfig: %v", err)
	}
	info, err := os.Stat(p.ConfigJSON)
	if err != nil {
		t.Fatalf("stat config.json: %v", err)
	}
	if info.Mode().Perm() != FilePerm {
		t.Fatalf("config.json perm = %o, want %o", info.Mode().Perm(), FilePerm)
	}

	loaded, err := p.LoadRuntimeConfig()
	if err != nil {
		t.Fatalf("LoadRuntimeConfig: %v", err)
	}
	if loaded.Reviewer.Enabled {
		t.Fatalf("expected reviewer.enabled=false to persist")
	}
	if loaded.Reviewer.ThoughtLevel != "medium" {
		t.Fatalf("thought_level = %q, want medium", loaded.Reviewer.ThoughtLevel)
	}
	if !loaded.IMessage.Enabled || loaded.IMessage.SelfHandle != "alice@example.com" || loaded.IMessage.IdleThresholdSec != 900 {
		t.Fatalf("unexpected reloaded imessage config: %+v", loaded.IMessage)
	}
	if loaded.StitchLoop.Enabled || loaded.StitchLoop.BaseURL != "http://127.0.0.1:19999" {
		t.Fatalf("unexpected reloaded stitch_loop config: %+v", loaded.StitchLoop)
	}
	if loaded.Quota.LowThresholdPct != 15 || loaded.Quota.CheckIntervalSec != 60 || loaded.Quota.CooldownSec != 180 {
		t.Fatalf("unexpected reloaded quota config: %+v", loaded.Quota)
	}
	if loaded.Workspace.DefaultMode != "direct" {
		t.Fatalf("unexpected reloaded workspace mode: %+v", loaded.Workspace)
	}

	// Symlink config.json must be refused on both read and write.
	target := filepath.Join(t.TempDir(), "real.json")
	if err := os.WriteFile(target, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	symPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.Symlink(target, symPath); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRuntimeConfig(symPath); err == nil {
		t.Fatalf("expected symlink read error")
	}
	if err := SaveRuntimeConfig(symPath, DefaultRuntimeConfig()); err == nil {
		t.Fatalf("expected symlink write error")
	}

	// Default chat.db resolution under isolated HOME.
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	chatDB, err := (IMessageConfig{}).ResolvedChatDBPath()
	if err != nil {
		t.Fatalf("ResolvedChatDBPath: %v", err)
	}
	if want := filepath.Join(fakeHome, "Library", "Messages", "chat.db"); chatDB != want {
		t.Fatalf("chatDB = %q, want %q", chatDB, want)
	}
}
