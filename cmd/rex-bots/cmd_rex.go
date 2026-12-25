package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	rexassets "rex-bots/assets/rex"
)

const (
	rexBlockStart = "-- >>> rex-bots >>>"
	rexBlockEnd   = "-- <<< rex-bots <<<"

	defaultRexInboxKey  = "alt+cmd+b"
	defaultRexGotoKey   = "alt+cmd+g"
	defaultRexToggleKey = "alt+cmd+u"

	rexDirPerm  os.FileMode = 0o755
	rexFilePerm os.FileMode = 0o644
)

type rexReloadFunc func(ctx context.Context) (string, error)

func defaultRexReload(ctx context.Context) (string, error) {
	rexBin, err := exec.LookPath("rex")
	if err != nil {
		return "rex CLI not found in PATH; reload Rex config manually after starting Rex", err
	}
	cmd := exec.CommandContext(ctx, rexBin, "--autostart=false", "config", "reload")
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Sprintf("Rex server not reloaded (%s); run `rex config reload` once Rex is running", msg), err
	}
	return "reloaded Rex config", nil
}

type rexInstallResult struct {
	Action         string `json:"action"`
	DryRun         bool   `json:"dry_run"`
	ConfigDir      string `json:"config_dir"`
	PluginPath     string `json:"plugin_path"`
	InitLuaPath    string `json:"init_lua_path"`
	BinPath        string `json:"bin_path"`
	PluginSHA256   string `json:"plugin_sha256"`
	BlockReplaced  bool   `json:"block_replaced"`
	Reloaded       bool   `json:"reloaded"`
	ReloadNote     string `json:"reload_note,omitempty"`
	Warning        string `json:"warning,omitempty"`
	ManagedSnippet string `json:"managed_snippet,omitempty"`
}

type rexUninstallResult struct {
	Action        string `json:"action"`
	DryRun        bool   `json:"dry_run"`
	ConfigDir     string `json:"config_dir"`
	PluginDir     string `json:"plugin_dir"`
	InitLuaPath   string `json:"init_lua_path"`
	BlockRemoved  bool   `json:"block_removed"`
	PluginRemoved bool   `json:"plugin_removed"`
	Reloaded      bool   `json:"reloaded"`
	ReloadNote    string `json:"reload_note,omitempty"`
}

type rexStatusResult struct {
	ConfigDir      string `json:"config_dir"`
	PluginPath     string `json:"plugin_path"`
	InitLuaPath    string `json:"init_lua_path"`
	Installed      bool   `json:"installed"`
	PluginExists   bool   `json:"plugin_exists"`
	InitHasBlock   bool   `json:"init_has_block"`
	EmbeddedSHA256 string `json:"embedded_sha256"`
	PluginSHA256   string `json:"plugin_sha256,omitempty"`
	BlockSHA256    string `json:"block_sha256,omitempty"`
	PluginUpToDate bool   `json:"plugin_up_to_date"`
	BlockUpToDate  bool   `json:"block_up_to_date"`
	Drifted        bool   `json:"drifted"`
}

func (a *app) cmdRex(args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		a.printRexUsage(a.stdout)
		if len(args) == 0 {
			return errors.New("missing rex subcommand (install, uninstall, status)")
		}
		return nil
	}

	switch args[0] {
	case "install":
		return a.cmdRexInstall(args[1:])
	case "uninstall":
		return a.cmdRexUninstall(args[1:])
	case "status":
		return a.cmdRexStatus(args[1:])
	default:
		return fmt.Errorf("unknown rex subcommand %q (expected install|uninstall|status)", args[0])
	}
}

func (a *app) printRexUsage(w io.Writer) {
	fmt.Fprintln(w, `Usage: rex-bots rex <install|uninstall|status> [flags]

Subcommands:
  install    Install rex-bots Rex Lua plugin and managed block into ~/.config/rex/init.lua
  uninstall  Remove managed block from ~/.config/rex/init.lua and delete plugins/rex-bots/
  status     Inspect Rex plugin installation state and detect hash drift`)
}

func (a *app) cmdRexInstall(args []string) error {
	fs := newFlagSet("rex install", a.stderr)
	configDirFlag := fs.String("config-dir", "", "Rex config directory (default ~/.config/rex)")
	binFlag := fs.String("bin", "", "Path or command name of rex-bots binary for setup({ bin = ... })")
	withKeys := fs.Bool("with-keys", false, fmt.Sprintf("Opt in to recommended shortcut keys (%s, %s, %s)", defaultRexInboxKey, defaultRexGotoKey, defaultRexToggleKey))
	inboxKey := fs.String("inbox-key", "", fmt.Sprintf("Keybinding for rex_bots_inbox (opt-in; --with-keys default: %s)", defaultRexInboxKey))
	gotoKey := fs.String("goto-key", "", fmt.Sprintf("Keybinding for rex_bots_goto (opt-in; --with-keys default: %s)", defaultRexGotoKey))
	toggleKey := fs.String("toggle-key", "", fmt.Sprintf("Keybinding for rex_bots_toggle_board (opt-in; --with-keys default: %s)", defaultRexToggleKey))
	noKeys := fs.Bool("no-keys", false, "Skip all shortcut keybindings (default behavior; overrides --with-keys for backwards compatibility)")
	dryRun := fs.Bool("dry-run", false, "Preview changes without modifying disk or reloading Rex")
	noReload := fs.Bool("no-reload", false, "Skip `rex --autostart=false config reload`")
	asJSON := fs.Bool("json", false, "Emit JSON output")
	if err := parseFlagsInterspersed(fs, args); err != nil {
		return err
	}

	explicitFlags := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		explicitFlags[f.Name] = true
	})

	cfgDir, err := resolveRexConfigDir(*configDirFlag)
	if err != nil {
		return err
	}
	pluginDir := filepath.Join(cfgDir, "plugins", "rex-bots")
	pluginPath := filepath.Join(pluginDir, "init.lua")
	initLuaPath := filepath.Join(cfgDir, "init.lua")

	binVal, warnMsg, err := resolveRexBinPath(*binFlag, a.executablePath())
	if err != nil {
		return err
	}

	pluginBytes := []byte(rexassets.PluginLua)
	pluginHash := shortSHA256(pluginBytes)

	opts := rexSnippetOptions{
		PluginPath: pluginPath,
		BinPath:    binVal,
		PluginHash: pluginHash,
	}
	if !*noKeys {
		if *withKeys {
			opts.InboxKey = defaultRexInboxKey
			opts.GotoKey = defaultRexGotoKey
			opts.ToggleKey = defaultRexToggleKey
		}
		if explicitFlags["inbox-key"] {
			opts.InboxKey = strings.TrimSpace(*inboxKey)
		}
		if explicitFlags["goto-key"] {
			opts.GotoKey = strings.TrimSpace(*gotoKey)
		}
		if explicitFlags["toggle-key"] {
			opts.ToggleKey = strings.TrimSpace(*toggleKey)
		}
	}
	block := renderRexManagedBlock(opts)

	var existingInit []byte
	if raw, rErr := os.ReadFile(initLuaPath); rErr == nil {
		existingInit = raw
	} else if !errors.Is(rErr, os.ErrNotExist) {
		return fmt.Errorf("read %s: %w", initLuaPath, rErr)
	}

	updatedInit, replaced, err := upsertRexManagedBlock(string(existingInit), block)
	if err != nil {
		return fmt.Errorf("update %s: %w", initLuaPath, err)
	}

	res := rexInstallResult{
		Action:         "install",
		DryRun:         *dryRun,
		ConfigDir:      cfgDir,
		PluginPath:     pluginPath,
		InitLuaPath:    initLuaPath,
		BinPath:        binVal,
		PluginSHA256:   pluginHash,
		BlockReplaced:  replaced,
		Warning:        warnMsg,
		ManagedSnippet: block,
	}

	if !*dryRun {
		if err := writeFileAtomicPerm(pluginPath, pluginBytes, rexDirPerm, rexFilePerm); err != nil {
			return fmt.Errorf("write plugin %s: %w", pluginPath, err)
		}
		if err := writeInitLuaAtomic(initLuaPath, []byte(updatedInit)); err != nil {
			return fmt.Errorf("write %s: %w", initLuaPath, err)
		}
		if !*noReload {
			res.Reloaded, res.ReloadNote = a.tryReloadRex()
		}
	}

	if *asJSON {
		return a.writeJSON(res)
	}

	if *dryRun {
		fmt.Fprintf(a.stdout, "[dry-run] Would write plugin: %s (sha256:%s)\n", res.PluginPath, res.PluginSHA256)
		verb := "append"
		if res.BlockReplaced {
			verb = "replace"
		}
		fmt.Fprintf(a.stdout, "[dry-run] Would %s managed block in: %s\n", verb, res.InitLuaPath)
		if res.Warning != "" {
			fmt.Fprintf(a.stdout, "Warning: %s\n", res.Warning)
		}
		fmt.Fprintln(a.stdout, "\n"+res.ManagedSnippet)
		return nil
	}

	fmt.Fprintf(a.stdout, "Installed rex-bots Rex plugin: %s (sha256:%s)\n", res.PluginPath, res.PluginSHA256)
	if res.BlockReplaced {
		fmt.Fprintf(a.stdout, "Updated managed block in: %s\n", res.InitLuaPath)
	} else {
		fmt.Fprintf(a.stdout, "Added managed block to: %s\n", res.InitLuaPath)
	}
	if res.Warning != "" {
		fmt.Fprintf(a.stdout, "Note: %s\n", res.Warning)
	}
	if res.ReloadNote != "" {
		fmt.Fprintf(a.stdout, "Rex reload: %s\n", res.ReloadNote)
	}
	if opts.GotoKey != "" && opts.ToggleKey != "" {
		fmt.Fprintf(a.stdout, "Next: run \"rex-bots up\" (or press %s / %s in Rex to auto-start).\n", opts.GotoKey, opts.ToggleKey)
	} else if opts.InboxKey != "" || opts.GotoKey != "" || opts.ToggleKey != "" {
		fmt.Fprintln(a.stdout, `Next: run "rex-bots up" to start the daemon and set up the bots workspace.`)
	} else {
		fmt.Fprintln(a.stdout, `Next: run "rex-bots up" to start the daemon and set up the bots workspace (or run "Rex Bots" actions from Rex Command Palette; pass --with-keys to bind shortcuts).`)
	}
	return nil
}

func (a *app) cmdRexUninstall(args []string) error {
	fs := newFlagSet("rex uninstall", a.stderr)
	configDirFlag := fs.String("config-dir", "", "Rex config directory (default ~/.config/rex)")
	dryRun := fs.Bool("dry-run", false, "Preview removal without modifying disk or reloading Rex")
	noReload := fs.Bool("no-reload", false, "Skip `rex --autostart=false config reload`")
	asJSON := fs.Bool("json", false, "Emit JSON output")
	if err := parseFlagsInterspersed(fs, args); err != nil {
		return err
	}

	cfgDir, err := resolveRexConfigDir(*configDirFlag)
	if err != nil {
		return err
	}
	pluginDir := filepath.Join(cfgDir, "plugins", "rex-bots")
	initLuaPath := filepath.Join(cfgDir, "init.lua")

	res := rexUninstallResult{
		Action:      "uninstall",
		DryRun:      *dryRun,
		ConfigDir:   cfgDir,
		PluginDir:   pluginDir,
		InitLuaPath: initLuaPath,
	}

	var updatedInit string
	var needWriteInit bool
	if raw, rErr := os.ReadFile(initLuaPath); rErr == nil {
		cleaned, removed, uErr := removeRexManagedBlock(string(raw))
		if uErr != nil {
			return fmt.Errorf("parse %s: %w", initLuaPath, uErr)
		}
		res.BlockRemoved = removed
		if removed {
			updatedInit = cleaned
			needWriteInit = true
		}
	} else if !errors.Is(rErr, os.ErrNotExist) {
		return fmt.Errorf("read %s: %w", initLuaPath, rErr)
	}

	if _, statErr := os.Stat(pluginDir); statErr == nil {
		res.PluginRemoved = true
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("stat %s: %w", pluginDir, statErr)
	}

	if !*dryRun {
		if needWriteInit {
			if err := writeInitLuaAtomic(initLuaPath, []byte(updatedInit)); err != nil {
				return fmt.Errorf("write %s: %w", initLuaPath, err)
			}
		}
		if res.PluginRemoved {
			if err := os.RemoveAll(pluginDir); err != nil {
				return fmt.Errorf("remove %s: %w", pluginDir, err)
			}
		}
		if !*noReload && (res.BlockRemoved || res.PluginRemoved) {
			res.Reloaded, res.ReloadNote = a.tryReloadRex()
		}
	}

	if *asJSON {
		return a.writeJSON(res)
	}

	if *dryRun {
		fmt.Fprintf(a.stdout, "[dry-run] Remove managed block from %s: %v\n", res.InitLuaPath, res.BlockRemoved)
		fmt.Fprintf(a.stdout, "[dry-run] Remove plugin dir %s: %v\n", res.PluginDir, res.PluginRemoved)
		return nil
	}

	if !res.BlockRemoved && !res.PluginRemoved {
		fmt.Fprintf(a.stdout, "rex-bots Rex plugin is not installed in %s\n", res.ConfigDir)
		return nil
	}
	if res.BlockRemoved {
		fmt.Fprintf(a.stdout, "Removed managed block from: %s\n", res.InitLuaPath)
	}
	if res.PluginRemoved {
		fmt.Fprintf(a.stdout, "Removed plugin directory: %s\n", res.PluginDir)
	}
	if res.ReloadNote != "" {
		fmt.Fprintf(a.stdout, "Rex reload: %s\n", res.ReloadNote)
	}
	return nil
}

func (a *app) cmdRexStatus(args []string) error {
	fs := newFlagSet("rex status", a.stderr)
	configDirFlag := fs.String("config-dir", "", "Rex config directory (default ~/.config/rex)")
	asJSON := fs.Bool("json", false, "Emit JSON output")
	if err := parseFlagsInterspersed(fs, args); err != nil {
		return err
	}

	cfgDir, err := resolveRexConfigDir(*configDirFlag)
	if err != nil {
		return err
	}
	pluginPath := filepath.Join(cfgDir, "plugins", "rex-bots", "init.lua")
	initLuaPath := filepath.Join(cfgDir, "init.lua")

	embeddedHash := shortSHA256([]byte(rexassets.PluginLua))
	res := rexStatusResult{
		ConfigDir:      cfgDir,
		PluginPath:     pluginPath,
		InitLuaPath:    initLuaPath,
		EmbeddedSHA256: embeddedHash,
	}

	if raw, rErr := os.ReadFile(pluginPath); rErr == nil {
		res.PluginExists = true
		res.PluginSHA256 = shortSHA256(raw)
		res.PluginUpToDate = res.PluginSHA256 == embeddedHash
	} else if !errors.Is(rErr, os.ErrNotExist) {
		return fmt.Errorf("read %s: %w", pluginPath, rErr)
	}

	if raw, rErr := os.ReadFile(initLuaPath); rErr == nil {
		blockText, hasBlock, bErr := extractRexManagedBlock(string(raw))
		if bErr != nil {
			return fmt.Errorf("inspect %s: %w", initLuaPath, bErr)
		}
		res.InitHasBlock = hasBlock
		if hasBlock {
			res.BlockSHA256 = parseBlockPluginHash(blockText)
			res.BlockUpToDate = res.BlockSHA256 == embeddedHash
		}
	} else if !errors.Is(rErr, os.ErrNotExist) {
		return fmt.Errorf("read %s: %w", initLuaPath, rErr)
	}

	res.Installed = res.PluginExists && res.InitHasBlock
	if res.PluginExists || res.InitHasBlock {
		res.Drifted = !res.Installed || !res.PluginUpToDate || !res.BlockUpToDate
	}

	if *asJSON {
		return a.writeJSON(res)
	}

	state := "not installed"
	if res.Installed && !res.Drifted {
		state = "installed (up to date)"
	} else if res.Installed && res.Drifted {
		state = "installed (drifted — run `rex-bots rex install` to update)"
	} else if res.PluginExists || res.InitHasBlock {
		state = "partially installed (drifted — run `rex-bots rex install` to repair)"
	}
	fmt.Fprintf(a.stdout, "Rex plugin status : %s\n", state)
	fmt.Fprintf(a.stdout, "  config dir      : %s\n", res.ConfigDir)
	fmt.Fprintf(a.stdout, "  plugin file     : %s (exists=%v, sha256=%s, embedded=%s)\n",
		res.PluginPath, res.PluginExists, emptyDash(res.PluginSHA256), res.EmbeddedSHA256)
	fmt.Fprintf(a.stdout, "  init.lua block  : %s (present=%v, block_sha256=%s)\n",
		res.InitLuaPath, res.InitHasBlock, emptyDash(res.BlockSHA256))
	return nil
}

func (a *app) tryReloadRex() (bool, string) {
	fn := a.reloadRexFn
	if fn == nil {
		fn = defaultRexReload
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	note, err := fn(ctx)
	return err == nil, note
}

func resolveRexConfigDir(flagVal string) (string, error) {
	raw := strings.TrimSpace(flagVal)
	if raw == "" {
		homeDir, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory: %w", err)
		}
		raw = filepath.Join(homeDir, ".config", "rex")
	} else if raw == "~" || strings.HasPrefix(raw, "~/") {
		homeDir, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory: %w", err)
		}
		if raw == "~" {
			raw = homeDir
		} else {
			raw = filepath.Join(homeDir, raw[2:])
		}
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", fmt.Errorf("resolve config dir %q: %w", raw, err)
	}
	return filepath.Clean(abs), nil
}

// resolveRexBinPath determines the binary string written into `bin = { ... }`.
// It avoids pinning ephemeral `go run` / `go test` temporary binaries.
func resolveRexBinPath(explicitFlag, currentExe string) (string, string, error) {
	explicit := strings.TrimSpace(explicitFlag)
	if explicit != "" {
		if explicit == "~" || strings.HasPrefix(explicit, "~/") {
			homeDir, err := os.UserHomeDir()
			if err != nil {
				return "", "", fmt.Errorf("resolve home directory for --bin: %w", err)
			}
			if explicit == "~" {
				explicit = homeDir
			} else {
				explicit = filepath.Join(homeDir, explicit[2:])
			}
		}
		if strings.ContainsRune(explicit, filepath.Separator) {
			abs, err := filepath.Abs(explicit)
			if err != nil {
				return "", "", fmt.Errorf("resolve --bin %q: %w", explicit, err)
			}
			return filepath.Clean(abs), "", nil
		}
		return explicit, "", nil
	}

	if candidate := resolveDelegateBinary(currentExe); candidate != "" && !isEphemeralBuildPath(candidate) {
		return candidate, "", nil
	}
	if lookedUp, err := exec.LookPath("rex-bots"); err == nil && lookedUp != "" && !isEphemeralBuildPath(lookedUp) {
		if abs, aErr := filepath.Abs(lookedUp); aErr == nil {
			return filepath.Clean(abs), "", nil
		}
		return lookedUp, "", nil
	}
	return "rex-bots", "running from temporary/test binary; configured bin={\"rex-bots\"} (pass --bin /path/to/rex-bots to pin an explicit path)", nil
}

func isEphemeralBuildPath(p string) bool {
	clean := filepath.ToSlash(filepath.Clean(p))
	if strings.Contains(clean, "/go-build") {
		return true
	}
	if tmpDir := strings.TrimSpace(os.TempDir()); tmpDir != "" {
		cleanTmp := filepath.ToSlash(filepath.Clean(tmpDir))
		if clean == cleanTmp || strings.HasPrefix(clean, cleanTmp+"/") {
			return true
		}
	}
	if strings.HasPrefix(clean, "/tmp/") || strings.HasPrefix(clean, "/private/tmp/") || strings.HasPrefix(clean, "/var/folders/") || strings.HasPrefix(clean, "/private/var/folders/") {
		return true
	}
	return false
}

type rexSnippetOptions struct {
	PluginPath string
	BinPath    string
	PluginHash string
	InboxKey   string
	GotoKey    string
	ToggleKey  string
}

func renderRexManagedBlock(opts rexSnippetOptions) string {
	fields := []string{
		fmt.Sprintf("bin = { %s }", luaStringLiteral(opts.BinPath)),
	}
	if opts.InboxKey != "" {
		fields = append(fields, fmt.Sprintf("inbox_key = %s", luaStringLiteral(opts.InboxKey)))
	}
	if opts.GotoKey != "" {
		fields = append(fields, fmt.Sprintf("goto_key = %s", luaStringLiteral(opts.GotoKey)))
	}
	if opts.ToggleKey != "" {
		fields = append(fields, fmt.Sprintf("toggle_key = %s", luaStringLiteral(opts.ToggleKey)))
	}

	lines := []string{
		rexBlockStart,
		"-- Managed by `rex-bots rex install`; `rex-bots rex uninstall` removes it.",
		fmt.Sprintf("-- plugin: %s", opts.PluginHash),
		fmt.Sprintf("dofile(%s).setup({ %s })", luaStringLiteral(opts.PluginPath), strings.Join(fields, ", ")),
		rexBlockEnd,
	}
	return strings.Join(lines, "\n")
}

func luaStringLiteral(s string) string {
	var sb strings.Builder
	sb.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			sb.WriteString(`\\`)
		case '"':
			sb.WriteString(`\"`)
		case '\n':
			sb.WriteString(`\n`)
		case '\r':
			sb.WriteString(`\r`)
		case '\t':
			sb.WriteString(`\t`)
		default:
			sb.WriteByte(s[i])
		}
	}
	sb.WriteByte('"')
	return sb.String()
}

func shortSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:16]
}

var pluginHashLineRe = regexp.MustCompile(`(?m)^--\s*plugin:\s*([0-9a-fA-F]{16,64})\s*$`)

func parseBlockPluginHash(block string) string {
	m := pluginHashLineRe.FindStringSubmatch(block)
	if len(m) >= 2 {
		return strings.ToLower(m[1])
	}
	return ""
}

func findManagedBlockLineRange(lines []string) (startIdx, endIdx int, found bool, err error) {
	startIdx = -1
	endIdx = -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == rexBlockStart {
			if startIdx != -1 {
				return -1, -1, false, errors.New("multiple rex-bots start markers found in init.lua")
			}
			startIdx = i
		} else if trimmed == rexBlockEnd {
			if startIdx == -1 {
				return -1, -1, false, errors.New("orphan rex-bots end marker found before start marker in init.lua")
			}
			endIdx = i
			break
		}
	}
	if startIdx != -1 && endIdx == -1 {
		return -1, -1, false, errors.New("unclosed rex-bots managed block in init.lua")
	}
	if startIdx == -1 {
		return -1, -1, false, nil
	}
	return startIdx, endIdx, true, nil
}

func splitLinesNormalized(content string) []string {
	if content == "" {
		return nil
	}
	norm := strings.ReplaceAll(content, "\r\n", "\n")
	trimmedEnd := strings.TrimSuffix(norm, "\n")
	if trimmedEnd == "" {
		return nil
	}
	return strings.Split(trimmedEnd, "\n")
}

func extractRexManagedBlock(content string) (string, bool, error) {
	lines := splitLinesNormalized(content)
	startIdx, endIdx, found, err := findManagedBlockLineRange(lines)
	if err != nil || !found {
		return "", false, err
	}
	return strings.Join(lines[startIdx:endIdx+1], "\n"), true, nil
}

func upsertRexManagedBlock(existing, block string) (updated string, replaced bool, err error) {
	lines := splitLinesNormalized(existing)
	blockLines := strings.Split(block, "\n")

	startIdx, endIdx, found, err := findManagedBlockLineRange(lines)
	if err != nil {
		return "", false, err
	}
	if found {
		out := make([]string, 0, len(lines)-(endIdx-startIdx+1)+len(blockLines))
		out = append(out, lines[:startIdx]...)
		out = append(out, blockLines...)
		out = append(out, lines[endIdx+1:]...)
		return strings.Join(out, "\n") + "\n", true, nil
	}

	if len(lines) == 0 {
		return block + "\n", false, nil
	}

	// Trim trailing blank lines before appending a clean single blank separator line.
	end := len(lines)
	for end > 0 && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	if end == 0 {
		return block + "\n", false, nil
	}
	out := make([]string, 0, end+1+len(blockLines))
	out = append(out, lines[:end]...)
	out = append(out, "")
	out = append(out, blockLines...)
	return strings.Join(out, "\n") + "\n", false, nil
}

func removeRexManagedBlock(existing string) (cleaned string, removed bool, err error) {
	lines := splitLinesNormalized(existing)
	startIdx, endIdx, found, err := findManagedBlockLineRange(lines)
	if err != nil || !found {
		return existing, false, err
	}

	before := append([]string(nil), lines[:startIdx]...)
	after := append([]string(nil), lines[endIdx+1:]...)

	// Collapse redundant separator blank lines created around the removed block.
	for len(before) > 0 && strings.TrimSpace(before[len(before)-1]) == "" {
		before = before[:len(before)-1]
	}
	for len(after) > 0 && strings.TrimSpace(after[0]) == "" {
		after = after[1:]
	}

	switch {
	case len(before) == 0 && len(after) == 0:
		return "", true, nil
	case len(before) == 0:
		return strings.Join(after, "\n") + "\n", true, nil
	case len(after) == 0:
		return strings.Join(before, "\n") + "\n", true, nil
	default:
		out := make([]string, 0, len(before)+1+len(after))
		out = append(out, before...)
		out = append(out, "")
		out = append(out, after...)
		return strings.Join(out, "\n") + "\n", true, nil
	}
}

// writeInitLuaAtomic preserves symlinks (for dotfiles managers) and existing file permissions.
func writeInitLuaAtomic(path string, data []byte) error {
	targetPath := path
	perm := rexFilePerm

	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			resolved, rErr := filepath.EvalSymlinks(path)
			if rErr != nil {
				return fmt.Errorf("resolve symlink %s: %w", path, rErr)
			}
			targetPath = resolved
			if tInfo, tErr := os.Stat(targetPath); tErr == nil {
				perm = tInfo.Mode().Perm()
			}
		} else {
			perm = info.Mode().Perm()
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	// Avoid rewriting if exact bytes already match.
	if cur, err := os.ReadFile(targetPath); err == nil && bytes.Equal(cur, data) {
		return nil
	}
	return writeFileAtomicPerm(targetPath, data, rexDirPerm, perm)
}

func writeFileAtomicPerm(path string, data []byte, dirPerm, filePerm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if err := tmp.Chmod(filePerm); err != nil {
		cleanup()
		return err
	}
	if len(data) > 0 {
		if _, err := tmp.Write(data); err != nil {
			cleanup()
			return err
		}
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func emptyDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
