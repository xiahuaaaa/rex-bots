# `rex-bots` 第一阶段可行性调研与架构评估报告

> **调研基准日期**：2026-12-23｜**调研范围**：全程只读采集与本机实测（未修改任何全局配置、未创建 worktree、未编写业务代码）
> **一手证据源**：
> 1. **Orca Bots**：`stablyai/orca` (`main`) 官方文档 `docs/site/content/docs/bots/{index,use-cases,connectors,security,import}.mdx`、生产源码（`src/main/bots/`、`src/main/agent-hooks/`、`src/main/orcad/`、`src/main/acp/`）及 GitHub Issues
> 2. **MiniMax Code · Bunny**：论文 `arXiv:2612.13801v1`（*MiniMax Code: Harness Engineering for Agent Efficiency*, 2026-12-08）及开源仓库 `MiniMax-AI/minimax-code` (`v0.8.5`) 源码与 `MiniMax-AI/mcode-stack`
> 3. **本机实测环境**：macOS（Mac mini，实测 **24.0 GB RAM**）、`rex 1.0.2-preview.2`（API rev 37，已启 Tailscale HTTPS）、`leaf 0.22.0`、`agy 1.6.2`、`claude 2.1.332`、`codex 0.179.0`
> 4. **Rex 社区相近项目**：`beejmaxx/awesome-rex` 及 6 个重点项目（`ah01`、`bullpen`、`alto`、`rex-tg`、`agyscope`、`rexboard`）一手源码与 PR/Issue 踩坑记录

---

## 1. 核心结论

### 1.1 一句话判断：**🟡 Conditional Go（有条件推进，必须做减法）**

在 Rex 中融合 **Orca Bots 骨架** 与 **MiniMax Bunny 低注意力税思想**，技术上 **高度可行（关键协议栈在 2026 年底已全面就绪）**，但工程 ROI 高度取决于边界克制：
- **如果做成“全功能多 Bot 聊天平台 + 自写 TUI + 三家 CLI 屏幕正则适配”**：**🔴 No-Go**——既重复造轮子、维护极脆，又会复现 Orca 已被实证的多 Bot 审批疲劳与聊天气泡爆炸。
- **如果做成“薄 Headless Daemon（单 SQLite 总账本 + 单一 Chief 协调者）+ `agy acp` / Rex OSC 7501 精准状态捕获 + 超薄 Rex Lua 胶水（复用 `rex.ui.pick` / 浮动层 / `leaf`）”**：**🟢 高 ROI 的 Conditional Go**——3–4 周内可落地真正显著降低人类注意力税、无缝融入现有 Rex 工作区的个人常驻工程助手体系。

**三个成立前提（缺一不可）**：
1. **对人收敛为单一 Chief 入口**（内部以 Role Profile 区分职责），避免多 Bot 各自找人审批；
2. **Phase 0 以 `agy 1.6.2` 为唯一一等引擎**，为 `claude`/`codex` 预留 `HarnessAdapter` 接口但不同步硬啃三家交互态怪癖；
3. **坚持双体制分工**：日常强耦合单线开发继续直接用原生 `agy` Solo，只有异步/并行/定时/外部事件任务才进入 `rex-bots`。

### 1.2 与现成方案对比：自建的「不可替代增量」到底是什么？

在动手前必须诚实盘点：**`stablyai/orca`** 与 **`agy 1.6.2` 原生全家桶** 各自已经做到了什么，哪些才是只有自建 `rex-bots` 能补齐的真缺口？

| 维度 | 直接用 `stablyai/orca` | 直接用 `agy 1.6.2` 原生（`server` + `agentview` + `/schedule` + `remote-control` + `--hub`） | 自建 `rex-bots` 的**不可替代增量** |
| :--- | :--- | :--- | :--- |
| **工作区集成** | 独立 Electron IDE 壳层，脱离现有 Rex + `leaf` + Lua 插件工作流；Issue `#58304` 证实其 Bot Worker 强制走 Structured Chat，无法切回交互式终端 TUI | 原生跑在 Rex 内，已内置 `agy agentview --needs-you`（全屏分栏审批/状态分组）与 `--hub` Web UI | **深度编织进 Rex 原生原语**：`rex.ui.pick` 全局低噪声收件箱、最小化浮动 capsule 一键接管、与 `leaf plan`/`leaf review` 块级审阅原子闭环、透明支持 `rex -S` 远程主机 |
| **外部触发与内网触达** | Telegram/Feishu 支持本地直连，但 Slack/GitHub/Linear/Webhook **硬绑闭源 Orca Cloud**（Issue `#54009`） | `agy remote-control` 仅支持人主动打开网页/移动端看会话；**无飞书/Telegram 聊天入口、无外部 Webhook 触发器**，且 1.6.2 中 `-p`/`stream-json` headless 会话默认被排除出 Remote Control 通知 | **100% 本地/私有化触发面**：出站飞书长连接/Telegram + 自有 Tailscale/CF Tunnel 接收内网 Jira/GitLab/CI Webhook + 本地带 `precheck` 的 Cron 巡检 |
| **人类注意力税治理** | **反面教材**：Issue `#57851` 实测 17 个非 YOLO Bot 24h 产生 80 次分散在 39 个聊天窗的审批；Issue `#47183/#56022` 暴露聊天气泡爆炸 | `agentview` 是平铺会话列表，无业务级 `Item` 队列、无“先由 Chief 自治消化 Triage”缓冲、无“桌前静默 / 离桌推 IM”路由 | **Bunny 低注意力税控制层**：单一 Chief 总账本、L0/L1/L2 升级门控、独立核验硬锁结案、回合边界 60s 合并与桌前/离桌智能静音 |
| **长期记忆与防篡改** | 已有 `SOUL.md`/`MEMORY.md` + `reply-only` 夜间整理与防误删恢复，但单文件易混杂短期约束 | 仅有全局静态规则（`GEMINI.md`/Skills）与会话历史，无跨事项短期约束账本、无自动夜间整理与防复发墓碑 | **三层记忆分流 + 无工具安全整理**：长期偏好（`MEMORY.md` + `forgotten.md`）+ 短期全局约束（SQLite `working_state` ≤500 tok 下发）+ 事项简报（`spaces/<id>/context.md`） |
| **跨 CLI 与非对称成本** | 支持 25 个 BYOS CLI，但多 Bot 默认各自起独立主会话，缺乏 Bunny 90/10 成本配对纪律 | 锁定单一 `agy` 生态，子代理均为 `agy` 内部派生 | **跨模型/跨 CLI 非对称编排潜力**（Phase 2）：强模型当 Chief + 廉价/专长模型或 `claude`/`codex` 做并行执行与跨模型交叉核验 |

> **关键诚实判断**：`agy 1.6.2` 自身已经覆盖了约 **60%** 的本地多会话管理需求（`agy server` 后台保活、`agentview --needs-you`、内置 `invoke_subagent` 与 `/schedule`）。**如果你不需要飞书/TG 触达、内网 Webhook/定时自治巡检、跨事项总账本和严格降噪的 Chief 协调层，直接开启 `agy server` + `agy agentview` + `leaf` 即可，根本不值得自建。** 自建的唯一合法性来自上述 5 项不可替代增量。

---

## 2. Orca Bots × Bunny 融合设计张力拆解

### 2.1 天然互补点

1. **“外触发与工程底座（Orca）” × “内降噪与效率理论（Bunny）”**：
   - Orca 源码证明了个人常驻 Bot 的四大工程刚需：**BYOS 订阅复用**、**文件系统化目录（`SOUL.md`/`MEMORY.md`）**、**无工具夜间记忆整理（`reply-only`）**、**回环 `Tool Relay` 凭证隔离**与**业务级 `Items` SQLite 状态机**。
   - Bunny（`arXiv:2612.13801`）提供了严谨的效率约束框架：**Token / Attention / Leverage 三层指标**、**90/10 角色不对称（Worker 消耗 ~90% Token，Coordinator 仅 ~10% 但决定验收与防打扰上限）**、**SQLite `working_state` 总账本**以及**独立核验硬锁结案机制**。两者拼接后，Orca 补足了 Bunny 开源版（`minimax-code@0.8.5` Preview）缺失的外部触发/连接器/凭证隔离，Bunny 治好了 Orca 的多 Bot 注意力税顽疾。
2. **记忆模型的互补**：
   - Orca 解决了**写入可靠性**（并发写冲突治理、禁止 Agent 私自删行并在 turn 末自动恢复、`reply-only` 无工具整理 + secret 脱敏 + 原子落盘）；
   - Bunny 解决了**信息架构防污染**（把知识严格拆成三层：长期偏好 `memory.md` + `forgotten.md` 墓碑；短期跨事项约束 `working_state` 账本；单一事项进展 `spaces/<id>/context.md`）。

### 2.2 五大本质冲突与调和方案

| 设计张力 | Orca Bots 倾向 | MiniMax Bunny 约束（一手依据） | `rex-bots` 融合调和方案 |
| :--- | :--- | :--- | :--- |
| **1. 交互入口形态** | 多 Bot 独立人格与独立聊天窗（Issue `#57851`: 17 Bot → 39 窗 80 次审批；`#47183`: 聊天爆炸） | 单一长驻 AI Chief 总账本（论文 §4.3：保持主线程 $n_{\mathrm{sw}}=0$，$K=5$ 时人类注意力降至 **$0.316\times\text{–}0.667\times$**，45 点敏感性网格零反转） | **“外一内多”**：对人类只暴露 **1 个 Chief 入口 + 1 个全局 `Needs You` 队列**（按 Space/事项归档）；内部以 **Role Profile**（`SOUL.md` + 工具/目录白名单 + Skills）驱动不同后台巡检/编码 Worker，禁止 Worker 绕过 Chief 直接找人刷屏。 |
| **2. 过程可见性 vs 降噪** | 强调随时点开 Worker 接管（但 Issue `#58304` 暴露其强制 Structured Chat 丢失 TUI 能力） | 隐藏 Worker 执行细节，压缩回报（>4k tok 截断为首 800 + 尾 800 tok），人只看核验后结果 | **“静默执行 + 按需实体化”**：Worker 默认后台结构化运行（不弹新 Rex Tab、不抢焦点）；人类需要介入时，一键在 Rex 浮动层拉起 `agy --conversation <id>` 接管原会话，或用 `leaf plan`/`leaf review` 做双面可视化批注。 |
| **3. Worktree 隔离时机** | 代码类 Bot Worker 默认 `git worktree add` 新建子 worktree | 源码实证 `/space` 是“事项空间”而非 worktree；**默认不建 worktree**，仅修改已跟踪代码或并发写冲突时开启，且禁止自动合并 | **按风险分级隔离**：只读巡检/调研/问答不建 worktree（走 `ReadOnly`/无工具）；写代码任务按需建 worktree（复用 APFS clone-copy 共享依赖），受 Mac mini 24GB RAM 约束，**活跃代码 worktree 硬上限 ≤ 4**，合并前必经人类确认。 |
| **4. 委派开销 vs Token 膨胀** | Bot 习惯将所有代码任务再派一层子 Worker | 论文 §4.3 实测拆分子会话使原始 Token 膨胀 **$2.00\times\text{–}2.27\times$**；§4.4 证实 $K=1$ 强耦合任务委派为负收益，且弱模型当协调者发生角色倒挂（成本 `1.08x`、质量跌 `0.700→0.654`） | **双体制路由 + 强弱配对**：单线强耦合研发直接用原生 `agy` Solo；并行/异步任务才走 Chief。Chief 绑定强模型（低/中推理 effort，参考 Bunny 默认 `lowest`），Worker/核验者下沉高效/中低成本档位（高推理 effort）。 |
| **5. 自治降打扰 vs 意图漂移** | 依赖人工审批兜底安全（或开 `Full access` 裸奔） | 减少提问抬高在岗占比 $\gamma$，但可能引发意图漂移压低回报率 $Y$（论文 Table 16） | 引入 **“Coordinator Triage 缓冲 + 风险触发独立核验”**（参考 `bullpen` & Bunny `verdict-discipline`）：技术故障/单测失败由 Chief 自治打回返工，仅把不可逆副作用与架构歧义升级到人类门控。 |

### 2.3 自洽设计原则：量化控制“人类注意力税”与三级事件分流

借鉴 Bunny 的形式化定义 $E = W / A = \gamma Y$（其中 $A = \sum(A_{\mathrm{read},i}+A_{\mathrm{write},i}) + A_{\mathrm{recap}}$），在 `rex-bots` 中把“人类注意力税”落为 **4 条可观测硬约束** 与 **三级事件分流红线**：

- **4 条可观测注意力税红线**：
  1. **每日主动中断预算**：L2 `Needs You` 主动推送目标 **≤ 8 次/天**；非紧急汇总统一并入定时 Digest（如早/晚各 1 次）。
  2. **跨界文本硬上限**：推送给人类审批/决策的卡片正文强制 **≤ 300 字 + 结构化选项按钮**，完整 diff/日志落盘附链接或由 `leaf` 按需展开（直接压缩 $A_{\mathrm{read}}$ 与 $A_{\mathrm{write}}$）。
  3. **全客户端活跃静音 / 离桌推送（借鉴 `rexgram` 并适配 Rex Remote）**：不可仅依赖 Mac mini 本机键鼠 `HIDIdleTime`（当你在 MacBook 通过 Rex Remote 办公时，Mac mini 本机键鼠为空闲态），应综合 **Rex Server `client_list` 与近期会话交互活跃度**——只要任一已连接桌面客户端处于活跃态，IM 通道（Phase 1 接入后）即保持静音，仅点亮 Rex 原生 Tab 状态指示与 Palette 收件箱；全客户端离桌后才推至 IM。
  4. **“Seen = 已行动”（借鉴 `rexboard` ADR-0011）**：仅切过窗口或瞥一眼不消 `Needs You` 标记，必须显式 Approve / Reply / Snooze / Dismiss 才移出队列，避免反复切回重搭上下文（压缩 $A_{\mathrm{recap}}$）。

- **三级事件分流契约**：
  - **L0 静默自治（0 打扰，不记入收件箱）**：Worker 启动/心跳/进度更新、工具常规报错自修复、测试失败自动重试、只读定时巡检“无异常”、夜间无工具记忆整理校验落盘。
  - **L1 协调者自治消化 / Triage（上报 Chief，不直接打扰人）**：Worker 异常退出或未交合规结果（Chief 先诊断并最多自动打回返工 1–2 次，仅超过 10 分钟仍卡死才升 L2）、代码/文档交付触发**独立核验会话**（系统硬锁原任务结案直到核验通过）、长回复压缩（>4k token 截断并附原文指针）。
  - **L2 强制 `Needs You` 决策门控（允许升舱触达，经 60s 回合边界合并）**：
    1. **不可逆外部副作用**：`git merge` 到主干、`git push`、创建/评论外部 Jira/PR、对外发消息、登录/支付/删数据；
    2. **权限越界拦截**：Worker 触及沙箱/白名单外操作，触发结构化 `request_permission` / `PreToolUse(ask)`；
    3. **高杠杆业务与方案拍板**：架构/方案需走 `leaf plan` 审阅、存在明确歧义需人选型、或重要交付已完成待 `leaf review` 验收。

---

## 3. 分模块可行性矩阵

| 模块 | 评级 | 一手证据摘要与核心代价 |
| :--- | :---: | :--- |
| **1. Bot 状态机与记忆层**<br>（`SOUL.md` / `MEMORY.md` / `working_state` / 夜间整理） | 🟢 高可行 | 纯本地 SQLite + Markdown 文件系统工程，无协议阻塞。完整复用 Orca 的 **`reply-only` 无工具夜间整理 + 宿主确定性校验 + 防误删恢复**，叠加 Bunny 的 **三层知识分流**（长期 `MEMORY.md`+`forgotten.md`、短期跨事项 `working_state` 限 500 tok 下发、单事项 `context.md` ≤12k 字符乐观锁）。**代价**：需设计前缀缓存友好注入策略（仅变更或压缩后增量补发，避免推高静态持有税 $h_c$）。 |
| **2. 统一入口与非对称编排层**<br>（Coordinator vs Worktree Worker） | 🟢 高可行（`agy` 优先）<br>🟡 有条件（多 CLI） | 复用 Bunny 工具硬隔离（Chief 阉割直接执行工具，强制 `depth=1` 派发）+ 独立核验硬锁结案 + Orca APFS clone-copy worktree。**本机实测约束**：24 GB Mac mini 上 7 个独立 `agy` 进程共占 1.49 GB（均 213 MB、峰 343 MB），Rex 占 217 MB；瓶颈在项目编译/LSP/测试进程，**并发活跃代码 worktree 必须硬限制 ≤ 4**，并建议启用 `agy server` 共享进程缓存与防休眠 `awakeClock`。 |
| **3. 状态可观测性与 `Needs You` 精准捕获**<br>（`agy` / `claude` / `codex` 逐一实测） | 🟢 高可行（`agy`/`claude` 双轨 & `codex` app-server）<br>🟡 有条件（`codex` PTY） | **核心突破**：本机二进制 + 活体实测证实三家 CLI 均已支持 Rex **OSC 7501 Program Status Protocol**，彻底告别脆弱的屏幕正则轮询！但社区实战同时揭露了各家真实坑位与 OSC 7501 语义不足（缺 session id/tool input/正文），**必须采用“两层状态机 + 结构化协议/OSC 7501 双轨”**（详见下文 3.1 逐 CLI 核验表）。 |
| **4. 触发与移动端触达层**<br>（飞书长连接 / TG / Cron / Webhook） | 🟢 高可行 | 飞书 WebSocket 长连接与 Telegram Long Polling 均为纯出站连接，**零公网端口、零 Orca Cloud 依赖**；Webhook 可复用用户已有 Tailscale / Cloudflare Tunnel / VPS + HMAC 验签；Cron 内置 `precheck` 预检防空跑。**代价**：Telegram 必须严守 `rex-tg` PR #133–#141 血泪教训（禁高频编辑/探活/打字心跳，防 429 全局写封禁）。 |
| **5. Rex 界面与人工接管层**<br>（Palette / 浮动层 / 跳转 / `leaf` / `agentview`） | 🟢 高可行（原生原语）<br>🔴 不建议（自研重 GUI） | 实测 `rex 1.0.2-preview.2` (API rev 37) 已具备 `rex.ui.pick/input`（同步推送 Mac/iOS）、`session.new_layer` + `set_layer_state` 浮动 capsule、`session.select` 跳转、以及 `leaf 0.22.0` 的 `leaf plan --wait` / `leaf review --wait` 完美配合。**硬局限**：Rex 不发 pane 焦点变更事件（只发 `active_window_changed`）、`block_closed` 有 1 分钟 `undo_close` 延迟、macOS 双 `Rex.app` 连接易触 `AMBIGUOUS_CLIENT`、`session.select` 需开启 Remote Control。 |
| **6. 安全、权限与 Prompt 注入防线** | 🟡 有条件可行（硬护栏不可妥协） | 外部不可信消息进入本机 CLI 存在本质 Prompt Injection 风险，Orca 官方亦承认提示词约束不可靠。**高可行前提**：默认拒绝 + 仅 Owner 准入 + 动态不可信围栏（`fenceQuotedText` + Codex `$` 转义）+ **`PreToolUse` 硬白名单与 `--sandbox`** + **回环 `Tool Relay` 凭证隔离**（绝不经 `rex --env` 传密钥，因 Rex 会持久化 `--env`！）+ PTY 原子投递守卫。 |

### 3.1 重点核验：`agy` / `claude` / `codex` 状态探测与接管契约（全实测，零猜测）

> **两层状态分离原则（借鉴 Orca）**：
> - **业务级 `Needs You`**（方案拍板、交付验收、歧义澄清）：100% 确定性，由 Chief 主动调 CLI/MCP 写入 SQLite `items`，不依赖任何终端猜测。
> - **运行时级 `Working / Idle / Blocked / Done / Error`**（工具审批、模型提问、卡死、结束）：按执行形态区分 **Headless Worker 结构化通道（主推）** 与 **交互式 Rex PTY 通道（人工接管/观察）**，逐一核验如下：

| Agent（本机实测版本） | 后台 Headless Worker 最佳协议（精准捕获 `Needs You`） | 交互式 Rex PTY 状态通道与实测事实 | 社区与本机实测踩坑点（必须规避） | 人工接管契约（Step-in） |
| :--- | :--- | :--- | :--- | :--- |
| **`agy 1.6.2`**<br>（主力一等公民） | **🟢 `agy acp`（JSON-RPC stdio，强烈推荐）**<br>• 支持 `--process-per-session`、`--sandbox`<br>• 原生发射 `session/request_permission` 与 `ask_question`<br>• 原生带 `autoReview` 元数据（区分自动放行 vs 升级审批触发原因）<br>• 支持 `session/load` / `resume` / `fork` | **🟢 原生 OSC 7501（实测已生效！）**<br>• 本机二进制检出 13 处 `7501` 与 `AGY_CLI_OSC7501`<br>• 活体实测 `rex block call program_status` 直接返回 `working`/`done`/`idle` + `title` + `msg`<br>• 1.6.1 changelog 确认覆盖 `idle`/`working`/`blocked`/`done`/`error`<br>• OSC 7577 暂不原生发，由本机 `~/.local/bin/rex-osc7577` hook 补齐 | 1. `ConversationService` HTTP 与 `conversation_summaries.db` 顶层列仅暴露 `IDLE/RUNNING/CANCELLING`，**不直接暴露 `blocked`**；<br>2. `hooks.json` 仅 6 事件（无 `PermissionRequest`/`Notification`），`PreInvocation` 每轮模型调用都触发需按 `invocationNum==0` 去重，`PreToolUse` 务必显式返回 `{"decision":"allow"}`（兼容旧版/组织策略免误 deny）；<br>3. 原生子代理继承 `REX_BLOCK` 会污染 hook（须校验 `parentConversationId` + 前台 PID，`ah01` 实证）；<br>4. 启动须传 `--settings '{"showFeedbackSurvey":false}'` 并拉长 `AGY_CLI_BACKGROUND_TASK_IDLE_NUDGE_SECONDS` 防 30 分钟 `[Notice]` 空转（`bullpen` 实证）；<br>5. 区分“等子代理回报 (`waiting`) vs 真空闲 (`done`)”及 PID↔SessionID 需读 `presence/<cid>.lock` 与 `transcript.jsonl`（`agyscope` 实证）；<br>6. 规避 Orca `#73448` 的 ACP 活跃会话误驱逐问题，按流活动而非固定短超时保活。 | 优雅释放 ACP 句柄（`session/close`，解除 `presence/<cid>.lock` 占用），在 Rex 浮动层/新 Tab 启动 `agy --conversation <id>`（若启用共享 `agy server` 可更快热挂载）。 |
| **`claude 2.1.332`**<br>（Phase 2 扩展） | **🟢 `claude -p --input-format stream-json --output-format stream-json --permission-prompts host --include-hook-events`**<br>• 原生将审批路由至宿主进程<br>• 支持 `--restricted`、`--worktree`、`--bg`/`attach` | **🟢 原生 OSC 7501 + 最完备 Hooks**<br>• 二进制实测 8 处 `7501` 探测与 `terminal_program_status`<br>• 原生 `PermissionRequest` / `Notification` / `Stop` / `PreToolUse` hooks，可用 `--settings` 按次局部注入零污染全局配置<br>• Rex 内置 `SessionStart` hook 补齐 OSC 7577 | 1. 自动 compaction（`Compacting conversation…`）会伪发 `working` 覆盖 ready 状态（`bullpen` 实证）；<br>2. 后台仍有 shell/monitor 运行时 turn 结束不等于真闲置；<br>3. OSC 7501 `done` 不带回复正文，正文与上下文占比需靠 Hook Spool + transcript/statusline 补齐（`rex-tg`/`ah01` 实证）；<br>4. 进程名常显示为版本号（如 `2.1.332`），进程识别须查 `argv0`/`invoked_path` 而非仅 `name`。 | 在 Rex 中运行 `claude --resume <session-id>`（或对 `--bg` 会话直接 `claude attach <id>`）。 |
| **`codex 0.179.0`**<br>（Phase 2 扩展） | **🟢 `codex app-server`（JSON-RPC over stdio/unix/ws）**<br>• 结构化 `item/commandExecution/requestApproval` 审批流<br>• 支持 `daemon` 守护、`--sandbox read-only|workspace-write`、`--output-schema` | **🟡 二进制原生含 OSC 7501 & 7577，但有已知实测 Bug**<br>• 二进制实测检出 `tui/src/terminal_program_status.rs`（`7501`）与 `OSC7577_TOKEN`（`7577`）<br>• 支持 `hooks`（`stable: true`）与 `guardian_approval` | 1. `ah01` 源码实证：**Codex 交互态 turn 结束后经常不清除 `working` 状态**，导致纯 OSC 7501 卡死；<br>2. `bullpen` PR #1 实证：向 Codex PTY 投递文本容易卡在输入框 composer 里未提交；<br>3. `ah01` 实证 Codex 不适合充当静默 watch 的原生 Conductor；<br>4. **结论**：接入 Codex 时**只走 `codex app-server` 结构化协议**，严禁依赖其 PTY 交互态。 | 在 Rex 中运行 `codex resume <thread-id>`（或 `--remote unix://...` 连接共享 `app-server`）。 |

**Rex 侧监听架构硬规矩（综合 `alto` #58/#61、`rexboard` PR #184/#188/#191、`rex-tg` 实证）**：
- **禁止每 pane 轮询子进程**（20 pane 轮询即可打满 4 vCPU）；统一采用**单常驻连接 `rex do --all` Lua observer**，输出版本化 NDJSON 给 Daemon，并在 `session_view_changed` 时对比 `session.list_blocks` 做 reconcile（规避 Rex 1 分钟 `undo_close` 窗口导致 `block_closed` 严重滞后的坑）。

---

## 4. 推荐的极简架构草案（只定边界与契约）

### 4.1 总体分层与组件边界

坚持 **“重 Daemon 轻前端，单一 SQLite 真源，复用一切成熟原语”**，由 3 个清晰解耦的部分组成：

```mermaid
flowchart LR
  subgraph Triggers["触发面 (Phase 0 纯本地 · Phase 1 扩展外部)"]
    REX_IN["Rex bots Session / Palette\n(Mac mini 本机 + MacBook/iOS Remote)"]
    IM["[Phase 1] 飞书长连接 / Telegram"]
    WH["[Phase 1] 内网/CF Tunnel Webhook"]
    CRON["[Phase 1] 本地调度器 (Cron/Wait+Precheck)"]
  end

  subgraph Daemon["rex-botsd (Go 单二进制 · 纯 Headless Daemon 住在 Mac mini)"]
    GW["Gateway & Tool Relay\n(准入白名单 / 凭证代注入 / 不可信围栏)"]
    AR["Attention Router\n(全客户端活跃静音 / L0-L2分流 / 60s合并)"]
    CHIEF["Bunny Chief Coordinator\n(唯一长驻强模型会话 · 工具面硬阉割)"]
    DB[("SQLite 单一真源\nspaces / working_state / items\ndispatches / outbox / audit")]
    ADP["HarnessAdapter\n(Phase 0: AgyAcpAdapter\nPhase 2: Claude / Codex)"]
    RB["RexBridge\n(单连接 rex do --all Lua Observer\n+ 原子安全操作)"]
    IPC["Local Unix Socket\n(版本化 JSON-RPC / NDJSON 事件流)"]
  end

  subgraph Exec["隔离执行层 (depth=1 · Mac mini 本地)"]
    RO["只读/无工具 Worker\n(巡检 / 夜间记忆整理)"]
    WT["Git Worktree Workers (≤4)\n(agy acp --sandbox + PreToolUse护栏)"]
    REV["独立核验 Worker (review_of)\n(硬锁原任务结案)"]
  end

  subgraph UI["Mac mini bots Session 内嵌界面 (天然兼容 Rex Remote)"]
    TUI["L2 自定义看板 TUI (Go Bubble Tea)\nSpaces / Workers / Needs You 队列 / 注意力仪表\n(预留 Socket 流契约，后续演化 L3 一体化 TUI)"]
    CHAT["Chief 交互 Pane\n(L2 复用 agy 原生 TUI，零中文 IME 坑)"]
    LUA["超薄 Rex Lua 插件 (<200行)\nrex.exec.session 透传 + rex.ui.pick 收件箱"]
    LEAF["leaf 0.22.0\nleaf plan --wait / leaf review --wait"]
    STEP["按需 PTY 接管\nagy --conversation <id> + OSC 7501"]
  end

  REX_IN <--> TUI
  REX_IN <--> CHAT
  REX_IN <--> LUA
  IM <-.-> GW
  WH -.-> GW
  CRON -.-> CHIEF
  GW --> CHIEF
  CHIEF <--> DB
  CHIEF --> ADP
  ADP --> RO
  ADP --> WT
  ADP --> REV
  WT -- "request_permission / ask_question" --> AR
  CHIEF -- "item_needs_you (L2)" --> AR
  AR -- "事件流" --> IPC
  AR -- "OSC 7501 子记录" --> RB
  IPC <--> TUI
  IPC <--> LUA
  RB <--> LUA
  TUI <--> LEAF
  TUI --> STEP
  LUA <--> LEAF
  LUA --> STEP
```

### 4.2 状态流转与单一真源契约

```mermaid
stateDiagram-v2
  [*] --> Planned: Chief 建 Item & 绑定 Space
  Planned --> Working: 派发 Worktree Worker (agy acp)
  Working --> Blocked_Perm: ACP request_permission / PreToolUse(ask)
  Blocked_Perm --> Working: L2 审批通过 (Palette 或 IM 卡片)
  Working --> Triage: Worker 异常退出 / 自检失败
  Triage --> Working: Chief 自治打回返工 (L1, 不打扰人)
  Triage --> Needs_You: Triage 超时(10m)或需业务决策 (L2)
  Working --> Reviewing: 产交付物 → 自动派独立核验 (硬锁结案)
  Reviewing --> Working: 核验不通过 → 打回返工 (L1)
  Reviewing --> Needs_You: 核验通过 → 待人工验收/合并 (L2)
  Needs_You --> Working: 人类批复 / leaf 提修改意见
  Needs_You --> Done: 人类批准结案 / 合并 (Chief 独占结案权)
  Needs_You --> Canceled: 人类取消
```

- **单一真源（Single Source of Truth）**：
  - **动态结构化状态**全部落在 `~/.local/share/rex-bots/state.sqlite`：
    - `spaces`（事项/工作线，关联项目路径与 `context.md` 乐观锁版本）；
    - `working_state`（Bunny 总账本：`correction`/`constraint`/`open_question`/`context_gap`，逻辑归档永不物理删除，派发子任务时按 ≤500 token 预算动态注入）；
    - `items` & `item_events`（Orca 业务级 6 态队列 + `question` + `options` + `snoozed_until` + `mail` 唤醒态）；
    - `dispatches`（Worker 句柄：`conversation_id`、`worktree_path`、`harness`、`review_of`、`review_locked`、`rex_block_id`）；
    - `outbox`（IM 发送幂等队列：光标、1 req/s 限流、持久化 `retry_after` 全局退避、`unknown` 态绝不盲目重发）。
  - **人类可读知识资产**落在 `~/.local/share/rex-bots/`：
    - `SOUL.md`（Chief 总体原则）、`MEMORY.md`（索引型长期记忆，带防误删校验）、`forgotten.md`（用户删除墓碑，永不复写）、`roles/<role>/SOUL.md`（各后台职能 Profile）、`spaces/<slug-uuid>/context.md`（共享事项简报，仅 Chief 可写、Worker 只读）。
- **组件通信、Rex Remote 与 L2 → L3 TUI 演进契约**：
  - **Daemon → Chief**：通过 `AgyAcpAdapter` 持有 Chief 长驻会话，仅暴露窄 MCP/CLI 控制工具（`space_*`、`working_state_*`、`worker_dispatch`、`worker_review`、`item_set_needs_you`、`memory_remember`），**硬禁止 Chief 直接操作浏览器或修改业务仓代码**。
  - **Rex Remote 跨设备无缝接管三条铁律**（依据 Rex 官方 `lua.md` 中 *Where Lua Runs* 与 `rex.exec.session` 规范）：
    1. **单宿主机常驻**：`rex-botsd`、SQLite、Worktree 与所有 Agent 100% 驻留 Mac mini，MacBook / iOS 等远程设备零状态、无需部署 Daemon；
    2. **常驻专属 `bots` Session 底座**：自定义看板 TUI（`rex-bots ui`）与 Chief 交互 Pane 均运行在 Mac mini 的 `bots` Session Tab 中——任何远程客户端连上 `<remote-host>` 切入该 Session 即可零配置实时查看、批复、开 `leaf review` 与 `Step in` 接管；
    3. **Lua 插件一律走 `rex.exec.session`**：Rex for Mac 在连接远程主机时仍执行本地 `init.lua`，因此 Lua 快捷键动作禁止直接读本地磁盘/Socket，必须通过 `rex.exec.session({ "rex-bots", ... })` 透明路由到 Session 宿主机（Mac mini）执行；同时通过向 `bots` Session 状态锚点写入 **OSC 7501 子记录**（如 `id=needs-you:state=blocked:kind=question`）原生点亮 Mac/iOS 全端侧边栏红点。
  - **L2 → L3 平滑演进解耦**：Daemon 与 TUI 通过本地 Unix Socket（版本化 JSON-RPC + NDJSON 事件流）解耦。**L2 阶段（Phase 0）** TUI 用 Go Bubble Tea 渲染 Space/Worker/`Needs You` 队列与热键操作，把重度多轮中文对话留在相邻的原生 `agy` Pane（彻底避开手写终端中文 IME 输入框坑）；**演进到 L3 时**只需经同一 Socket 增加流式消息帧，将对话区合并进一体化 TUI，Daemon 内核零重写。
  - **Rex 1.1.0 Block Plugins / `rex.tui` 远期演进红利（基于 2026-12-18~22 官方 1.1.0-preview.1–.3 Changelog）**：
    - 最新 Preview 版 Rex 已引入两套原生自定义面板能力：**外部进程 Block Plugins（`rex.plugin` + `rex block new`）** 与 **纯 Lua 自定义面板（`rex.block_type` + `rex.tui` 内置列表/输入框/快捷键提示组件）**，具备 `self.state` 自动持久化、热重载不断开面板、无人观看自动休眠降频（闲置仅 ~33 KB 内存）、`rex block call` 脚本化控制，以及 **宿主机 Block Plugin 动作自动同步到所有远程客户端 Command Palette**（省去跨 Mac 同步 Lua 脚本）与 `--host/-H` 跨主机同 Session 混排红利。
    - **演进策略**：因 `1.1.0-preview` 仍处于官方预警的“未文档化/API 可能变动”阶段且本机现网为 `1.0.2-preview.2`，**Phase 0 坚持用 Go Bubble Tea 跑在普通 Pane 零阻塞交付**；待 Rex 1.1.0 稳定并文档化后，仅需在同一条本地 Unix Socket 上加一层极薄的 Block Plugin 入口（Go `rex.plugin` 或几十行 `rex.block_type` 壳），即可零改动内核原地升级为原生 Rex 自定义面板（Go `rex-botsd` 仍独占 `agy acp`/SQLite/Worktree 后端逻辑，避开 Lua Block 的 250ms `rex.fs` 超时与非磁盘绘制约束）。
  - **Tool Relay 凭证隔离**：Phase 1 引入的所有外部凭据（飞书/TG Secret、Jira/GitLab PAT）仅存 macOS Keychain / Daemon 内存，绝不通过 `rex --env` 或环境变量暴露给任何 Agent 进程。

### 4.3 刻意不做什么（Explicit Non-Goals，控制最小错误面）

1. **刻意不做“多 Bot 独立聊天群/人格广场”**：不给每个任务或工具新建聊天入口，严格收敛到单一 Chief + Space，从根源消灭 Orca `#57851` 与 `#47183` 的审批与窗口爆炸。
2. **刻意不自研独立于 Rex 之外的外部桌面/Web/手机 App**：交互全部内嵌在 Mac mini 的 Rex `bots` Session（L2 自定义看板 TUI + `agy` 对话 Pane）与原生 `rex.ui.pick` / `leaf` 中，远程直接使用 Rex for Mac / Rex for iOS over Tailscale。
3. **刻意不在 Phase 0 手写终端多行中文对话编辑器（先 L2 后 L3）**：Phase 0 自定义 TUI 专注做好队列/看板/单键审批与跳转，重度中文多轮输入先复用原生 `agy` TUI，避免前期陷入中文 IME 光标/粘贴/流式排版泥潭。
4. **刻意不做 PTY 屏幕正则解析器作为主状态机**：主链路全部走 `agy acp` 结构化事件 + Rex OSC 7501；局部读屏（Rex 1.0.2 `format` `area`）仅在极少数人工 PTY 投递前做草稿/进程安全守卫。
5. **刻意不在 Phase 0 同步接 IM 或适配三家 CLI 交互态**：Phase 0 聚焦 **纯本地 + `agy 1.6.2` + Rex Remote** 端到端闭环；IM/Webhook 放到 Phase 1，`claude`/`codex` 留好 `HarnessAdapter` 契约待 Phase 2 引入。
6. **刻意不绑定任何第三方云中继（如 Orca Cloud）**：所有连接器与 Webhook 均走本地直连或用户自有 Tailscale / Cloudflare Tunnel。
7. **刻意不接管日常单线强耦合研发（形态 A 双体制）**：尊重 Bunny 双体制结论（$K=1$ 强耦合任务经过 Chief 反而多耗 Token 且增轮次），日常专注编码继续直开原生 `agy`。
8. **刻意不做默认 `Full access` 与自动合并代码**：任何 `git merge`/`git push`、外部写操作与越权命令默认拦截在 L2 `Needs You` 门控。

---

## 5. MVP 切分与验证里程碑

### 5.1 渐进式路线图

| 阶段 | 目标与范围 | 预计工程量（个人/AI 辅助） | 关键产出 |
| :--- | :--- | :---: | :--- |
| **Phase -1：协议 Spike（必做前置）** | 30–60 分钟实测验证 `agy acp` 完整生命周期与 `agy --conversation <id>` 人工接管切换（锁释放/热恢复），以及 `agy acp` 内 `PreToolUse` 硬拒绝实效 | 0.5 天 | 1 份实测记录（决定 ACP 会话锁交接细节，消除最高风险） |
| **Phase 0：纯本地 MVP + L2 看板 + Rex Remote 闭环** | Go 单二进制 `rex-bots`（`rex-botsd` 内核：SQLite 真源 + `AgyAcpAdapter` + Chief 编排 + Worktree 隔离 + 独立核验锁 + Unix Socket 事件流；`rex-bots ui`：**L2 Bubble Tea 自定义看板 TUI** 挂在 Mac mini `bots` Session，配合相邻 `agy` 对话 Pane）+ 超薄 Rex Lua 插件（`rex.exec.session` + `rex.ui.pick` 全局收件箱 + `leaf review/plan` 联动） | 1.5–2 周 | 可在 Mac mini 本机与 MacBook/iOS Rex Remote 无缝服役的低注意力税并行研发闭环 |
| **Phase 1：自动化、IM 触达与记忆闭环** | 接入首个 IM 渠道（飞书长连接或 Telegram）+ 全客户端活跃静音路由、本地 Cron/Wait + `precheck` 调度器、内网/CF Tunnel Webhook 入口（Jira/Git/CI）、`SOUL.md`/`MEMORY.md` 夜间 `reply-only` 无工具整理与防误删恢复、Tool Relay 窄代理 | 1.5–2 周 | 具备离桌推送、后台巡检、事件驱动与自我记忆运维的常驻系统 |
| **Phase 2：L3 一体化 TUI 演进 + 多模型/跨主机** | 将 `rex-bots ui` 从 L2 演进至 **L3 全自绘一体化 TUI**（经既有 Unix Socket 接管流式对话渲染）；按需接入 `ClaudeStreamAdapter` / `CodexAppServerAdapter` 做跨模型交叉核验与 `rex -S` 跨主机派发 | 1.5–2 周（按需） | 高度定制化一体化指挥台 + 跨模型冗余配额与多机算力延伸 |

### 5.2 Phase 0（纯本地 MVP）真实端到端验收标准（可观测断言）

开工交付 Phase 0 时，不以“单元测试通过”算完，须走通以下 **4 条真实端到端断言**：
1. **并行隔离与零焦点劫持**：在 `bots` Session 的 Chief 入口一次下发 2 个关联不同文件的代码修改任务 → 观测到自动创建 2 个独立 Git Worktree 并以 `agy acp --sandbox` 并发运行，且其他开发 Session 当前活跃 Tab/焦点**完全未被抢占**。
2. **结构化 `Needs You` 精准捕获与 L2 看板/Palette 联动**：
   - 人为触发 1 次 Worker 越权命令（如 `git push` 或写受限目录）→ 100% 由 ACP `session/request_permission` / `PreToolUse` 结构化捕获（**0 屏幕正则**），写入 SQLite `items(status='needs_you')`；
   - 2 秒内：`bots` Session 中的 L2 Bubble Tea 看板、任意工作区按快捷键唤出的 `rex.ui.pick` 收件箱以及 Rex 侧边栏 OSC 7501 状态点同步出现该条目（摘要 ≤ 300 字）；直接审批后 Worker 在 3 秒内继续或安全中止。
3. **独立核验硬锁、`leaf` 审阅与 Rex Remote 跨设备无缝接管**：
   - Worker 产出代码改动后，系统强制拉起独立核验会话（期间 Chief 调用结案被系统拒绝）；核验通过后合并为 1 条 `Ready to Review` 的 `Needs You`；
   - 分别从 **Mac mini 本机** 与 **另一台设备（MacBook / iOS Rex Remote 连 `<remote-host>`）** 切入 `bots` Session 或触发收件箱：均可正常看到同一份 L2 看板、一键拉起 `leaf review --branch` 审阅、或一键 `Step in` 启动 `agy --conversation <id>` 无损接管原会话（无 `open elsewhere` 锁冲突）。
4. **注意力税与资源基线**：完成上述双任务交付全流程，人类主动中断/切换次数 **≤ 3 次**，无残留孤儿 worktree 或僵尸进程，`rex-botsd` 自身常驻内存 < 50 MB，整机增量内存可控（< 2 GB）。

### 5.3 Top 3 最高技术风险点（踩坑预警）

1. **风险 #1（最高）：`agy acp` 长驻稳定性与 `Step in` 跨进程会话锁冲突**
   - *依据*：Orca Issue `#73448` 暴露 ACP 活跃会话被宿主误驱逐；本机 `agy 1.6.2` 通过 `~/.gemini/antigravity-cli/presence/<cid>.lock` 管控会话独占（`agyscope` 实证），同时开启 `agy acp` 与交互式 `agy --conversation <id>` 会触发冲突警告。
   - *缓解*：Phase -1 优先做 30 分钟实测——确认 `Step in` 前由 Daemon 显式 `session/close`（或 `agy server` 共享模式下附着）能否秒级无损交接；ACP 进程保活严格基于流事件心跳而非短固定超时。
2. **风险 #2（高）：拆分子会话导致 Token 膨胀 2× 与 BYOS 订阅配额耗尽**
   - *依据*：Bunny 论文 §4.3 实测委派模式总原始 Token 为单会话的 **$2.00\times\text{–}2.27\times$**；§3.5 证实压缩后一旦缺失原文检索，准确率从 `0.65` 暴跌至 `0.47`；Orca Issue `#20512/#47954` 亦反复出现 BYOS 撞限额痛点。
   - *缓解*：严格坚持双体制（$K=1$ 强耦合不经 Chief）；Chief 使用强模型低 effort 档位，常规 Worker/巡检与独立核验按任务复杂度路由至轻量/高效模型；开启增量上下文投递（防重复推前缀）并为 Chief 配备完整交付物路径 + `conversation_search` 检索工具。
3. **风险 #3（高）：不可信外部输入经 Prompt Injection 击穿本机权限边界**
   - *依据*：Orca 安全文档明确提示词级防注入不可靠；本机 Mac mini 存有 SSH 密钥、内网凭证与工作代码；此外 `rex --env` 会持久化保存环境变量、`rex send` 在目标退出到 shell 时有误把文本当命令执行的风险。
   - *缓解*：坚持“确定性硬护栏优先”——IM 仅 Owner 准入、所有外部文本强制动态围栏（`fenceQuotedText`）、Worker 强制 `--sandbox` + `PreToolUse` 命令/路径黑名单、密钥全走 Daemon Tool Relay 绝不进环境、任何 PTY 投递复用 `rexboard` 四项原子守卫。

---

## 6. 已拍板的关键设计决策（决策记录）

以下 5 项架构取舍已与用户最终确认固化，将直接作为下一步 **Phase -1（协议 Spike）** 与 **Phase 0（MVP 详细设计与实现）** 的输入契约：

| 决策项 | 已拍板方案 | 锁定理由与后续演进路径 |
| :--- | :--- | :--- |
| **1. 主入口与协作边界** | ✅ **形态 A：双体制·后台副驾 + Rex Remote 无缝接管** | 日常单线强耦合研发继续直开原生 `agy`（避免 2x Token 膨胀）；并行/异步/后台/定时任务统一走 Mac mini 常驻 `bots` Session 的单一 Chief，MacBook / iOS 经 Rex Remote 无缝切入接管（Lua 走 `rex.exec.session` 透传）。 |
| **2. Session TUI 定制形态** | ✅ **先出 L2（混合定制），预留契约后续演进 L3** | Phase 0 在 `bots` Session 内自绘 **L2 轻看板 TUI**（Spaces / Workers / `Needs You` 队列 / 热键操作），重度多轮中文对话暂复用相邻原生 `agy` Pane 以规避终端 IME 坑；通过本地 Unix Socket 协议解耦，Phase 2 平滑演化为 **L3 全自绘一体化 TUI** 而不重写 Daemon。 |
| **3. Phase 0 触达渠道** | ✅ **先纯本地闭环** | Phase 0 聚焦 Mac mini Rex `bots` Session + `rex.ui.pick` 全局收件箱 + `leaf` + Rex for Mac/iOS Remote over Tailscale；Phase 1 再接入飞书长连接 / Telegram 及 Webhook。 |
| **4. Phase 0 Harness 范围** | ✅ **深度只做 `agy 1.6.2`** | 全力打透 `agy acp` + Rex OSC 7501 + `leaf` 闭环，仅保留 `HarnessAdapter` 接口待 Phase 2 扩展 `claude` / `codex app-server`。 |
| **5. 技术栈选型** | ✅ **Go 单二进制（`rex-botsd` + Bubble Tea/Lip Gloss TUI + 纯 Go SQLite）** | 最契合 **L2 → L3 自定义 TUI** 演进路线（中文宽字符排版稳、渲染丝滑）、常驻 Mac mini `launchd` 内存极低（~20–30 MB），且天然适配单 reducer 并发调度与 JSON-RPC/Unix Socket IPC。 |
