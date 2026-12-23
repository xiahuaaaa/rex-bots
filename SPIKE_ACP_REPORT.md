# Phase -1 协议与运行时 Spike 实测报告

> **实测日期**：2026-12-23｜**宿主机环境**：macOS arm64 (24.0 GB RAM)、`go1.27.1`、`rex 1.0.2-preview.2`（API rev 37）、`agy 1.6.2`、`leaf 0.22.0`
> **隔离与清理**：全部测试在临时 scratch 目录内运行（零改动 `~/.config/rex` 与 `~/.gemini` 全局配置），测试会话已通过 `ConversationService/DeleteConversation` 删除，临时目录已清除。

---

## 1. 结论总览（Top 1 风险已清零）

| 验证项 | 结果 | 关键一手实测结论 |
| :--- | :---: | :--- |
| **1. `agy acp` 握手与能力声明** | ✅ 通过 | `agy acp --stdio --process-per-session --sandbox` 原生支持 `session/{new,load,resume,close,list,fork}`、`mcpCapabilities.http`、`_meta.antigravity.{systemPrompt.append, autoReview, turnUsage, tier}` |
| **2. 局部 `PreToolUse` → ACP `session/request_permission`** | ✅ 通过 | 工作区 `.agents/hooks.json` 返回 `{"decision":"force_ask"}` 精准触发结构化 `session/request_permission` 回调；宿主回 `selected: "allow"` 后 Worker 立刻恢复执行并正常结束 |
| **3. `agy acp` ↔ `agy` 跨进程互通与 `presence/*.lock`** | ✅ 通过 | ACP 创建的 `sessionId` 直接为标准 `agy` UUID，可被 `ConversationService/GetConversation` 立即读取并落盘 `brain/<sid>`；ACP 持会话期间**不占** `presence/<sid>.lock`，`session/close` 后可被 `session/resume` 或交互式 `agy --conversation <sid>` 无缝接管 |
| **4. 回环 HTTP MCP Server 挂载与鉴权** | ✅ 通过 | `mcpServers: [{type:"http", name, url, headers:[{name,value}]}]` 挂载成功，带每会话 Bearer Token 精准完成握手与 `tools/list` |
| **5. 动态模型 / 思考档位 / 模式切换** | ✅ 通过 | `session/set_mode`（`default`/`accept-edits`/`auto`/`plan`）与 `session/set_config_option`（`model` / `thought_level` / `mode`）实时生效，单靠 `agy 1.6.2` 即可落地强协调者 + 廉价高执行 Worker / 跨模型核验 |
| **6. 单连接 Rex Lua 全服状态快照** | ✅ 通过 | `rex do -e` 单连接遍历全部 5 个 Session 及其 Block `program_status` 耗时仅 **1 ms** |
| **7. 本机 Go 工具链** | ✅ 通过 | `/opt/homebrew/bin/go` (`go1.27.1 darwin/arm64`) 就绪 |

---

## 2. 提前排雷的 5 个协议暗坑（Go 实现必须严格遵守）

1. **JSON-RPC 反向请求 `id` 为字符串而非整数**
   - 实测 `agy acp` 发给宿主的 `session/request_permission` 携带 `"id": "jetski-acp-front:2"`。
   - **硬约束**：Go 端所有 JSON-RPC 编解码必须用 `json.RawMessage` 表示 `id`，原样回传，严禁反序列化为 `int64`。
2. **`agy acp` 连接 HTTP MCP Server 前会先发非标准 `server/discover`**
   - 实测 MCP 请求顺序为：`server/discover` → `initialize` → `notifications/initialized`（HTTP 202）→ `tools/list`。
   - **硬约束**：若后续启用本地 HTTP MCP Server，必须优雅响应 `server/discover`（返回 `{}`），不可因未知 method 报错断开。
3. **工作区局部 `mcp_config.json` 不会被普通 `agy` 自动发现**
   - 核查 `agy-customizations/docs/mcp_servers.md` 证实：普通交互式 `agy` 仅从 `~/.gemini/config/mcp_config.json` 或已启用 plugin 加载 MCP。
   - **架构收益**：L2 阶段 Chief 跑在 `chief-home/` 的原生 `agy` TUI 中时，不依赖改全局 MCP 配置，直接通过 **`GEMINI.md` + `chief-home/.agents/hooks.json` 自动放行 `rex-bots chief-ctl ... --json`** 调本机 Unix Socket，既做到 **0 全局配置侵入**，又做到 **0 MCP Schema 静态持有税**（契合 Bunny 论文 Holding-Cost Paradox）。
4. **`session/set_config_option` 的 `model` 值不含思考档位后缀**
   - 实测 `models.availableModels` 列出的 `modelId` 带档位（如 `gemini-4-carbon-low`），而 `configOptions` 将其拆成两个独立项：`id: "model"`（值如 `gemini-4-carbon`、`gemini-4-neon`、`claude-sonnet-5-5`）与 `id: "thought_level"`（值 `low`/`medium`/`high`/`xhigh`）。传入 `gemini-4-carbon-low` 会被自动规范化为 `gemini-4-carbon`，Go 端应分别设置 `model` 与 `thought_level`。
5. **交互式接管（`Step in`）必须遵守互斥归属**
   - 虽然 ACP 进程未创建 `presence/<sid>.lock`，但为防止 ACP 与交互式 `agy --conversation <sid>` 并发写同一条对话轨迹，Daemon 侧必须坚持状态机互斥：**执行 `Step in` 前先对 ACP 调 `session/close` 并将 dispatch 置为 `handed_to_human`；人工接管结束后显式归还或触发重新检测后再 `session/resume`。**

---

## 3. 实测 Wire JSON 契约样本（供 `internal/acp` 直接照抄）

### 3.1 `initialize` 响应关键能力
```json
{
  "protocolVersion": 1,
  "agentCapabilities": {
    "loadSession": true,
    "sessionCapabilities": {"resume": {}, "close": {}, "load": {}, "list": {}, "additionalDirectories": {}, "fork": {}},
    "mcpCapabilities": {"http": true},
    "_meta": {
      "antigravity": {
        "tier": true,
        "systemPrompt": {"append": true},
        "autoReview": true,
        "turnUsage": true
      }
    }
  }
}
```

### 3.2 `session/request_permission` 反向请求与宿主回复
```json
// agy acp -> rex-botsd
{
  "id": "jetski-acp-front:2",
  "jsonrpc": "2.0",
  "method": "session/request_permission",
  "params": {
    "sessionId": "<uuid>",
    "toolCall": {
      "sessionUpdate": "tool_call",
      "toolCallId": "call_...",
      "name": "run_command",
      "args": {"CommandLine": "echo SPIKE_OK", "WaitMsBeforeAsync": 5000, "toolSummary": "..."},
      "status": "pending",
      "kind": "execute",
      "title": "echo SPIKE_OK",
      "rawInput": {"CommandLine": "echo SPIKE_OK"}
    },
    "options": [
      {"optionId": "allow", "name": "Allow", "kind": "allow_once"},
      {"optionId": "deny", "name": "Deny", "kind": "reject_once"}
    ]
  }
}

// rex-botsd -> agy acp
{
  "jsonrpc": "2.0",
  "id": "jetski-acp-front:2",
  "result": {
    "outcome": {"outcome": "selected", "optionId": "allow"}
  }
}
```

### 3.3 `session/prompt` 结束响应与 `usage`
```json
{
  "jsonrpc": "2.0",
  "id": 3,
  "result": {
    "stopReason": "end_turn",
    "usage": {
      "inputTokens": 20513,
      "outputTokens": 156,
      "cachedReadTokens": 15916,
      "cachedWriteTokens": 0,
      "thoughtTokens": 107,
      "totalTokens": 36585
    }
  }
}
```
- 实时 `session/update` 事件类型集合：`available_commands_update`、`usage_update`、`session_info_update`、`tool_call`、`tool_call_update`、`agent_message_chunk`。
