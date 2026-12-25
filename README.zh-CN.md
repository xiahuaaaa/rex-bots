<div align="center">

# rex-bots

**在隔离的 Git Worktree 中并行调度最多 4 个编程 Agent —— 只有在真正需要人类拍板时，才打断你。**

[![English](https://img.shields.io/badge/lang-English-blue.svg)](./README.md)
[![简体中文](https://img.shields.io/badge/lang-%E7%AE%80%E4%BD%93%E4%B8%AD%E6%96%87-red.svg)](./README.zh-CN.md)
[![Go Version](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go&logoColor=white)](./go.mod)
[![Release](https://img.shields.io/github/v/release/xiahuaaaa/rex-bots?include_prereleases&label=release)](https://github.com/xiahuaaaa/rex-bots/releases)
[![License: MIT](https://img.shields.io/badge/License-MIT-green.svg)](./LICENSE)

[English](./README.md) | [简体中文](./README.zh-CN.md)

</div>

---

<div align="center">

![rex-bots L2 Bubble Tea 看板、Chief 窗格、一键审批与 Step-in 接管演示](./docs/assets/demo.gif)

*[Rex](https://rex.sh) 原生分屏体验：左侧 L2 Bubble Tea 看板 + 右侧 Chief 窗格 —— 一键审批 `Needs You`（`a`）、`leaf` 审查 diff（`l`）、随时 `Step in`（`s`）无缝接管。*

</div>

---

## 为什么选择 `rex-bots`？（传统多窗格 CLI vs. `rex-bots`）

手动开三四个终端窗口同时跑 Agent，最后你往往变成了一个全职“盯盘保姆”。`rex-bots` 将本地优先的 Chief 协调器、Git Worktree 隔离、确定性安全护栏与 L2 [Bubble Tea](https://github.com/charmbracelet/bubbletea) 看板编译进**单个 Go 二进制文件**，原生深度集成 [Rex](https://rex.sh) 与 Rex Remote（Mac & iOS）。

| 对比维度 | 手动多窗格 Agent CLI | `rex-bots` |
| :--- | :--- | :--- |
| **注意力税（Attention Tax）** | 频繁切换终端盯日志，上下文被打碎 | **L0 / L1 / L2 分级路由**：后台静默执行 + OSC 7501 状态徽章 + 统一 `Needs You` 审批队列（摘要强制 ≤ 300 字） |
| **分支与文件冲突** | 多个 Agent 互相覆盖改动、污染 `git status` | **最多 4 路隔离 Git Worktree** + APFS clone-copy 复用忽略目录（如依赖缓存），主仓库始终 100% 干净 |
| **信任与安全护栏** | 容易误执行危险命令，或靠脆弱的全局 Prompt 约束 | **零污染 `PreToolUse` 确定性护栏**：通过 `.git/info/exclude` 局部注入，拦截高危 Git/GH 远端写操作、敏感路径与越权 HTTP |
| **质量门禁** | Agent 自查自评，容易把半成品标成完成 | **`review_locked=1` 独立核验硬锁**：独立 Reviewer 在不看 Worker 对话的前提下审查目标、验收标准与 diff，未通过前硬拒绝关单 |
| **人类无缝接管** | 手动复制上下文、杀进程重开会话 | **一键 `Step in`（`s`）/ `Hand back`（`h`）**：在 Rex 及 Rex Remote 中原地接管交互式会话，改完再交回守护进程 |

---

## 支持的 Agent CLI 矩阵（BYOS — 自带本地订阅）

直接复用你本机已登录的 Agent CLI 订阅，无中间代理绑定，通过可插拔的 `HarnessAdapter` 契约统一调度：

| Agent CLI | 对应工具 | 接入协议 / 传输层 | 安全护栏（`PreToolUse` / 策略） | `Step in` 接管 |
| :--- | :--- | :--- | :--- | :--- |
| `claude` | [Claude Code](https://docs.anthropic.com/en/docs/claude-code) | Stream-JSON / CLI Adapter | 确定性命令与路径拦截策略 | 交互式 CLI 恢复接管 |
| `codex` | [Codex CLI](https://github.com/openai/codex) | Exec JSON / CLI Adapter | 确定性命令与路径拦截策略 | 交互式 CLI 恢复接管 |
| `gemini` | [Gemini CLI](https://github.com/google-gemini/gemini-cli) | ACP / CLI Adapter | `.git/info/exclude` 局部 Hook + 策略 | 交互式 CLI 恢复接管 |
| `opencode` | [OpenCode](https://opencode.ai) | ACP / 本地 Server Adapter | 确定性命令与路径拦截策略 | 交互式 CLI 恢复接管 |
| `agy` | [Antigravity](https://antigravity.google) | 原生 ACP（`--stdio`） | `.git/info/exclude` `PreToolUse` + ACP 权限回调 | 原生 `agy --conversation <id>` |

---

## 两条命令完成安装与启动

### 1. 安装二进制

```bash
# macOS / Linux 使用 Homebrew 安装（推荐）
brew install xiahuaaaa/tap/rex-bots

# 或使用 Go 1.27+ 直接安装
go install github.com/xiahuaaaa/rex-bots/cmd/rex-bots@latest
```

### 2. 注入 Rex 插件并拉起工作区

```bash
rex-bots rex install && rex-bots up
```

随时运行健康自检，确认 Rex 插件、守护进程与本地 Agent CLI 状态：

```bash
rex-bots doctor
```

<details>
<summary><strong>Rex 命令面板动作、可选快捷键与常用生命周期命令</strong></summary>

默认情况下，`rex-bots rex install` **不会绑定任何快捷键**，仅在 Rex 命令面板（Command Palette）注册三个动作（`Rex Bots: Needs You Inbox`、`Rex Bots: Go to bots Session`、`Rex Bots: Toggle Board`）。

如需启用推荐快捷键组合（或通过 `--inbox-key` / `--goto-key` / `--toggle-key` 单独绑定）：

```bash
rex-bots rex install --with-keys
```

- `alt+cmd+b` — 呼出全局 `Needs You` 收件箱（`rex.ui.pick`）
- `alt+cmd+g` — 一键跳转到 `bots` 工作区（左侧 42% L2 看板 / 右侧 58% Chief 窗格）
- `alt+cmd+u` — 呼出/隐藏悬浮 `rex-bots ui` 看板
- `rex-bots status` / `rex-bots down` — 查看守护进程与 Worker 状态，或优雅停止
- `rex-bots rex uninstall` — 无残留卸载托管的 Rex 插件块

</details>

---

## L2 看板快捷键（`rex-bots ui`）

在 `rex-bots ui` 任意位置按 **`?`** 即可呼出实时快捷键帮助浮层（由 `internal/tui/keymap.go` 单一真源动态生成）：

| 快捷键 | 功能 | 快捷键 | 功能 |
| :--- | :--- | :--- | :--- |
| `j` / `k` / `↑` / `↓` | 上下移动选中项 | `a` / `d` | 批准 / 拒绝当前 `Needs You` 审批 |
| `Tab` / `[` `]` | 切换窗格 / 切换 Space 过滤 | `l` | 使用 `leaf` 打开 diff 或方案审查 |
| `s` / `h` | `Step in` 接管 / `Hand back` 交回 | `m` / `p` | 本地 FF 合并 / 推送分支并创建 PR |
| `c` / `r` | 聚焦 Chief 窗格 / 刷新快照 | `?` / `q` | 开关快捷键帮助浮层 / 退出看板 |

---

## 可选 macOS iMessage 通道（默认关闭）

`rex-bots` 内置了一个仅限 macOS 的可选 iMessage 自对话（Self-chat）通道（`internal/imessage`），用于在离开电脑时接收 `Needs You` 提醒并直接回复审批。

- **默认关闭**：除非在 `~/.local/share/rex-bots/config.json` 中显式开启，否则完全不启用。
- **读取范围**：以**只读（read-only）** SQLite 模式访问 `~/Library/Messages/chat.db`（仅 macOS；需授予“完全磁盘访问权限” / Full Disk Access）。查询在 SQL 层严格限定为你配置的 `self_handle` 自对话会话（`chat_identifier = self_handle AND service_name = 'iMessage'`），绝不读取其他联系人的聊天记录。
- **发送方式**：通过本机 `Messages.app`（`osascript` 静态 stdin 脚本 + `argv` 传参）向且仅向 `self_handle` 发送带 `[rex-bots]` 前缀的 `Needs You` 通知并接收你的审批回复，对任何其他收件人默认 fail-closed 拒绝发送。

### 启用与验证

在 `~/.local/share/rex-bots/config.json`（权限 `0600`）中添加 `"imessage"` 配置块，并填入你自己的手机号或 Apple ID 邮箱：

```json
{
  "imessage": {
    "enabled": true,
    "self_handle": "+15550100000"
  }
}
```

*（`self_handle` 也可填写 Apple ID 邮箱，例如 `"you@example.com"`。）*

在发送真实消息前，可使用以下只读 / dry-run 命令安全检查通道状态：

```bash
# 查看通道配置与运行状态（只读，绝不自动拉起守护进程）
rex-bots channel status

# 运行严格只读诊断（检查 self_handle、Full Disk Access / chat.db 与 osascript）
rex-bots channel doctor

# 校验消息格式与就绪状态（默认 --dry-run=true，不会发送真实消息）
rex-bots channel test
```

仅当你希望向自己的 `self_handle` 发送真实连通性测试消息时，再显式传入 `rex-bots channel test --dry-run=false`。

---

## 文档与架构深入

- **架构与接口契约**：[DESIGN.md](./DESIGN.md) — SQLite WAL 单一真源、IPC JSON-RPC 2.0、Worktree 生命周期与 RexBridge 设计
- **分发与发布清单**：[docs/DISTRIBUTION.md](./docs/DISTRIBUTION.md) — Homebrew Tap 配置、`awesome-rex` 与 Rex 插件市场提交流程及 `v0.1.0` 发布检查表
- **终端演示录制脚本**：[docs/demo.tape](./docs/demo.tape) — 基于 [Charmbracelet VHS](https://github.com/charmbracelet/vhs) 生成 `docs/assets/demo.gif`
- **工程调研报告**：[FEASIBILITY_REPORT.md](./FEASIBILITY_REPORT.md) · [SPIKE_ACP_REPORT.md](./SPIKE_ACP_REPORT.md)

---

## 致谢

`rex-bots` 的架构设计汲取了 **Orca Bots**（本地优先、自带订阅的自动化骨架）与 **MiniMax Code · Bunny**（低注意力税调度、`working_state` 总账本与 Space 工作线机制）的核心理念，并将它们融合成一个面向 [Rex](https://rex.sh) 生态的轻量级 Go 单二进制工具。

## 开源协议

[MIT](./LICENSE)
