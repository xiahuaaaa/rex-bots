package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	chiefassets "rex-bots/assets/chief"
	rexassets "rex-bots/assets/rex"
	"rex-bots/internal/config"
	"rex-bots/internal/guard"
	"rex-bots/internal/rexbridge"
	"rex-bots/internal/store"
)

type initResult struct {
	Home        string `json:"home"`
	StateDB     string `json:"state_db"`
	SocketPath  string `json:"socket_path"`
	ChiefHome   string `json:"chief_home"`
	SoulMD      string `json:"soul_md"`
	MemoryMD    string `json:"memory_md"`
	ForgottenMD string `json:"forgotten_md"`
	BotsSession string `json:"bots_session,omitempty"`
}

func (a *app) cmdInit(args []string) error {
	fs := newFlagSet("init", a.stderr)
	printRexLua := fs.Bool("print-rex-lua", false, "Print thin Rex Lua plugin snippet to stdout (never modifies ~/.config/rex/init.lua)")
	ensureSession := fs.Bool("ensure-session", false, "Ensure the 'bots' Rex session exists without stealing focus")
	dryRun := fs.Bool("dry-run", false, "Do not invoke external rex CLI when --ensure-session is set")
	asJSON := fs.Bool("json", false, "Emit JSON output")
	if err := parseFlagsInterspersed(fs, args); err != nil {
		return err
	}

	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}

	// Seed SOUL.md with the rich Chief behavioral template if it doesn't exist yet,
	// before paths.Init() creates remaining baseline files atomically with 0600 perms.
	if err := config.EnsureDir(paths.Home, config.DirPerm); err != nil {
		return err
	}
	if err := config.EnsureFileAtomic(paths.SoulMD, []byte(chiefassets.DefaultSoulMD()), config.FilePerm); err != nil {
		return err
	}
	if err := paths.Init(); err != nil {
		return err
	}

	// Prepare isolated chief-home (git init + GEMINI.md + .agents/hooks.json + guard script).
	if err := prepareChiefHome(paths, a.executablePath()); err != nil {
		return err
	}

	// Initialize SQLite schema and tighten permissions.
	ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
	defer cancel()

	st, err := store.Open(ctx, paths.StateDB)
	if err != nil {
		return fmt.Errorf("init state.sqlite: %w", err)
	}
	if err := st.Close(); err != nil {
		return fmt.Errorf("close state.sqlite: %w", err)
	}

	sockPath, err := paths.SafeSocketPath()
	if err != nil {
		return err
	}

	res := initResult{
		Home:        paths.Home,
		StateDB:     paths.StateDB,
		SocketPath:  sockPath,
		ChiefHome:   paths.ChiefHome,
		SoulMD:      paths.SoulMD,
		MemoryMD:    paths.MemoryMD,
		ForgottenMD: paths.ForgottenMD,
	}

	if *ensureSession {
		bridge := rexbridge.NewBridge(rexbridge.BridgeConfig{DryRun: *dryRun})
		sess, err := bridge.EnsureBotsSession(ctx)
		if err != nil {
			return fmt.Errorf("ensure bots session: %w", err)
		}
		res.BotsSession = sess.SessionID
	}

	if *printRexLua {
		if *asJSON {
			return a.writeJSON(map[string]any{
				"init":    res,
				"rex_lua": rexassets.PluginLua,
			})
		}
		fmt.Fprintln(a.stdout, "-- Optional: save as ~/.config/rex/rex-bots.lua and require it from ~/.config/rex/init.lua:")
		fmt.Fprintln(a.stdout, "--   local rb = require('rex-bots')")
		fmt.Fprintln(a.stdout, "--   rb.setup({}) -- Command Palette actions only (no shortcut keys)")
		fmt.Fprintln(a.stdout, "--   -- Or opt in to shortcuts: rb.setup({ inbox_key = 'alt+cmd+b', goto_key = 'alt+cmd+g', toggle_key = 'alt+cmd+u' })")
		fmt.Fprintln(a.stdout)
		fmt.Fprint(a.stdout, rexassets.PluginLua)
		if !strings.HasSuffix(rexassets.PluginLua, "\n") {
			fmt.Fprintln(a.stdout)
		}
		return nil
	}

	if *asJSON {
		return a.writeJSON(res)
	}

	fmt.Fprintf(a.stdout, "Initialized rex-bots home: %s\n", res.Home)
	fmt.Fprintf(a.stdout, "  state.sqlite : %s\n", res.StateDB)
	fmt.Fprintf(a.stdout, "  daemon.sock  : %s\n", res.SocketPath)
	fmt.Fprintf(a.stdout, "  chief-home   : %s\n", res.ChiefHome)
	if res.BotsSession != "" {
		fmt.Fprintf(a.stdout, "  bots session : %s\n", res.BotsSession)
	}
	fmt.Fprintln(a.stdout, "Note: global ~/.config/rex and ~/.gemini files were NOT modified.")
	fmt.Fprintln(a.stdout, `Next: run "rex-bots rex install" then "rex-bots up" (pass --with-keys to opt in to default Rex shortcuts).`)
	return nil
}

// prepareChiefHome idempotently sets up the isolated chief-home directory:
// - isolated `git init` boundary so agy never walks upward into parent workspaces
// - GEMINI.md rendered with SOUL.md / MEMORY.md / chief-ctl instructions
// - .agents/hooks.json + .agents/rexbots-chief-guard.sh deterministic PreToolUse guardrail
func prepareChiefHome(paths *config.Paths, binaryPath string) error {
	if err := config.EnsureDir(paths.ChiefHome, config.DirPerm); err != nil {
		return err
	}
	if err := config.EnsureDir(paths.ChiefAgentsDir(), config.DirPerm); err != nil {
		return err
	}

	// Ensure isolated .git directory inside chief-home.
	gitDir := filepath.Join(paths.ChiefHome, ".git")
	if _, err := os.Stat(gitDir); os.IsNotExist(err) {
		cmd := exec.Command("git", "init", "-q")
		cmd.Dir = paths.ChiefHome
		if out, gitErr := cmd.CombinedOutput(); gitErr != nil {
			return fmt.Errorf("git init chief-home: %w (%s)", gitErr, strings.TrimSpace(string(out)))
		}
	}

	// Render chief-home/GEMINI.md.
	geminiContent := chiefassets.RenderGeminiMD(chiefassets.TemplateData{
		RexBotsHome: paths.Home,
		ChiefHome:   paths.ChiefHome,
		SpacesDir:   paths.SpacesDir,
		SoulPath:    paths.SoulMD,
		MemoryPath:  paths.MemoryMD,
		BinaryName:  "rex-bots",
	})
	if err := config.WriteFileAtomic(paths.ChiefGeminiMD(), []byte(geminiContent), config.FilePerm); err != nil {
		return fmt.Errorf("write chief GEMINI.md: %w", err)
	}

	// Render chief-home/.agents/hooks.json.
	hooksJSON, err := guard.RenderChiefHooksJSON("./rexbots-chief-guard.sh")
	if err != nil {
		return fmt.Errorf("render chief hooks.json: %w", err)
	}
	if err := config.WriteFileAtomic(paths.ChiefHooksJSON(), hooksJSON, config.FilePerm); err != nil {
		return fmt.Errorf("write chief hooks.json: %w", err)
	}

	// Render executable chief-home/.agents/rexbots-chief-guard.sh.
	// Use binary delegation when we point to an actual executable (not a `go test` binary).
	delegateBin := resolveDelegateBinary(binaryPath)
	script := guard.RenderChiefGuardScript(guard.ChiefHookScriptConfig{
		BinaryPath:  delegateBin,
		ChiefHome:   paths.ChiefHome,
		SpacesDir:   paths.SpacesDir,
		RexBotsHome: paths.Home,
	})
	scriptPath := filepath.Join(paths.ChiefAgentsDir(), "rexbots-chief-guard.sh")
	if err := config.WriteFileAtomic(scriptPath, []byte(script), 0o700); err != nil {
		return fmt.Errorf("write chief guard script: %w", err)
	}
	return nil
}

// resolveDelegateBinary returns binaryPath if it looks like a real, non-ephemeral
// rex-bots binary on disk; otherwise returns "" so guard falls back to its standalone script.
func resolveDelegateBinary(binaryPath string) string {
	p := strings.TrimSpace(binaryPath)
	if p == "" {
		return ""
	}
	base := filepath.Base(p)
	if strings.HasSuffix(base, ".test") {
		return ""
	}
	if isEphemeralBuildPath(p) {
		return ""
	}
	info, err := os.Stat(p)
	if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
		return ""
	}
	return p
}
