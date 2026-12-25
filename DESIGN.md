# `rex-bots` Phase 0 详细架构与接口契约设计（`DESIGN.md`）

> **设计基线**：基于 [FEASIBILITY_REPORT.md](./FEASIBILITY_REPORT.md) 已拍板决策与 [SPIKE_ACP_REPORT.md](./SPIKE_ACP_REPORT.md) 实测 Wire 协议。
> **核心约束**：纯本地闭环（Mac mini 常驻 + MacBook/iOS Rex Remote 无缝接管）、Go 单二进制、深度只做 `agy 1.6.2`、L2 混合定制 TUI（预留 Unix Socket 契约平滑演进 L3）、严守零污染用户全局配置与默认安全护栏。

---

## 1. 系统边界、目录布局与数据路径

### 1.1 代码仓布局（`<repo>`）
```text
rex-bots/
├── go.mod / go.sum               # Go 1.27+, modernc.org/sqlite, charmbracelet/bubbletea+lipgloss
├── cmd/rex-bots/
│   └── main.go                   # 单二进制多子命令入口：daemon / ui / chief / chief-ctl / inbox / decide / step-in / init
├── internal/
│   ├── store/                    # SQLite 单一真源、schema 迁移、乐观锁与事务仓库
│   ├── harness/                  # HarnessAdapter 接口定义（Phase 2 扩展 claude/codex 的稳定边界）
│   │   └── agyacp/               # agy 1.6.2 ACP stdio JSON-RPC 客户端（json.RawMessage ID、保活、usage、permission 回调）
│   ├── worktree/                 # Git worktree 生命周期、APFS clone-copy、局部 .agents/hooks.json + .git/info/exclude 注入
│   ├── guard/                    # 确定性安全护栏：命令/路径拦截规则、fenceQuotedText 不可信围栏、PTY 原子投递守卫
│   ├── orchestrator/             # 核心状态机：Spaces / working_state / Items / Dispatch 并发槽位(≤4) / 独立核验硬锁 / Attention 路由
│   ├── rexbridge/                # 单常驻 rex do --all Lua Observer、session 布局管理、OSC 7501 状态发射、leaf 拉起
│   ├── ipc/                      # 本地 Unix Socket JSON-RPC 2.0 + NDJSON 实时事件订阅（L2 与未来 L3 共用同一契约）
│   └── tui/                      # L2 Bubble Tea 自定义看板 TUI（Spaces / Workers / Needs You / Attention 仪表盘）
├── assets/
│   ├── chief/                    # 渲染到 chief-home 的 GEMINI.md / SOUL.md / hooks.json 模板
│   ├── worker/                   # 注入到 worker worktree 的局部 PreToolUse 护栏脚本模板
│   └── rex/
│       ├── observer.lua          # 内嵌单连接 Rex 事件监听 + reconcile 脚本
│       └── rex-bots.lua          # 超薄 Rex 插件模板（rex.exec.session 透传 + rex.ui.pick 收件箱，由用户按需引入 init.lua）
└── test/e2e/                     # 真实端到端验收测试（临时 git 仓 + 真实 agy acp + 真实 SQLite）
```

### 1.2 运行时数据目录（不侵入用户其他配置）
```text
~/.local/share/rex-bots/          # 可由 REX_BOTS_HOME 覆盖（测试与多实例完全隔离）
├── state.sqlite                  # 单一结构化真源（WAL 模式）
├── config.json                   # 可选运行时配置（权限 0600；含默认关闭的 imessage 等开关）
├── daemon.sock                   # 本地 Unix Socket（权限 0600，路径长度 < 90B 防 103B 上限）
├── daemon.pid
├── SOUL.md                       # Chief 行为原则与个人偏好（人类可编辑）
├── MEMORY.md                     # 索引型长期记忆（Phase 1 接夜间 reply-only 整理）
├── forgotten.md                  # 用户删除墓碑
├── chief-home/                   # Chief 专属工作目录（含隔离 git init，防 agy 向上越界发现配置）
│   ├── GEMINI.md                 # 自动生成：绑定 SOUL.md + chief-ctl 契约 + 禁止直改业务代码铁律
│   └── .agents/hooks.json        # 硬护栏：自动放行 `rex-bots chief-ctl`，禁止 Chief 直接改写业务仓
├── spaces/
│   └── <slug>-<uuid8>/
│       └── context.md            # 单事项共享简报（仅 Chief 可写、Worker 只读，带 revision 乐观锁）
└── worktrees/
    └── <repo-slug>/<dispatch-id>/  # 隔离代码 worktree（退出/归档自动 git worktree remove）
```

---

## 2. 单一真源：SQLite Schema（`state.sqlite`）

所有核心状态均以 SQLite 事务提交为准，杜绝内存态与磁盘态漂移；关键变更表均带乐观锁或幂等键：

```sql
-- 1. 事项/工作线空间 (借鉴 Bunny /space)
CREATE TABLE spaces (
  id                TEXT PRIMARY KEY,              -- uuid
  slug              TEXT NOT NULL UNIQUE,          -- e.g. "auth-refactor"
  name              TEXT NOT NULL,
  objective         TEXT NOT NULL DEFAULT '',
  repo_paths_json   TEXT NOT NULL DEFAULT '[]',    -- 绑定的本机 git 仓库绝对路径列表
  context_path      TEXT NOT NULL,                 -- spaces/<slug>-<id8>/context.md
  context_revision  INTEGER NOT NULL DEFAULT 1,    -- 乐观锁防覆盖人工编辑
  status            TEXT NOT NULL DEFAULT 'active',-- active | archived
  created_at        TEXT NOT NULL,
  updated_at        TEXT NOT NULL
);

-- 2. Chief 总账本：短期约束 / 纠偏 / 未决问题 (借鉴 Bunny working_state，永不物理删除)
CREATE TABLE working_state (
  id                TEXT PRIMARY KEY,
  scope             TEXT NOT NULL DEFAULT 'global',-- 'global' 或 'space:<space_id>'
  kind              TEXT NOT NULL,                 -- correction | constraint | open_question | context_gap
  content           TEXT NOT NULL,
  status            TEXT NOT NULL DEFAULT 'active',-- active | superseded | done
  supersedes_id     TEXT,
  author            TEXT NOT NULL DEFAULT 'chief', -- chief | user | system
  expires_at        TEXT,
  created_at        TEXT NOT NULL,
  updated_at        TEXT NOT NULL
);
CREATE INDEX idx_ws_scope_status ON working_state(scope, status);

-- 3. 业务级事项与 Needs You 队列 (借鉴 Orca bot-items)
CREATE TABLE items (
  id                TEXT PRIMARY KEY,
  space_id          TEXT NOT NULL REFERENCES spaces(id),
  title             TEXT NOT NULL,
  status            TEXT NOT NULL,                 -- planned | working | triage | reviewing | needs_you | done | canceled
  needs_you_kind    TEXT,                          -- permission | question | plan_review | code_review | triage_timeout
  summary           TEXT NOT NULL DEFAULT '',      -- 强制 ≤ 300 字符展示摘要
  question          TEXT NOT NULL DEFAULT '',      -- Needs You 具体问题
  options_json      TEXT NOT NULL DEFAULT '[]',    -- [{id, label, kind}]
  detail_path       TEXT NOT NULL DEFAULT '',      -- 完整正文/方案路径（供 leaf 按需打开）
  active_dispatch_id TEXT,
  review_locked     INTEGER NOT NULL DEFAULT 0,    -- 1 = 等待独立核验认领，硬拒绝结案
  seen_acted        INTEGER NOT NULL DEFAULT 0,    -- Seen = 已行动 (ADR-0011)
  snoozed_until     TEXT,
  version           INTEGER NOT NULL DEFAULT 1,
  created_at        TEXT NOT NULL,
  updated_at        TEXT NOT NULL
);
CREATE INDEX idx_items_status ON items(status, updated_at DESC);

-- 4. Item 审计与审批事件流
CREATE TABLE item_events (
  id                INTEGER PRIMARY KEY AUTOINCREMENT,
  item_id           TEXT NOT NULL REFERENCES items(id),
  event_type        TEXT NOT NULL,                 -- created | status_changed | permission_asked | user_decided | verdict_recorded | note
  actor             TEXT NOT NULL,                 -- chief | worker | reviewer | user | system
  payload_json      TEXT NOT NULL DEFAULT '{}',
  created_at        TEXT NOT NULL
);

-- 5. Worker / Reviewer 派发记录 (depth=1)
CREATE TABLE dispatches (
  id                TEXT PRIMARY KEY,              -- dsp_<short>
  item_id           TEXT NOT NULL REFERENCES items(id),
  space_id          TEXT NOT NULL REFERENCES spaces(id),
  role              TEXT NOT NULL,                 -- worker | reviewer | readonly
  review_of_id      TEXT REFERENCES dispatches(id),-- 非空表示独立核验会话
  harness           TEXT NOT NULL DEFAULT 'agy',   -- Phase 0 固定 'agy'
  model             TEXT NOT NULL,                 -- e.g. 'gemini-4-carbon'
  thought_level     TEXT NOT NULL,                 -- low | medium | high | xhigh
  mode              TEXT NOT NULL,                 -- default | accept-edits | auto | plan
  conversation_id   TEXT,                          -- agy UUID（ACP 与交互式 agy 共用）
  repo_path         TEXT NOT NULL DEFAULT '',
  worktree_path     TEXT NOT NULL DEFAULT '',      -- 空表示只读无 worktree
  branch_name       TEXT NOT NULL DEFAULT '',
  base_ref          TEXT NOT NULL DEFAULT '',
  state             TEXT NOT NULL,                 -- queued | running | blocked_perm | handed_to_human | done | failed | canceled
  rex_block_id      TEXT NOT NULL DEFAULT '',      -- Step in 打开的 Rex block（如有）
  goal              TEXT NOT NULL,
  done_when         TEXT NOT NULL,
  final_summary     TEXT NOT NULL DEFAULT '',      -- >4k tok 截断为首800+尾800，原文落盘
  final_report_path TEXT NOT NULL DEFAULT '',
  verdict           TEXT,                          -- pass | rework | blocked（仅 reviewer）
  triage_attempts   INTEGER NOT NULL DEFAULT 0,
  created_at        TEXT NOT NULL,
  updated_at        TEXT NOT NULL
);
CREATE INDEX idx_dispatches_state ON dispatches(state);

-- 6. 待决权限请求表（把 ACP session/request_permission 持久化，防界面重启丢失）
CREATE TABLE pending_permissions (
  id                TEXT PRIMARY KEY,
  dispatch_id       TEXT NOT NULL REFERENCES dispatches(id),
  item_id           TEXT NOT NULL REFERENCES items(id),
  rpc_request_id    TEXT NOT NULL,                 -- 原始 json.RawMessage 文本（如 `"jetski-acp-front:2"`）
  tool_name         TEXT NOT NULL,
  tool_title        TEXT NOT NULL,
  tool_args_json    TEXT NOT NULL,
  options_json      TEXT NOT NULL,
  auto_review_json  TEXT NOT NULL DEFAULT '{}',
  status            TEXT NOT NULL DEFAULT 'pending',-- pending | resolved | expired
  chosen_option_id  TEXT,
  created_at        TEXT NOT NULL,
  resolved_at       TEXT
);

-- 7. Token 与注意力税指标账本 (Bunny 三层效率量化)
CREATE TABLE turn_metrics (
  id                INTEGER PRIMARY KEY AUTOINCREMENT,
  dispatch_id       TEXT REFERENCES dispatches(id),
  item_id           TEXT REFERENCES items(id),
  role              TEXT NOT NULL,                 -- chief | worker | reviewer
  model             TEXT NOT NULL,
  input_tokens      INTEGER NOT NULL DEFAULT 0,
  cached_tokens     INTEGER NOT NULL DEFAULT 0,
  output_tokens     INTEGER NOT NULL DEFAULT 0,
  thought_tokens    INTEGER NOT NULL DEFAULT 0,
  human_interrupted INTEGER NOT NULL DEFAULT 0,    -- 1 = 触发 L2 Needs You 计入人类打扰数
  boundary_chars    INTEGER NOT NULL DEFAULT 0,    -- 推送给人类阅读的边界字符数
  created_at        TEXT NOT NULL
);
```

---

## 3. 核心组件与接口契约

### 3.1 `HarnessAdapter` 接口（为 Phase 2 多 CLI 留口，Phase 0 实现 `AgyAcpAdapter`）

```go
type SessionSpec struct {
    CWD             string
    Model           string // e.g. "gemini-4-carbon"
    ThoughtLevel    string // "low" | "medium" | "high" | "xhigh"
    Mode            string // "auto" | "accept-edits" | "default" | "plan"
    Sandbox         bool   // Worker 强制 true
    SystemAppend    string // 注入工作线约束(≤500 tok)与任务纪律，零污染仓内文件
    ResumeSessionID string // 非空走 session/resume，空走 session/new
}

type PermissionHandler func(ctx context.Context, req PermissionRequest) (optionID string, err error)
type UpdateHandler     func(ev SessionUpdate)

type HarnessAdapter interface {
    Name() string
    StartSession(ctx context.Context, spec SessionSpec, onPerm PermissionHandler, onUpdate UpdateHandler) (SessionHandle, error)
}

type SessionHandle interface {
    SessionID() string // 即 agy conversationId UUID
    Prompt(ctx context.Context, text string) (TurnResult, error)
    Cancel(ctx context.Context) error
    Close(ctx context.Context) error // 显式 session/close，Step in 前必调
}
```

- **`AgyAcpAdapter` 关键实现细则（基于 Spike 排雷）**：
  - 进程启动：`agy acp --stdio --process-per-session` + `--sandbox`（Worker 必开），附加环境变量 `AGY_CLI_BACKGROUND_TASK_IDLE_NUDGE_SECONDS=31536000`；
  - `session/new` 通过 `_meta.antigravity.systemPrompt.append` 注入 `working_state` 活跃约束（硬截断 ≤500 tokens）+ `context.md` 路径 + 不可信数据围栏提示；
  - 创建后立即调 `session/set_mode` 与两次 `session/set_config_option`（分别设 `model` 与 `thought_level`）；
  - JSON-RPC 请求/响应 `id` 一律使用 `json.RawMessage`；
  - 收到 `session/request_permission` 时：立即写入 `pending_permissions`、将对应 Item 置为 `needs_you (kind=permission)`、经 Unix Socket 推送事件并更新 Rex OSC 7501 状态，**阻塞等待用户在 L2 看板或 `rex.ui.pick` 做出选择**，拿到 `optionId` 后立即回包恢复 Worker。

### 3.2 L2 阶段 Chief 交互与控制闭环（零全局污染、零 MCP Holding Cost）

- **L2 布局**：Mac mini 上常驻名为 **`bots`** 的 Rex Session，主 Tab 左右分屏（或按习惯上下分屏）：
  - **左/上 Pane**：`rex-bots ui`（Go Bubble Tea 自定义 L2 看板：Spaces、活跃 Workers + 实时工具步骤、全局 `Needs You` 队列、今日中断次数与 Token 仪表）；
  - **右/下 Pane**：`rex-bots chief`（自动准备 `~/.local/share/rex-bots/chief-home/` 后 `exec agy --model gemini-4-neon --effort low` 启动原生 `agy` TUI，并自动续接 Chief 固定 `conversationId`）。
- **Chief 专属控制命令（`rex-bots chief-ctl <cmd> --json`）**：
  - `chief-home/GEMINI.md` 声明 Chief 身份与纪律：**禁止直接修改任何业务仓库文件，所有代码改动必须经 `chief-ctl dispatch` 派发隔离 Worktree Worker，交付前必须经 `chief-ctl review` 独立核验**。
  - `chief-home/.agents/hooks.json` 的 `PreToolUse` 硬护栏：
    - `run_command` 匹配 `^rex-bots chief-ctl\b` → 返回 `{"decision":"allow"}`；
    - 写入 `chief-home` 与 `spaces/*/context.md` 之外的路径 → 返回 `{"decision":"deny","reason":"Chief must delegate repo edits to a worktree worker"}`。
  - **全部 8 个控制子命令（极简闭合集）**：
    1. `space create|list|context-write`（带 `expected_revision` 乐观锁）；
    2. `state add|supersede|list`（写 `working_state` 总账本）；
    3. `item create|set-needs-you|close|list`（**若 `review_locked=1`，`close` 直接返回错误拒绝结案！**）；
    4. `dispatch start --item <id> --repo <path> --role worker|readonly --goal ... --done-when ... [--model ...]`（进入 4 并发槽位队列，自动建 worktree + 启动 `AgyAcpAdapter`）；
    5. `dispatch review --of <dispatch_id>`（硬锁原 Item `review_locked=1`，拷贝持久化 goal/done_when/worktree_diff 给独立核验会话，不传原任务过程对话防自证偏见）；
    6. `dispatch claim-verdict --review <dispatch_id>`（解锁并读取 `pass`/`rework` 结论）；
    7. `dispatch rework --id <dispatch_id> --feedback ...`（对同一 worktree/conversation 打回返工，不打扰人）；
    8. `dispatch status|wait [--item <id>]`（读取结构化状态与截断后摘要）。

### 3.3 Worker Worktree 与确定性安全护栏（`internal/worktree` & `internal/guard`）

1. **按需 Worktree 创建（并发硬上限 = 4）**：
   - `role=readonly`：不建 worktree，直接 `--sandbox` + `mode=plan` / 只读 `PreToolUse` 白名单；
   - `role=worker`：在 `~/.local/share/rex-bots/worktrees/<repo>/<dispatch-id>` 执行 `git worktree add -b rexbots/<slug>-<id6> <path> HEAD`；若项目配置共享忽略目录（如 `node_modules`），在 macOS APFS 上优先 `cp -cR` 零空间秒拷。
2. **局部 `PreToolUse` 护栏零污染注入**：
   - 在 worktree 根目录生成 `.agents/hooks.json` 与 `.agents/rexbots-guard.sh`，同时将 `.agents/hooks.json` 与 `.agents/rexbots-guard.sh` 写入该 worktree 的 git exclude（`git rev-parse --git-path info/exclude`），**绝不出现在 `git status` 或 diff 中**，且拒绝覆盖仓库已 tracked 的 `.agents/hooks.json`（若存在则做非破坏式临时包装或提醒）。
   - **硬拦截清单**（匹配即返回 `{"decision":"force_ask","reason":"..."}` → 升级为 ACP `session/request_permission` → 进入 L2 `Needs You`）：
     - 不可逆 Git/远端写：`git push`、`git merge`、`git rebase`、`git reset --hard`、`git clean -fd`、`gh pr merge`、`gh issue/pr comment`；
     - 敏感路径访问：`~/.ssh`、`~/.aws`、`~/.gnupg`、`~/.config/rex`、`~/.gemini`、`~/.local/share/rex-bots`；
     - 破坏性系统命令：`rm -rf /`、`sudo`、`chmod/chown` 越界、非白名单外网 POST/PUT。
3. **不可信文本围栏**：借鉴 Orca `fenceQuotedText()`，动态计算文本中最长连续 `>` 加 1 生成防闭合标签包裹外部数据。

### 3.4 本地 Unix Socket IPC 契约（L2 → L3 平滑演进基石）

传输层：`~/.local/share/rex-bots/daemon.sock`，NDJSON 行分隔 JSON-RPC 2.0（支持请求/响应与服务端推送通知）：

| 方向 | 方法 | 用途 | L2 / L3 |
| :--- | :--- | :--- | :---: |
| Client → Daemon | `snapshot.get` | 拉取 Spaces、Items、Dispatches、PendingPermissions、今日 Attention/Token 指标全量快照 | L2 & L3 |
| Client → Daemon | `events.subscribe` | 订阅实时变更流（`item.updated`、`dispatch.updated`、`permission.requested`、`metrics.updated`） | L2 & L3 |
| Client → Daemon | `item.decide` | 批复 `Needs You`（`approve` / `deny` / 选中 `optionId` / 文本回复 / `snooze` / `dismiss`），自动标记 `seen_acted=1` | L2 & L3 |
| Client → Daemon | `dispatch.step_in` | 1) ACP `session/close` 释放会话；2) 标记 `handed_to_human`；3) 返回 `{conversationId, worktreePath}` 并由 RexBridge 在 `bots` Session 打开/聚焦 `agy --conversation <id>` | L2 & L3 |
| Client → Daemon | `dispatch.hand_back` | 人工接管完毕后交回 Daemon，恢复受管状态并同步最新 diff/摘要 | L2 & L3 |
| Client → Daemon | `dispatch.open_leaf` | 在 `bots` Session 旁拉起 `leaf review --branch`（或 `leaf plan <path>`）并在 verdict 返回后自动回写 `item_events` | L2 & L3 |
| Client → Daemon | `chief.prompt` / `chief.stream` | *(Phase 2 L3 预留)* 直接向 ACP Chief 发消息并订阅 `agent_message_chunk` / `tool_call` 流式帧 | **L3 预留** |

### 3.5 `RexBridge` 与 Rex Remote 零配置兼容契约

1. **单常驻 Lua Observer**：Daemon 启动一个子进程 `rex --autostart=false do --all -` 跑内嵌 `observer.lua`，持续推送版本化 NDJSON（过滤噪声事件；在 `session_view_changed` 时对比 `session.list_blocks` 做 reconcile，绕开 Rex 1 分钟 `undo_close` 延迟坑）。
2. **OSC 7501 状态投射**：`rex-bots ui` 在 `bots` Session 内运行时，通过输出 **OSC 7501 子记录**向 Rex Server 广播聚合态：
   - 无 L2 待办但有 Worker 运行：`state=working:app=rex-bots:id=workers:msg=<N running>`；
   - 有任意 L2 `Needs You`：`state=blocked:kind=permission|question:app=rex-bots:id=needs-you:msg=<首个待办标题 + 总数>`；
   - 全部清空：`state=idle:app=rex-bots`。
   - **效果**：Mac mini、MacBook、iPhone 的 Rex 侧边栏与 Tab 栏自动亮起原生状态图标，无需任何客户端插件即可感知！
3. **跨 Mac / iOS 的超薄 Lua 插件（`assets/rex/rex-bots.lua`，≤200 行）**：
   - `setup()` 默认**仅注册 3 个 Command Palette 动作，不绑定任何全局快捷键**；仅在显式传入 `inbox_key` / `goto_key` / `toggle_key`（或运行 `rex-bots rex install --with-keys`，对应 `alt+cmd+b` / `alt+cmd+g` / `alt+cmd+u`）时才调用 `rex.bind`。
   - 提供 `rex_bots_inbox`：调用 **`rex.exec.session({ "rex-bots", "inbox", "--json" })`**（确保无论在 Mac mini 还是 MacBook Remote，命令始终跑在宿主机 Mac mini！）→ 喂给原生 `rex.ui.pick` → 选中后根据动作调 `rex.exec.session({ "rex-bots", "decide" / "step-in" / "review", ... })`。
   - 提供 `rex_bots_goto` 与 `rex_bots_toggle_board`：一键切到 Mac mini 的 `bots` Session（多客户端连接时按 `rexboard` PR #184 策略遍历处理 `AMBIGUOUS_CLIENT`）或呼出/隐藏悬浮 `rex-bots ui` 看板。

### 3.6 可选 macOS iMessage 注意力通道（`internal/imessage`，默认关闭）

- **默认关闭与零侵入边界**：`config.json` 中 `imessage.enabled` 默认为 `false`、`self_handle` 默认为空。未显式开启时，守护进程绝不打开 `~/Library/Messages/chat.db`，也绝不调用 `Messages.app` / `osascript`。
- **读取范围与系统权限**：仅在 macOS 且显式启用后，以**只读**模式打开 `~/Library/Messages/chat.db`（支持通过 `chat_db_path` 覆盖，宿主机进程需具备 macOS **Full Disk Access** 权限），并且所有查询严格按配置好的 `self_handle` 自聊会话（Self-chat）过滤，绝不读取与其他联系人的聊天记录。
- **发送机制与防循环**：出站消息经 `Messages.app`（`osascript`）严格仅发往 `self_handle`（非 `self_handle` 收件人 fail-closed 拒绝），统一加 `[rex-bots]` 前缀并通过正文 SHA-256 指纹做回声抑制；仅在桌面空闲超过 `idle_threshold_sec`（默认 `600` 秒）时推送未决 `Needs You`。入站轮询自聊中的短回复与 Tapback（👍 批准 / 👎 拒绝）并跨客户端 dismiss 待发队列。
- **脱敏配置示例**（`~/.local/share/rex-bots/config.json`，模式 `0600`）：

```json
{
  "imessage": {
    "enabled": true,
    "self_handle": "you@example.com",
    "idle_threshold_sec": 600,
    "poll_interval_sec": 3
  }
}
```

- **诊断与验证子命令**：
  - `rex-bots channel status`：只读查看通道启用与健康状态（绝不自动拉起守护进程）；
  - `rex-bots channel doctor`：严格只读检查 `self_handle`、Full Disk Access / `chat.db` 与 `osascript`，不发送任何消息；
  - `rex-bots channel test`：默认 `--dry-run=true` 仅做校验不发真实消息；传入 `--dry-run=false` 才向 `self_handle` 发送测试消息。

---

## 4. L2 Bubble Tea 自定义看板 TUI 布局（`rex-bots ui`）

运行在 Mac mini `bots` Session 主 Tab 左侧（或独立 Tab），支持键盘 vim 键位与鼠标点击，自适应窄屏（iOS / 分屏）与宽屏（Mac）：

```text
┌─ rex-bots · Mac mini ───────────── [Workers 2/4] [Needs You: 1] [Today: 2 ints · 42k tok] ─┐
│ SPACES              │ NEEDS YOU (1) & ACTIVE WORKERS (2)                                    │
│ ▸ * all (3)         │ ───────────────────────────────────────────────────────────────────── │
│   ● auth-refactor   │ [!] PERMISSION · dsp_a1b2 · auth-refactor (12s ago)                   │
│   ○ ci-flaky-fix    │     run_command: git push origin rexbots/auth-a1b2                    │
│                     │     Reason: irreversible remote git write                             │
│                     │     [a] Allow once   [d] Deny   [s] Step in (agy)                     │
│                     │ ───────────────────────────────────────────────────────────────────── │
│                     │ [~] WORKING · dsp_c3d4 · auth-refactor · gemini-4-carbon (high)       │
│                     │     Step: Running go test ./internal/auth/...  (18.4k tok)            │
│                     │ [✓] REVIEWING · dsp_e5f6 · ci-flaky-fix · reviewer (locked)           │
│                     │     Independent verification in progress...                           │
├─────────────────────┴───────────────────────────────────────────────────────────────────────┤
│ [j/k] Move  [a] Allow  [d] Deny  [l] Leaf Review/Plan  [s] Step in  [h] Hand back  [q] Quit │
└─────────────────────────────────────────────────────────────────────────────────────────────┘
```

- **L2 → L3 演进零重写**：未来进入 Phase 2 时，仅在 `internal/tui` 新增一个 Chat Pane 组件，订阅 Unix Socket 上的 `chief.stream` 帧并接入 `agy acp` Chief，即可把右侧 `agy` Pane 吞并进一体化 TUI，底层 `store` / `orchestrator` / `acp` / `worktree` / `guard` 零改动。

---

## 5. Phase 0 渐进实现里程碑（按依赖分层生长）

| 里程碑 | 交付模块 | 可验证自测门禁 |
| :--- | :--- | :--- |
| **M1：底座与 ACP 引擎** | `go.mod`、`internal/store`（SQLite DDL + 事务测试）、`internal/acp`（`AgyAcpAdapter` 含 `json.RawMessage` ID、model/thought/mode 设置、permission 回调、`usage` 采集） | 单元测试 + 真实 `agy acp` 集成测试：建会话 → 触发权限拦截 → 程序化 Allow → 读回 `usage` → `session/close` |
| **M2：编排器、Worktree 与安全护栏** | `internal/worktree`（APFS clone + 局部 `.agents/hooks.json` + `.git/info/exclude`）、`internal/guard`、`internal/orchestrator`（并发槽位 ≤4、L1 Triage、独立核验硬锁 `review_locked`）、`internal/ipc` + `chief-ctl` CLI | 端到端无 UI 测试：临时 git 仓下发 2 个并行任务 → 校验 `.git/status` 零污染、越权命令必进 `pending_permissions`、未认领核验时 `item close` 硬报错 |
| **M3：RexBridge、L2 看板与 `leaf` 接管** | `internal/rexbridge`（`observer.lua` + OSC 7501 发射 + `Step in` / `leaf` 拉起）、`internal/tui`（Bubble Tea L2 看板）、`assets/rex/rex-bots.lua`（`rex.exec.session` + `rex.ui.pick`） | 真机启动 `rex-botsd` + `rex-bots ui`：验证看板实时刷新、快捷键审批、`Step in` 拉起 `agy --conversation <id>` 无锁冲突、`leaf review` 联动 |
| **M4：Phase 0 端到端全链路验收** | `test/e2e/` + 验收清单跑通 | 完整通过 `FEASIBILITY_REPORT.md` §5.2 全部 4 条可观测断言（含 MacBook/iOS Rex Remote 实机接管检查） |
