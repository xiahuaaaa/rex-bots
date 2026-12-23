# `rex-bots` 第一阶段可行性调研 Brief

> **阶段硬边界**：本轮**仅做只读可行性调研与架构评估**，产出分析报告 `FEASIBILITY_REPORT.md`（中文）放在当前目录（`<repo>`）。
> **刻意不做**：本轮**不写业务实现代码**，**不修改** `~/.config/rex/`、任何已安装 CLI/agent 的全局配置、或任何其他 Rex pane/session；不对现有仓库创建真实 worktree 或发外网写操作。

---

## 1. 背景与核心问题

我们希望在 **Rex 终端工作区** 中探索一个面向个人高频研发工作流的 **`rex-bots`** 方案。目标不是机械照搬一个终端版 GUI，而是把两套最新思想融合起来，做一次诚实、落地导向的可行性评估：

1. **Orca Bots（`stablyai/orca`）的产品骨架**：
   - 复用本机已有 CLI 订阅（BYOS，如 `agy` / `claude` / `codex`），不引入按席位或 Token 加价；
   - 每个 Bot 拥有独立目录、人设与长期记忆（`SOUL.md` / `MEMORY.md` + 定期记忆整理）、独立权限与安全/防注入护栏；
   - 支持外部触发（IM 聊天、Cron 定时、Webhook、Issue/CI 事件等）；
   - 代码修改类任务派发到独立 Git Worktree 隔离执行，关键节点暂停在 `Needs You` 等待人类决策，且人类随时可切入原工作区接管。
2. **MiniMax Code · Bunny（*Harness Engineering for Agent Efficiency*, `arXiv:2612.13801`）的反向约束**：
   - 警惕把工程复杂性转嫁成 **“人类注意力税（Human Attention Tax）”**——避免多 Bot、多 Worktree 反而迫使人类在十几个 Rex tab、一堆琐碎审批和多个聊天串里疲于奔命地监工；
   - 吸收 **Bunny Coordinator（单一长驻 AI Chief / 总账本）** 与 **Attention / Token / Leverage 三层效率框架**：人尽量只与统一的高层入口交互，由强模型统筹拆解、监督并行隔离工作线、做内部交叉核验与信息压缩，把对人类的打扰（`Needs You`）严格收敛到少数真正高杠杆的决策门控。

---

## 2. 宿主环境与目标受众

- **受众**：个人高频工程工作流（非大众 SaaS / 非团队多租户），以 **`agy`（当前本机 `1.6.2`）为主力**，兼顾 `claude`、`codex`；终端工作区为 **Rex**（已安装 `leaf` 用于 Diff / Markdown Plan Review）。
- **基础设施**：本机为常开 Mac mini（24 GB RAM），且已有可复用外网入口能力（Tailscale / VPS / Cloudflare Tunnel），同时涉及需要对接内网或私有流程（如 Jira / 私有 Git / 本地定时巡检）与移动端/IM 触达（飞书 / Telegram）的现实需求。

---

## 3. 必查的一手调研源（基于证据，不凭印象拍脑袋）

1. **Orca Bots 官方一手文档与机制**：
   - `stablyai/orca` 仓库下的 `docs/site/content/docs/bots/{index,use-cases,connectors,security}.mdx` 及相关架构实现（重点看其 Bot 目录/记忆、Worktree Worker 派发、Needs You、防注入与权限模型）。
2. **MiniMax Code / Bunny 一手论文与仓库**：
   - `arXiv:2612.13801`（*MiniMax Code: Harness Engineering for Agent Efficiency*）及开源仓库中 Bunny Coordinator、注意力效率（Attention Efficiency）、非对称协同（强协调者 + 廉价/并行执行者）、`/space` 多工作线与 Leverage 沉淀机制。
3. **本机实测 Rex 原语与局限**：
   - 实测本机 `rex` CLI、`rex __internal skill`、`rex actions`、Lua API、事件流（`rex events`）、OSC 7577 恢复、浮动 pane/picker、远程 host 能力边界。
4. **本机实测可控 Agent 接口**：
   - 重点实测 `agy 1.6.2`（`agy server`、`agy agentview`、`ConversationService`、headless `-p --output-format stream-json`、hooks、`--remote-control`、`--hub`）以及 `claude`、`codex` 的非交互/状态探测/人工接管契约（特别是：**如何准确无误地检测一个运行中/挂起中的 agent 处于 `Working` / `Idle` / `Needs You` 状态，而不靠脆弱的屏幕正则猜**）。
5. **Rex 社区现有相近项目踩坑盘点**：
   - 核查 `beejmaxx/awesome-rex` 中最相关的几个项目（如 `m01n-digital/ah01`、`jacobabahn/bullpen`、`milesquarecomputerco/alto`、`arrokh/rex-tg`、`daehyeok/agyscope`、`vanducng/rexboard`），提炼可复用模式与已暴露的死胡同。

---

## 4. `FEASIBILITY_REPORT.md` 必须回答的关键问题

请输出结构清晰、结论直接、有证据支撑的调研报告，覆盖以下 6 部分：

1. **核心结论（Go / Conditional Go / No-Go）**：一句话判断在 Rex 中构建“Orca Bots × Bunny 低注意力税”融合体的真实可行性与 ROI；与直接使用 `stablyai/orca` 或 `agy 1.6.2` 原生能力（`agy server` + `agentview` + `/schedule` + `/remote-control`）相比，自建的**不可替代增量**到底是什么。
2. **Orca Bots × Bunny 融合设计张力拆解**：
   - 两者哪里天然互补，哪里存在本质冲突（例如：多 Bot 独立人格 vs 单一 AI Chief 总账本；可见终端随时接管 vs 隐藏执行细节降噪）；
   - 给出一套清晰的自洽设计原则（如何量化/控制“人类注意力税”，哪些交互必须静默自治，哪些才允许升级为 `Needs You`）。
3. **分模块可行性矩阵**（标注 🟢 高可行 / 🟡 有条件可行及代价 / 🔴 硬边界不建议做）：
   - Bot 状态机与记忆层（`SOUL.md` / `MEMORY.md` / 夜间整理）
   - 统一入口与非对称编排层（Coordinator vs Worktree Worker 生命周期）
   - 状态可观测性与 `Needs You` 精准捕获（按 `agy` / `claude` / `codex` 逐一核验真实协议，不糊弄）
   - 触发与移动端触达层（Telegram Topics / 飞书长连接 / Cron / 自建 Webhook）
   - Rex 界面与人工接管层（浮动面板、一键跳转 pane、与 `leaf` / `agy agentview` 的配合）
   - 安全、权限与 Prompt 注入防线（外部不可信消息进入本机 CLI 的最小权限与审批门控）
4. **推荐的极简架构草案（只定边界与契约，不写实现代码）**：
   - 明确组件划分（Daemon vs Rex Lua 插件 vs 本地数据目录）、状态流转和单一真源；
   - 明确写出**刻意不做什么**（防止做成又重又脆的“终端版 Electron”）。
5. **MVP 切分与验证里程碑**：
   - 若决定开工，最小端到端闭环（Phase 0 / MVP）是什么、验证成功的可观测标准是什么、预计工程量与最高技术风险点（Top 3 踩坑预警）。
6. **需要用户拍板的关键设计决策（3–5 个具体选择题）**：
   - 列出调研后仍需人类拍板的取舍（如默认主入口形态、首接 IM 渠道、首阶段只深度支持 `agy` 还是同步多 CLI 等），方便下一步直接决策。
