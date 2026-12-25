-- observer.lua — Single-connection Rex event observer for rex-botsd.
-- Run via: rex --autostart=false do --all -
-- Emits versioned NDJSON (v = 1) to stdout. Filters out high-frequency noise
-- and reconciles session blocks via session.list_blocks on session_view_changed
-- to avoid Rex's 1-minute undo_close delay on block_closed.

local SCHEMA_VERSION = 1
local TERMINAL_CREATOR = "com.superlogical.terminal"

local known_blocks = {} -- [session_id] = { [block_id] = block_summary }
local last_revision = {} -- [session_id] = integer
local attached_sessions = {} -- [session_id] = true

local function ensure_attached(session_id)
  if not session_id or attached_sessions[session_id] then
    return true
  end
  local ok, err = rex.session.attach{ session_id = session_id }
  if not ok then
    return false, err
  end
  attached_sessions[session_id] = true
  return true
end

local function non_empty_list(t)
  if t == nil or #t == 0 then
    return nil
  end
  return t
end

local function emit(payload)
  payload.v = SCHEMA_VERSION
  if payload.ts == nil then
    payload.ts = os.time()
  end
  local encoded, err = rex.json.encode(payload)
  if not encoded then
    local fallback = rex.json.encode({
      v = SCHEMA_VERSION,
      event = "observer_error",
      op = "json.encode",
      error = tostring(err),
      ts = os.time(),
    })
    if fallback then
      io.stdout:write(fallback .. "\n")
      io.stdout:flush()
    end
    return
  end
  io.stdout:write(encoded .. "\n")
  io.stdout:flush()
end

local function emit_error(op, err, session_id)
  emit({
    event = "observer_error",
    op = op,
    session_id = session_id,
    error = tostring(err),
  })
end

local function summarize_block(b)
  return {
    block_id = b.block_id,
    label = b.label or "",
    creator_name = b.creator_name or "",
    flavor = b.flavor or "",
    placement = b.placement or "detached",
    window_id = b.window_id,
    layer_id = b.layer_id,
    owner = b.owner,
  }
end

local function fetch_blocks(session_id)
  local ok, aerr = ensure_attached(session_id)
  if not ok then
    emit_error("session.attach", aerr, session_id)
    return nil
  end
  local res, err = rex.call("session.list_blocks", { session_id = session_id })
  if not res then
    emit_error("session.list_blocks", err, session_id)
    return nil
  end
  local map = {}
  local list = {}
  local placed_ids = {}
  for _, b in ipairs(res.blocks or {}) do
    if b.block_id then
      local s = summarize_block(b)
      map[b.block_id] = s
      list[#list + 1] = s
      if s.placement == "placed" then
        placed_ids[#placed_ids + 1] = b.block_id
      end
    end
  end
  return map, list, placed_ids
end

local function fetch_block_status(session_id, block_id)
  local res, err = rex.call(TERMINAL_CREATOR .. ".program_status", {
    session_id = session_id,
    block_id = block_id,
    args = {},
  })
  if not res then
    return nil, err
  end
  return res.records or {}
end

local function reconcile_session(session_id, revision, client_id)
  if not session_id then
    return
  end
  if revision ~= nil and last_revision[session_id] ~= nil and revision <= last_revision[session_id] then
    return
  end
  if revision ~= nil then
    last_revision[session_id] = revision
  end

  local next_map, _, placed_ids = fetch_blocks(session_id)
  if not next_map then
    return
  end

  local prev_map = known_blocks[session_id] or {}
  local added = {}
  local removed = {}
  local detached = {}

  for bid, blk in pairs(next_map) do
    local old = prev_map[bid]
    if not old then
      added[#added + 1] = blk
    elseif old.placement ~= "placed" and blk.placement == "placed" then
      added[#added + 1] = blk
    elseif old.placement == "placed" and blk.placement ~= "placed" then
      -- Rex moves closed panes to detached during the 1-minute undo_close window.
      detached[#detached + 1] = bid
    end
  end

  for bid, _ in pairs(prev_map) do
    if not next_map[bid] then
      removed[#removed + 1] = bid
    end
  end

  known_blocks[session_id] = next_map

  emit({
    event = "session_reconciled",
    session_id = session_id,
    revision = revision,
    client_id = client_id,
    added = non_empty_list(added),
    removed = non_empty_list(removed),
    detached = non_empty_list(detached),
    placed_block_ids = placed_ids,
  })
end

local function emit_bootstrap_snapshot()
  local sessions_res, s_err = rex.call("session.list", {})
  if not sessions_res then
    emit_error("session.list", s_err)
    sessions_res = { sessions = {} }
  end

  local clients_res, c_err = rex.call("client.list", {})
  if not clients_res then
    emit_error("client.list", c_err)
    clients_res = { clients = {} }
  end

  local sessions = {}
  local blocks_by_session = {}
  local statuses = {}

  for _, s in ipairs(sessions_res.sessions or {}) do
    local sid = s.session_id
    if sid then
      sessions[#sessions + 1] = {
        session_id = sid,
        label = s.label or "",
      }
      local bmap, blist = fetch_blocks(sid)
      if bmap then
        known_blocks[sid] = bmap
        blocks_by_session[sid] = blist
        for _, blk in ipairs(blist) do
          if blk.placement == "placed" and blk.creator_name == TERMINAL_CREATOR then
            local recs = fetch_block_status(sid, blk.block_id)
            if recs and #recs > 0 then
              statuses[blk.block_id] = recs
            end
          end
        end
      end
    end
  end

  emit({
    event = "snapshot",
    sessions = non_empty_list(sessions),
    blocks = blocks_by_session,
    statuses = statuses,
    clients = non_empty_list(clients_res.clients),
  })
end

-- Subscribe only to low-frequency, high-signal events (filter out terminal
-- title/size/pwd/ports/progress/selection noise).
rex.on("terminal.program_status_changed", function(ctx, ev)
  emit({
    event = "program_status_changed",
    session_id = ev.session_id or ctx.session_id,
    block_id = ev.block_id or ctx.block_id,
    id = ev.id or "",
    record = ev.record,
    reason = ev.reason or "",
  })
end)

rex.on("terminal.program_status_removed", function(ctx, ev)
  emit({
    event = "program_status_removed",
    session_id = ev.session_id or ctx.session_id,
    block_id = ev.block_id or ctx.block_id,
    ids = non_empty_list(ev.ids),
    reason = ev.reason or "",
  })
end)

rex.on("session_view_changed", function(ctx, ev)
  local sid = ev.session_id or ctx.session_id
  reconcile_session(sid, ev.revision, ctx.client_id)
end)

rex.on("active_window_changed", function(ctx, ev)
  emit({
    event = "active_window_changed",
    session_id = ev.session_id or ctx.session_id,
    window_id = ev.window_id,
    client_id = ctx.client_id,
  })
end)

rex.on("session_created", function(_, ev)
  local sess = ev.session or {}
  local sid = sess.session_id or ev.session_id
  local bmap, blist = nil, {}
  if sid then
    bmap, blist = fetch_blocks(sid)
    if bmap then
      known_blocks[sid] = bmap
    end
  end
  emit({
    event = "session_created",
    session_id = sid,
    label = sess.label or "",
    blocks = non_empty_list(blist),
  })
end)

rex.on("session_destroyed", function(_, ev)
  local sid = ev.session_id
  if sid then
    known_blocks[sid] = nil
    last_revision[sid] = nil
    attached_sessions[sid] = nil
  end
  emit({
    event = "session_destroyed",
    session_id = sid,
  })
end)

rex.on("client_joined", function(_, ev)
  emit({
    event = "client_joined",
    client = ev.client,
  })
end)

rex.on("client_changed", function(_, ev)
  emit({
    event = "client_changed",
    client = ev.client,
  })
end)

rex.on("client_left", function(_, ev)
  emit({
    event = "client_left",
    client_id = ev.client_id,
  })
end)

-- Emit initial full state so the daemon starts synchronized without polling.
emit_bootstrap_snapshot()
