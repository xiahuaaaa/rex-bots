package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	rexassets "rex-bots/assets/rex"
)

func TestCmdRexInstallStatusUninstallLifecycle(t *testing.T) {
	home := filepath.Join(t.TempDir(), "rb-home")
	cfgDir := filepath.Join(t.TempDir(), "rex-cfg")
	initPath := filepath.Join(cfgDir, "init.lua")
	pluginPath := filepath.Join(cfgDir, "plugins", "rex-bots", "init.lua")
	leafPluginPath := filepath.Join(cfgDir, "plugins", "leaf", "init.lua")

	// Seed realistic existing user init.lua including a leaf managed block and leaf plugin dir.
	if err := os.MkdirAll(filepath.Dir(leafPluginPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(leafPluginPath, []byte("-- leaf plugin\nreturn {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	origInit := `-- User custom bindings
rex.bind("cmd+k", "pane.go_to")

-- >>> leaf >>>
-- Managed by ` + "`leaf rex install`" + `; ` + "`leaf rex uninstall`" + ` removes it.
-- plugin: f20f6874e5632524
dofile("/Users/tester/.config/rex/plugins/leaf/init.lua").setup({ bin = { "/Users/tester/.local/bin/leaf" } })
-- open: idle
-- <<< leaf <<<
`
	if err := os.WriteFile(initPath, []byte(origInit), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Status before install -> not installed, not drifted.
	a0, out0, err0 := newTestApp(t, home, "", "")
	if code := a0.run([]string{"rex", "status", "--config-dir", cfgDir, "--json"}); code != 0 {
		t.Fatalf("status before install exit=%d stderr=%s", code, err0.String())
	}
	var st0 rexStatusResult
	if err := json.Unmarshal(out0.Bytes(), &st0); err != nil {
		t.Fatalf("decode status0: %v", err)
	}
	if st0.Installed || st0.PluginExists || st0.InitHasBlock || st0.Drifted {
		t.Fatalf("expected clean uninstalled status, got %+v", st0)
	}

	// 2. Dry-run install must not touch disk or trigger reload.
	reloadCalls := 0
	aDry, outDry, errDry := newTestApp(t, home, "", "")
	aDry.reloadRexFn = func(context.Context) (string, error) {
		reloadCalls++
		return "reloaded", nil
	}
	if code := aDry.run([]string{"rex", "install", "--config-dir", cfgDir, "--bin", "/usr/local/bin/rex-bots", "--dry-run", "--json"}); code != 0 {
		t.Fatalf("dry-run install exit=%d stderr=%s", code, errDry.String())
	}
	if reloadCalls != 0 {
		t.Fatalf("dry-run must not call reload, got %d", reloadCalls)
	}
	if _, err := os.Stat(pluginPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry-run must not create plugin file, err=%v", err)
	}
	gotAfterDry, _ := os.ReadFile(initPath)
	if string(gotAfterDry) != origInit {
		t.Fatalf("dry-run modified init.lua")
	}
	var dryRes rexInstallResult
	if err := json.Unmarshal(outDry.Bytes(), &dryRes); err != nil || !dryRes.DryRun || dryRes.BlockReplaced {
		t.Fatalf("unexpected dry-run result: %+v err=%v", dryRes, err)
	}

	// 3. Real install with --no-reload into temp config dir.
	a1, out1, err1 := newTestApp(t, home, "", "")
	if code := a1.run([]string{"rex", "install", "--config-dir", cfgDir, "--bin", "/Users/tester/.local/bin/rex-bots", "--no-reload", "--json"}); code != 0 {
		t.Fatalf("install exit=%d stderr=%s", code, err1.String())
	}
	var inst1 rexInstallResult
	if err := json.Unmarshal(out1.Bytes(), &inst1); err != nil {
		t.Fatalf("decode install1: %v", err)
	}
	if inst1.BlockReplaced || inst1.BinPath != "/Users/tester/.local/bin/rex-bots" {
		t.Fatalf("unexpected install1: %+v", inst1)
	}

	// Verify plugin file bytes and permissions (0644).
	plugBytes, err := os.ReadFile(pluginPath)
	if err != nil {
		t.Fatalf("read installed plugin: %v", err)
	}
	if string(plugBytes) != rexassets.PluginLua {
		t.Fatalf("installed plugin does not match embedded rexassets.PluginLua")
	}
	plugInfo, err := os.Stat(pluginPath)
	if err != nil || plugInfo.Mode().Perm() != 0o644 {
		t.Fatalf("plugin perm=%o, want 0644 (err=%v)", plugInfo.Mode().Perm(), err)
	}

	// Verify init.lua preserves user config + leaf block and adds bin-only rex-bots block (no keys bound by default).
	initAfter1Bytes, err := os.ReadFile(initPath)
	if err != nil {
		t.Fatal(err)
	}
	initAfter1 := string(initAfter1Bytes)
	for _, want := range []string{
		`rex.bind("cmd+k", "pane.go_to")`,
		`-- >>> leaf >>>`,
		`-- <<< leaf <<<`,
		rexBlockStart,
		`-- plugin: ` + inst1.PluginSHA256,
		`dofile("` + pluginPath + `").setup({ bin = { "/Users/tester/.local/bin/rex-bots" } })`,
		rexBlockEnd,
	} {
		if !strings.Contains(initAfter1, want) {
			t.Fatalf("missing %q in init.lua:\n%s", want, initAfter1)
		}
	}
	for _, forbidden := range []string{"inbox_key", "goto_key", "toggle_key", "alt+cmd+t"} {
		if strings.Contains(initAfter1, forbidden) {
			t.Fatalf("default rex install must not bind %q:\n%s", forbidden, initAfter1)
		}
	}

	// 4. Status after install -> installed and up to date.
	aSt1, outSt1, errSt1 := newTestApp(t, home, "", "")
	if code := aSt1.run([]string{"rex", "status", "--config-dir", cfgDir, "--json"}); code != 0 {
		t.Fatalf("status1 exit=%d stderr=%s", code, errSt1.String())
	}
	var st1 rexStatusResult
	if err := json.Unmarshal(outSt1.Bytes(), &st1); err != nil {
		t.Fatal(err)
	}
	if !st1.Installed || !st1.PluginUpToDate || !st1.BlockUpToDate || st1.Drifted {
		t.Fatalf("expected installed up-to-date status, got %+v", st1)
	}

	// 5. Idempotent re-install with --with-keys replaces block in place with non-conflicting keys (no alt+cmd+t).
	a2, out2, err2 := newTestApp(t, home, "", "")
	if code := a2.run([]string{"rex", "install", "--config-dir", cfgDir, "--bin", "/Users/tester/.local/bin/rex-bots", "--with-keys", "--no-reload", "--json"}); code != 0 {
		t.Fatalf("re-install --with-keys exit=%d stderr=%s", code, err2.String())
	}
	var inst2 rexInstallResult
	if err := json.Unmarshal(out2.Bytes(), &inst2); err != nil || !inst2.BlockReplaced {
		t.Fatalf("expected BlockReplaced=true on reinstall, got %+v err=%v", inst2, err)
	}
	initAfter2Bytes, _ := os.ReadFile(initPath)
	initAfter2 := string(initAfter2Bytes)
	if strings.Count(initAfter2, rexBlockStart) != 1 || strings.Count(initAfter2, rexBlockEnd) != 1 {
		t.Fatalf("duplicate markers after reinstall:\n%s", initAfter2)
	}
	wantWithKeys := `dofile("` + pluginPath + `").setup({ bin = { "/Users/tester/.local/bin/rex-bots" }, inbox_key = "alt+cmd+b", goto_key = "alt+cmd+g", toggle_key = "alt+cmd+u" })`
	if !strings.Contains(initAfter2, wantWithKeys) {
		t.Fatalf("expected --with-keys setup call %q:\n%s", wantWithKeys, initAfter2)
	}
	if strings.Contains(initAfter2, "alt+cmd+t") {
		t.Fatalf("--with-keys must not bind conflicting alt+cmd+t:\n%s", initAfter2)
	}

	// 6. Drift detection when plugin file on disk is mutated.
	if err := os.WriteFile(pluginPath, []byte("-- manually edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	aStDrift, outStDrift, _ := newTestApp(t, home, "", "")
	if code := aStDrift.run([]string{"rex", "status", "--config-dir", cfgDir, "--json"}); code != 0 {
		t.Fatalf("status drift failed exit=%d", code)
	}
	var stDrift rexStatusResult
	if err := json.Unmarshal(outStDrift.Bytes(), &stDrift); err != nil {
		t.Fatal(err)
	}
	if !stDrift.Installed || stDrift.PluginUpToDate || !stDrift.Drifted {
		t.Fatalf("expected drifted=true plugin_up_to_date=false, got %+v", stDrift)
	}

	// 7. Uninstall removes managed block + plugins/rex-bots/ and restores exact original init.lua,
	// while keeping plugins/leaf/ untouched.
	aUn, outUn, errUn := newTestApp(t, home, "", "")
	if code := aUn.run([]string{"rex", "uninstall", "--config-dir", cfgDir, "--no-reload", "--json"}); code != 0 {
		t.Fatalf("uninstall exit=%d stderr=%s", code, errUn.String())
	}
	var unRes rexUninstallResult
	if err := json.Unmarshal(outUn.Bytes(), &unRes); err != nil {
		t.Fatal(err)
	}
	if !unRes.BlockRemoved || !unRes.PluginRemoved {
		t.Fatalf("expected BlockRemoved and PluginRemoved, got %+v", unRes)
	}
	if _, err := os.Stat(filepath.Join(cfgDir, "plugins", "rex-bots")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected plugins/rex-bots removed, err=%v", err)
	}
	if _, err := os.Stat(leafPluginPath); err != nil {
		t.Fatalf("plugins/leaf was unexpectedly affected: %v", err)
	}
	restoredInit, err := os.ReadFile(initPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(restoredInit) != origInit {
		t.Fatalf("init.lua not cleanly restored after uninstall:\ngot:\n%q\nwant:\n%q", string(restoredInit), origInit)
	}

	// 8. Second uninstall is idempotent.
	aUn2, outUn2, errUn2 := newTestApp(t, home, "", "")
	if code := aUn2.run([]string{"rex", "uninstall", "--config-dir", cfgDir, "--no-reload", "--json"}); code != 0 {
		t.Fatalf("second uninstall exit=%d stderr=%s", code, errUn2.String())
	}
	var unRes2 rexUninstallResult
	if err := json.Unmarshal(outUn2.Bytes(), &unRes2); err != nil || unRes2.BlockRemoved || unRes2.PluginRemoved {
		t.Fatalf("expected no-op second uninstall, got %+v err=%v", unRes2, err)
	}
}

func TestCmdRexEdgeCases(t *testing.T) {
	home := filepath.Join(t.TempDir(), "rb-home")

	t.Run("fresh_empty_config_dir_and_reload_soft_failure", func(t *testing.T) {
		cfgDir := filepath.Join(t.TempDir(), "brand-new-rex")
		reloadCalled := false
		a, out, stderr := newTestApp(t, home, "", "")
		a.reloadRexFn = func(context.Context) (string, error) {
			reloadCalled = true
			return "Rex not running; reload manually", errors.New("connection refused")
		}
		// Omit --bin and keep test binaryPath (non-existent) to verify safe fallback to "rex-bots".
		if code := a.run([]string{"rex", "install", "--config-dir", cfgDir, "--json"}); code != 0 {
			t.Fatalf("fresh install failed exit=%d stderr=%s", code, stderr.String())
		}
		if !reloadCalled {
			t.Fatal("expected reloadRexFn to be called when --no-reload is false")
		}
		var res rexInstallResult
		if err := json.Unmarshal(out.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		if res.Reloaded || res.ReloadNote == "" {
			t.Fatalf("expected soft reload warning without failing install, got %+v", res)
		}
		if strings.Contains(res.BinPath, "/tmp/") || strings.Contains(res.BinPath, ".test") {
			t.Fatalf("must not pin ephemeral/test binary path: %q", res.BinPath)
		}
	})

	t.Run("unclosed_marker_refuses_corrupt_write", func(t *testing.T) {
		cfgDir := t.TempDir()
		corrupt := "-- user line\n" + rexBlockStart + "\n-- missing end marker\n"
		if err := os.WriteFile(filepath.Join(cfgDir, "init.lua"), []byte(corrupt), 0o644); err != nil {
			t.Fatal(err)
		}
		a, _, stderr := newTestApp(t, home, "", "")
		if code := a.run([]string{"rex", "install", "--config-dir", cfgDir, "--bin", "rex-bots", "--no-reload"}); code == 0 {
			t.Fatalf("expected non-zero exit on unclosed marker")
		}
		if !strings.Contains(stderr.String(), "unclosed") {
			t.Fatalf("expected unclosed marker error, got %q", stderr.String())
		}
		after, _ := os.ReadFile(filepath.Join(cfgDir, "init.lua"))
		if string(after) != corrupt {
			t.Fatalf("corrupt init.lua must not be modified on error")
		}
	})

	t.Run("preserves_symlinked_init_lua_for_dotfiles", func(t *testing.T) {
		dotfilesDir := t.TempDir()
		realInit := filepath.Join(dotfilesDir, "rex-init.lua")
		if err := os.WriteFile(realInit, []byte("-- dotfiles init\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cfgDir := t.TempDir()
		linkPath := filepath.Join(cfgDir, "init.lua")
		if err := os.Symlink(realInit, linkPath); err != nil {
			t.Fatal(err)
		}

		a, _, stderr := newTestApp(t, home, "", "")
		if code := a.run([]string{"rex", "install", "--config-dir", cfgDir, "--bin", "/usr/local/bin/rex-bots", "--no-reload"}); code != 0 {
			t.Fatalf("install on symlink init.lua failed: %s", stderr.String())
		}
		info, err := os.Lstat(linkPath)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("expected init.lua to remain a symlink, mode=%v err=%v", info.Mode(), err)
		}
		body, _ := os.ReadFile(realInit)
		if !strings.Contains(string(body), "-- dotfiles init") || !strings.Contains(string(body), rexBlockStart) {
			t.Fatalf("expected dotfiles target updated cleanly, got:\n%s", string(body))
		}
	})

	t.Run("middle_block_replace_and_remove_preserves_surrounding_sections", func(t *testing.T) {
		cfgDir := t.TempDir()
		initPath := filepath.Join(cfgDir, "init.lua")
		initial := "-- top section\nrex.bind(\"cmd+k\", \"pane.go_to\")\n\n" +
			rexBlockStart + "\n-- plugin: 0000000000000000\ndofile(\"/old\").setup({})\n" + rexBlockEnd + "\n\n" +
			"-- bottom section\nrequire(\"rex-rawcopy\").setup({})\n"
		if err := os.WriteFile(initPath, []byte(initial), 0o644); err != nil {
			t.Fatal(err)
		}

		// Replace in place
		a1, _, err1 := newTestApp(t, home, "", "")
		if code := a1.run([]string{"rex", "install", "--config-dir", cfgDir, "--bin", "/usr/local/bin/rex-bots", "--no-reload"}); code != 0 {
			t.Fatalf("install middle block failed: %s", err1.String())
		}
		midBytes, _ := os.ReadFile(initPath)
		mid := string(midBytes)
		topIdx := strings.Index(mid, "-- top section")
		rbIdx := strings.Index(mid, rexBlockStart)
		botIdx := strings.Index(mid, "-- bottom section")
		if !(topIdx >= 0 && topIdx < rbIdx && rbIdx < botIdx) {
			t.Fatalf("expected managed block replaced in place between top and bottom:\n%s", mid)
		}

		// Remove middle block cleanly keeping single blank line between top and bottom
		a2, _, err2 := newTestApp(t, home, "", "")
		if code := a2.run([]string{"rex", "uninstall", "--config-dir", cfgDir, "--no-reload"}); code != 0 {
			t.Fatalf("uninstall middle block failed: %s", err2.String())
		}
		afterBytes, _ := os.ReadFile(initPath)
		wantAfter := "-- top section\nrex.bind(\"cmd+k\", \"pane.go_to\")\n\n-- bottom section\nrequire(\"rex-rawcopy\").setup({})\n"
		if string(afterBytes) != wantAfter {
			t.Fatalf("unexpected middle uninstall output:\ngot:\n%q\nwant:\n%q", string(afterBytes), wantAfter)
		}
	})

	t.Run("init_prints_rex_install_next_step", func(t *testing.T) {
		initHome := filepath.Join(t.TempDir(), "init-hint")
		a, out, stderr := newTestApp(t, initHome, "", "")
		if code := a.run([]string{"init"}); code != 0 {
			t.Fatalf("init failed exit=%d stderr=%s", code, stderr.String())
		}
		if !strings.Contains(out.String(), `rex-bots rex install`) {
			t.Fatalf("expected init hint to point to `rex-bots rex install`, got:\n%s", out.String())
		}
		if strings.Contains(out.String(), "alt+cmd+t") {
			t.Fatalf("init hint must not reference conflicting alt+cmd+t, got:\n%s", out.String())
		}
	})
}

func TestCmdRexInstallKeybindingFlags(t *testing.T) {
	home := filepath.Join(t.TempDir(), "rb-home")

	runInstall := func(t *testing.T, extraArgs ...string) (string, string) {
		t.Helper()
		cfgDir := filepath.Join(t.TempDir(), "rex-cfg")
		args := append([]string{"rex", "install", "--config-dir", cfgDir, "--bin", "/usr/local/bin/rex-bots", "--no-reload"}, extraArgs...)
		a, out, stderr := newTestApp(t, home, "", "")
		if code := a.run(args); code != 0 {
			t.Fatalf("rex install %v exit=%d stderr=%s", extraArgs, code, stderr.String())
		}
		raw, err := os.ReadFile(filepath.Join(cfgDir, "init.lua"))
		if err != nil {
			t.Fatalf("read init.lua: %v", err)
		}
		return string(raw), out.String()
	}

	t.Run("default_binds_no_keys", func(t *testing.T) {
		initLua, stdout := runInstall(t)
		if strings.Contains(initLua, "inbox_key") || strings.Contains(initLua, "goto_key") || strings.Contains(initLua, "toggle_key") {
			t.Fatalf("default install must not bind keys:\n%s", initLua)
		}
		if !strings.Contains(initLua, `setup({ bin = { "/usr/local/bin/rex-bots" } })`) {
			t.Fatalf("expected bin-only setup:\n%s", initLua)
		}
		if strings.Contains(stdout, "alt+cmd+t") || !strings.Contains(stdout, "--with-keys") {
			t.Fatalf("unexpected default stdout:\n%s", stdout)
		}
	})

	t.Run("with_keys_binds_non_conflicting_defaults", func(t *testing.T) {
		initLua, stdout := runInstall(t, "--with-keys")
		want := `setup({ bin = { "/usr/local/bin/rex-bots" }, inbox_key = "alt+cmd+b", goto_key = "alt+cmd+g", toggle_key = "alt+cmd+u" })`
		if !strings.Contains(initLua, want) {
			t.Fatalf("missing %q in init.lua:\n%s", want, initLua)
		}
		if strings.Contains(initLua, "alt+cmd+t") || strings.Contains(stdout, "alt+cmd+t") {
			t.Fatalf("--with-keys must not reference alt+cmd+t:\ninit.lua:\n%s\nstdout:\n%s", initLua, stdout)
		}
	})

	t.Run("explicit_single_key_flag_binds_only_that_key", func(t *testing.T) {
		initLua, _ := runInstall(t, "--inbox-key", "alt+cmd+i")
		want := `setup({ bin = { "/usr/local/bin/rex-bots" }, inbox_key = "alt+cmd+i" })`
		if !strings.Contains(initLua, want) {
			t.Fatalf("expected only inbox_key bound:\n%s", initLua)
		}
		if strings.Contains(initLua, "goto_key") || strings.Contains(initLua, "toggle_key") {
			t.Fatalf("unexpected extra keys bound:\n%s", initLua)
		}
	})

	t.Run("explicit_goto_and_toggle_key_flags", func(t *testing.T) {
		initLua, _ := runInstall(t, "--goto-key", "alt+cmd+1", "--toggle-key", "alt+cmd+2")
		want := `setup({ bin = { "/usr/local/bin/rex-bots" }, goto_key = "alt+cmd+1", toggle_key = "alt+cmd+2" })`
		if !strings.Contains(initLua, want) {
			t.Fatalf("expected goto_key and toggle_key bound:\n%s", initLua)
		}
		if strings.Contains(initLua, "inbox_key") {
			t.Fatalf("unexpected inbox_key bound:\n%s", initLua)
		}
	})

	t.Run("with_keys_allows_overriding_or_clearing_single_key", func(t *testing.T) {
		initLua, _ := runInstall(t, "--with-keys", "--toggle-key", "")
		want := `setup({ bin = { "/usr/local/bin/rex-bots" }, inbox_key = "alt+cmd+b", goto_key = "alt+cmd+g" })`
		if !strings.Contains(initLua, want) {
			t.Fatalf("expected toggle_key cleared while keeping other --with-keys defaults:\n%s", initLua)
		}
	})

	t.Run("no_keys_backwards_compatible_and_overrides_with_keys", func(t *testing.T) {
		initLua1, _ := runInstall(t, "--no-keys")
		if strings.Contains(initLua1, "inbox_key") || strings.Contains(initLua1, "goto_key") || strings.Contains(initLua1, "toggle_key") {
			t.Fatalf("--no-keys must bind no keys:\n%s", initLua1)
		}
		initLua2, _ := runInstall(t, "--with-keys", "--inbox-key", "alt+cmd+i", "--no-keys")
		if strings.Contains(initLua2, "inbox_key") || strings.Contains(initLua2, "goto_key") || strings.Contains(initLua2, "toggle_key") {
			t.Fatalf("--no-keys must override --with-keys and individual key flags:\n%s", initLua2)
		}
	})
}
