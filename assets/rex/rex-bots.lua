-- rex-bots.lua — Thin Rex plugin (<=200 lines), 100% Rex Remote compatible.
-- Loaded via: dofile("<dir>/plugins/rex-bots/init.lua").setup({ bin = { "/path/to/rex-bots" }, ... })
-- Never reads local disk/sockets; all host calls route via rex.exec.session.
local M = {}
local BOTS_SESSION, BOARD_LABEL, CHIEF_LABEL = "bots", "rex-bots-board", "rex-bots-chief"
local SHELL_FLAVOR = "com.superlogical.terminal.shell"
local KIND_ICONS = { permission = "terminal", code_review = "code", plan_review = "document" }
local DECIDE_FLAGS = { approve = { "--approve" }, deny = { "--deny" }, snooze = { "--snooze", "30m" }, dismiss = { "--dismiss" } }
local configured_bin, actions_registered = { "rex-bots" }, false
local function trim(s) return (s or ""):gsub("^%s+", ""):gsub("%s+$", "") end

local function normalize_bin(raw)
  if type(raw) == "string" and trim(raw) ~= "" then return { trim(raw) } end
  if type(raw) == "table" and #raw > 0 then
    local out = {}
    for _, p in ipairs(raw) do if type(p) == "string" and p ~= "" then out[#out + 1] = p end end
    if #out > 0 then return out end
  end
  return { "rex-bots" }
end

-- On remote hosts (ctx.server ~= nil), resolve `rex-bots` via host login PATH;
-- locally (ctx == nil or ctx.server == nil), expand opts.bin.
local function host_argv(ctx, ...)
  local base = (ctx and ctx.server ~= nil) and { "rex-bots" } or configured_bin
  local out = {}
  for _, p in ipairs(base) do out[#out + 1] = p end
  for _, p in ipairs({ ... }) do out[#out + 1] = p end
  return out
end

local function exec_host(ctx, timeout, ...)
  local r, err = rex.exec.session(host_argv(ctx, ...), { timeout = timeout or 15 })
  if not r then rex.log("warn", "rex-bots: exec.session failed: " .. tostring(err)); return nil, err end
  if not r.ok then rex.log("warn", "rex-bots: exit " .. tostring(r.code) .. ": " .. trim(r.output)); return nil, trim(r.output) end
  return r.output or "", nil
end

local function decode_json(raw)
  local text = trim(raw)
  if text == "" then return nil, "empty output" end
  local parsed, err = rex.json.decode(text)
  if parsed ~= nil then return parsed, nil end
  local i = text:find("[%[{]")
  if i and i > 1 then return rex.json.decode(text:sub(i)) end
  return nil, err
end

local function find_bots_session()
  local res = rex.call("session.list", {})
  for _, s in ipairs((res and res.sessions) or {}) do if s.label == BOTS_SESSION then return s.session_id end end
end

local function session_has_workspace(ctx, sid)
  local res = rex.call("session.list_blocks", { session_id = sid })
  local attached = false
  if not res and rex.call("session.attach", { session_id = sid }) ~= nil then
    attached = true
    res = rex.call("session.list_blocks", { session_id = sid })
  end
  local has_board, has_chief = false, false
  for _, b in ipairs((res and res.blocks) or {}) do
    if b.placement == nil or b.placement == "placed" then
      if b.label == BOARD_LABEL then has_board = true elseif b.label == CHIEF_LABEL then has_chief = true end
      if has_board and has_chief then break end
    end
  end
  if attached and (not ctx or ctx.session_id ~= sid) then rex.call("session.detach", { session_id = sid }) end
  return has_board and has_chief
end

-- Fast-path direct switch only when `bots` has both placed board & chief panes;
-- otherwise run `rex-bots up --json` on the host to start daemon / restore layout.
local function goto_bots(ctx)
  local sid = find_bots_session()
  if not sid or not session_has_workspace(ctx, sid) then
    exec_host(ctx, 20, "up", "--json")
    sid = find_bots_session()
    if not sid then rex.log("warn", "rex-bots: session 'bots' not found"); return false end
  end
  local tried = {}
  local function try_select(cid)
    if not cid or tried[cid] then return false end
    tried[cid] = true
    return rex.call("client.perform", { client_id = cid, action = "session.select", args = { session_id = sid } }) ~= nil
  end
  if ctx and try_select(ctx.client_id) then return true end
  local cl = rex.call("client.list", { kinds = { "app" } })
  for _, c in ipairs((cl and cl.clients) or {}) do
    if c.connection_state ~= "lost" and try_select(c.client_id) then return true end
  end
  return pcall(function() rex.client.queue("session.select", { session_id = sid }) end)
end

local function build_actions(item)
  local actions = {}
  if type(item.options) == "table" and #item.options > 0 then
    for _, opt in ipairs(item.options) do
      local oid = opt.optionId or opt.id
      if oid then actions[#actions + 1] = { id = "opt:" .. oid, title = opt.label or opt.name or oid, icon = "star" } end
    end
  else
    actions[#actions + 1] = { id = "approve", title = "Allow / Approve", icon = "star" }
    actions[#actions + 1] = { id = "deny", title = "Deny / Reject", icon = "tag" }
  end
  if item.needs_you_kind == "question" then actions[#actions + 1] = { id = "reply", title = "Reply with text…", icon = "document" } end
  if item.active_dispatch_id and item.active_dispatch_id ~= "" then actions[#actions + 1] = { id = "step-in", title = "Step in (open agy)", icon = "terminal" } end
  if item.needs_you_kind == "code_review" or item.needs_you_kind == "plan_review" or (item.detail_path and item.detail_path ~= "") then
    actions[#actions + 1] = { id = "review", title = "Open in leaf review/plan", icon = "code" }
  end
  actions[#actions + 1] = { id = "snooze", title = "Snooze 30m", icon = "clock" }
  actions[#actions + 1] = { id = "dismiss", title = "Dismiss", icon = "tag" }
  return actions
end

local function run_inbox(ctx)
  local raw = exec_host(ctx, 15, "inbox", "--json")
  if not raw then return end
  local data, jerr = decode_json(raw)
  if not data then rex.log("warn", "rex-bots: invalid inbox json: " .. tostring(jerr)); return end

  local pick_items, by_id = {}, {}
  for _, it in ipairs(data.items or data) do
    local id = it.id or it.item_id
    if id then
      by_id[id] = it
      pick_items[#pick_items + 1] = {
        id = id, title = "[" .. (it.needs_you_kind or "needs_you") .. "] " .. (it.title or id),
        subtitle = (it.space_slug or it.space_id or "") .. " — " .. (it.summary or it.question or ""),
        detail = it.active_dispatch_id or "", icon = KIND_ICONS[it.needs_you_kind] or "clock",
      }
    end
  end
  pick_items[#pick_items + 1] = { id = "__goto__", title = "Open rex-bots board", icon = "server" }

  local chosen = rex.ui.pick{ title = "Rex Bots · Needs You", placeholder = "Filter items", items = pick_items }
  if not chosen then return end
  if chosen == "__goto__" then return goto_bots(ctx) end

  local item = by_id[chosen]
  local act = rex.ui.pick{ title = item.title or chosen, items = build_actions(item) }
  if not act then return end

  if act == "step-in" then exec_host(ctx, 15, "step-in", item.active_dispatch_id); goto_bots(ctx)
  elseif act == "review" then
    if item.active_dispatch_id and item.active_dispatch_id ~= "" then exec_host(ctx, 15, "review", item.active_dispatch_id)
    else exec_host(ctx, 15, "review", "--item", chosen) end
  elseif act == "reply" then
    local text = rex.ui.input{ title = "Reply to " .. (item.title or chosen), confirm = "Send reply" }
    if text ~= nil then exec_host(ctx, 15, "decide", chosen, "--reply", text) end
  elseif act:sub(1, 4) == "opt:" then exec_host(ctx, 15, "decide", chosen, "--option", act:sub(5))
  elseif DECIDE_FLAGS[act] then exec_host(ctx, 15, "decide", chosen, table.unpack(DECIDE_FLAGS[act])) end
end

local function toggle_board(ctx, args)
  if args and args.mode == "goto" then return goto_bots(ctx) end
  local view = rex.session.view{}
  if view and view.windows then
    for _, w in ipairs(view.windows) do
      if w.window_id == view.active_window_id then
        for _, layer in ipairs(w.layers or {}) do
          if layer.kind == "floating" then
            for _, b in ipairs(layer.blocks or {}) do
              if b.label == BOARD_LABEL then
                local st = (layer.state == "minimized") and "normal" or "minimized"
                rex.session.set_layer_state{ layer_id = layer.layer_id, state = st, focus = (st == "normal") }
                return
              end
            end
          end
        end
      end
    end
    if view.label ~= BOTS_SESSION then
      local created = rex.session.new_layer{
        bounds = { 0.08, 0.08, 0.84, 0.82 }, focus = true,
        layout = rex.layout.block{ flavor = SHELL_FLAVOR, label = BOARD_LABEL, options = { command = host_argv(ctx, "ui") } },
      }
      if created then return end
    end
  end
  goto_bots(ctx)
end

function M.setup(opts)
  opts = opts or {}
  configured_bin = normalize_bin(opts.bin)
  if not actions_registered then
    actions_registered = true
    rex.action{ name = "rex_bots_inbox", title = "Rex Bots: Needs You Inbox", category = "Rex Bots", run = run_inbox }
    rex.action{ name = "rex_bots_goto", title = "Rex Bots: Go to bots Session", category = "Rex Bots", run = goto_bots }
    rex.action{ name = "rex_bots_toggle_board", title = "Rex Bots: Toggle Board", category = "Rex Bots", args = { mode = "string?" }, run = toggle_board }
  end
  if opts.inbox_key and opts.inbox_key ~= "" then rex.bind(opts.inbox_key, "rex_bots_inbox") end
  if opts.goto_key and opts.goto_key ~= "" then rex.bind(opts.goto_key, "rex_bots_goto") end
  if opts.toggle_key and opts.toggle_key ~= "" then rex.bind(opts.toggle_key, "rex_bots_toggle_board") end
  return M
end

return M
