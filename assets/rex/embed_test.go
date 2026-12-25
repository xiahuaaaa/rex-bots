package rexassets

import (
	"bytes"
	"io/fs"
	"os/exec"
	"strings"
	"testing"
)

func TestEmbeddedAssetsExistAndConstraints(t *testing.T) {
	if strings.TrimSpace(ObserverLua) == "" {
		t.Fatal("ObserverLua is empty")
	}
	if strings.TrimSpace(PluginLua) == "" {
		t.Fatal("PluginLua is empty")
	}

	for _, name := range []string{"observer.lua", "rex-bots.lua"} {
		data, err := fs.ReadFile(FS, name)
		if err != nil {
			t.Fatalf("read embedded %s: %v", name, err)
		}
		if len(data) == 0 {
			t.Fatalf("embedded %s is empty", name)
		}
	}

	// rex-bots.lua must stay concise (<= 200 lines) while supporting setup({ bin = ... }).
	lines := strings.Split(strings.TrimSuffix(PluginLua, "\n"), "\n")
	if len(lines) > 200 {
		t.Fatalf("rex-bots.lua has %d lines; must be <= 200", len(lines))
	}

	// rex-bots.lua must route host actions exclusively via rex.exec.session,
	// never direct local disk/socket reads or local rex.exec.
	if !strings.Contains(PluginLua, "rex.exec.session") {
		t.Fatal("rex-bots.lua must use rex.exec.session for Rex Remote compatibility")
	}
	forbidden := []string{
		"io.open",
		"io.popen",
		"os.execute",
		"rex.exec(",
		"rex.exec{",
		"rex.exec.start",
		"daemon.sock",
		"on_completion = false",
	}
	for _, pat := range forbidden {
		if strings.Contains(PluginLua, pat) {
			t.Fatalf("rex-bots.lua must not contain forbidden local-access pattern %q", pat)
		}
	}

	requiredPluginSymbols := []string{
		"rex_bots_inbox",
		"rex_bots_goto",
		"rex_bots_toggle_board",
		"rex.ui.pick",
		"session.select",
		"M.setup",
		"opts.bin",
		"ctx.server",
		"host_argv",
		"session_has_workspace",
		"rex-bots-chief",
	}
	for _, sym := range requiredPluginSymbols {
		if !strings.Contains(PluginLua, sym) {
			t.Fatalf("rex-bots.lua missing required symbol %q", sym)
		}
	}

	// observer.lua must subscribe to required events and exclude noisy terminal events.
	requiredEvents := []string{
		`terminal.program_status_changed`,
		`terminal.program_status_removed`,
		`session_view_changed`,
		`session_created`,
		`session_destroyed`,
		`client_joined`,
		`client_left`,
		`session.list_blocks`,
		`non_empty_list`,
	}
	for _, ev := range requiredEvents {
		if !strings.Contains(ObserverLua, ev) {
			t.Fatalf("observer.lua missing required event/API %q", ev)
		}
	}

	noisySubscriptions := []string{
		`rex.on("terminal.title_changed"`,
		`rex.on("terminal.size_changed"`,
		`rex.on("terminal.pwd_changed"`,
		`rex.on("terminal.ports_changed"`,
		`rex.on("terminal.progress_report"`,
		`rex.on("block_event"`,
	}
	for _, pat := range noisySubscriptions {
		if strings.Contains(ObserverLua, pat) {
			t.Fatalf("observer.lua must not subscribe to high-frequency noisy event %q", pat)
		}
	}
}

func TestPluginLuaSetupAndRemoteFallbackInRexVM(t *testing.T) {
	rexBin, err := exec.LookPath("rex")
	if err != nil {
		t.Skip("rex CLI not installed; skipping live Lua VM check")
	}

	// Test harness script runs inside Rex's real Lua 5.1+ VM without touching
	// any real sessions or user config files (replaces global rex table in a
	// sandboxed environment for unit-testing dofile(...).setup(...) and actions).
	harness := `
local ok_obs, err_obs = loadfile("observer.lua")
assert(ok_obs, "observer.lua syntax error: " .. tostring(err_obs))

local fn, err_plug = loadfile("rex-bots.lua")
assert(fn, "rex-bots.lua syntax error: " .. tostring(err_plug))

local recorded_actions = {}
local recorded_binds = {}
local exec_calls = {}
local layer_opts = {}
local bots_blocks = {}

local stub_rex = {
  action = function(spec) recorded_actions[spec.name] = spec end,
  bind = function(k, a) recorded_binds[k] = a end,
  log = function() end,
  json = {
    decode = function(s) return rex.json.decode(s) end,
    encode = function(v) return rex.json.encode(v) end,
  },
  layout = {
    block = function(t) return { block = t } end,
  },
  call = function(method)
    if method == "session.list" then
      return { sessions = { { session_id = "session:bots", label = "bots" } } }
    end
    if method == "session.list_blocks" then
      return { blocks = bots_blocks }
    end
    if method == "client.perform" then return { performed_by = "c1" } end
    return {}
  end,
  session = {
    view = function()
      return {
        label = "work",
        active_window_id = "w1",
        windows = { { window_id = "w1", layers = {} } },
      }
    end,
    new_layer = function(arg)
      layer_opts[#layer_opts + 1] = arg.layout.block.options
      return { layer_id = "l1" }
    end,
    set_layer_state = function() return { revision = 2 } end,
  },
  ui = {
    pick = function() return nil end,
    input = function() return nil end,
  },
  exec = {
    session = function(argv)
      exec_calls[#exec_calls + 1] = argv
      return { ok = true, code = 0, output = '{"items":[]}' }
    end,
  },
}

local env = setmetatable({ rex = stub_rex }, { __index = _G })
setfenv(fn, env)
local mod = fn()
assert(type(mod) == "table" and type(mod.setup) == "function", "plugin must return table with setup()")

-- 0. setup() with no args or bin-only binds NO keys while registering all 3 Command Palette actions
mod.setup()
assert(recorded_actions["rex_bots_inbox"], "missing rex_bots_inbox after no-arg setup()")
assert(recorded_actions["rex_bots_goto"], "missing rex_bots_goto after no-arg setup()")
assert(recorded_actions["rex_bots_toggle_board"], "missing rex_bots_toggle_board after no-arg setup()")
assert(next(recorded_binds) == nil, "no-arg setup() must not bind any keys")

mod.setup({ bin = { "/opt/bin/rex-bots" } })
assert(next(recorded_binds) == nil, "bin-only setup() must not bind any keys")

-- 1. setup with array bin + opt-in keys (matches dofile(...).setup({ bin = { "/opt/bin/rex-bots" }, ... }))
mod.setup({
  bin = { "/opt/bin/rex-bots" },
  inbox_key = "alt+cmd+b",
  goto_key = "alt+cmd+g",
  toggle_key = "alt+cmd+u",
})
assert(recorded_actions["rex_bots_inbox"], "missing rex_bots_inbox")
assert(recorded_actions["rex_bots_goto"], "missing rex_bots_goto")
assert(recorded_actions["rex_bots_toggle_board"], "missing rex_bots_toggle_board")
assert(recorded_binds["alt+cmd+b"] == "rex_bots_inbox", "missing inbox_key bind")
assert(recorded_binds["alt+cmd+g"] == "rex_bots_goto", "missing goto_key bind")
assert(recorded_binds["alt+cmd+u"] == "rex_bots_toggle_board", "missing toggle_key bind")

-- 2. Local invocation (ctx.server == nil) uses opts.bin and omits exit.on_completion=false
recorded_actions["rex_bots_inbox"].run({ session_id = "s1" })
assert(exec_calls[1][1] == "/opt/bin/rex-bots" and exec_calls[1][2] == "inbox" and exec_calls[1][3] == "--json",
  "local inbox must use opts.bin")

recorded_actions["rex_bots_toggle_board"].run({ session_id = "s1" })
assert(layer_opts[1].command[1] == "/opt/bin/rex-bots" and layer_opts[1].command[2] == "ui",
  "local toggle_board must use opts.bin")
assert(layer_opts[1].exit == nil, "toggle_board must not set exit.on_completion=false")

-- 3. Remote invocation (ctx.server ~= nil) falls back to host PATH "rex-bots"
recorded_actions["rex_bots_inbox"].run({ session_id = "s1", server = "remote-host" })
assert(exec_calls[2][1] == "rex-bots" and exec_calls[2][2] == "inbox" and exec_calls[2][3] == "--json",
  "remote inbox must fall back to rex-bots")

recorded_actions["rex_bots_toggle_board"].run({ session_id = "s1", server = "remote-host" })
assert(layer_opts[2].command[1] == "rex-bots" and layer_opts[2].command[2] == "ui",
  "remote toggle_board must fall back to rex-bots")

-- 4. goto_bots when bots session has only board (missing chief) still calls "up --json"
bots_blocks = { { block_id = "b2", label = "rex-bots-board", placement = "placed" } }
recorded_actions["rex_bots_goto"].run({ session_id = "s1", client_id = "c1" })
assert(exec_calls[3][1] == "/opt/bin/rex-bots" and exec_calls[3][2] == "up" and exec_calls[3][3] == "--json",
  "goto_bots missing chief must run up --json")

-- 5. goto_bots when bots session has only chief (missing board) still calls "up --json"
bots_blocks = { { block_id = "c2", label = "rex-bots-chief", placement = "placed" } }
recorded_actions["rex_bots_goto"].run({ session_id = "s1", client_id = "c1" })
assert(exec_calls[4][1] == "/opt/bin/rex-bots" and exec_calls[4][2] == "up" and exec_calls[4][3] == "--json",
  "goto_bots missing board must run up --json")

-- 6. goto_bots fast-path when bots session has BOTH placed board and chief does NOT call up
local before_fast = #exec_calls
bots_blocks = {
  { block_id = "b2", label = "rex-bots-board", placement = "placed" },
  { block_id = "c2", label = "rex-bots-chief", placement = "placed" },
}
recorded_actions["rex_bots_goto"].run({ session_id = "s1", client_id = "c1" })
assert(#exec_calls == before_fast, "goto_bots with both board & chief must fast-path without calling up")

-- 7. goto_bots remotely without complete workspace uses host PATH "rex-bots up --json"
bots_blocks = { { block_id = "b2", label = "rex-bots-board", placement = "placed" } }
recorded_actions["rex_bots_goto"].run({ session_id = "s1", client_id = "c1", server = "remote-host" })
assert(exec_calls[5][1] == "rex-bots" and exec_calls[5][2] == "up" and exec_calls[5][3] == "--json",
  "remote goto_bots missing chief must run host rex-bots up --json")

-- 8. setup with string bin also works
mod.setup({ bin = "/usr/local/bin/rex-bots" })
recorded_actions["rex_bots_inbox"].run({ session_id = "s1" })
assert(exec_calls[6][1] == "/usr/local/bin/rex-bots", "string opts.bin must work locally")

print("LUA_VM_SETUP_OK")
`

	cmd := exec.Command(rexBin, "--autostart=false", "do", "-e", harness)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		// If local Rex server is not running, fall back to skip rather than false failure,
		// unless it's a real Lua assertion/syntax error.
		combined := stdout.String() + stderr.String()
		if strings.Contains(combined, "connect") || strings.Contains(combined, "not running") {
			t.Skipf("rex server unavailable for live Lua VM check: %v (%s)", err, strings.TrimSpace(combined))
		}
		t.Fatalf("rex Lua VM test failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "LUA_VM_SETUP_OK") {
		t.Fatalf("expected LUA_VM_SETUP_OK marker, got stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}
