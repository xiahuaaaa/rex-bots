<div align="center">

# rex-bots

**Run up to 4 parallel coding agents in isolated Git worktrees — and only get interrupted when a human decision actually matters.**

[![English](https://img.shields.io/badge/lang-English-blue.svg)](./README.md)
[![简体中文](https://img.shields.io/badge/lang-%E7%AE%80%E4%BD%93%E4%B8%AD%E6%96%87-red.svg)](./README.zh-CN.md)
[![Go Version](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go&logoColor=white)](./go.mod)
[![Release](https://img.shields.io/github/v/release/xiahuaaaa/rex-bots?include_prereleases&label=release)](https://github.com/xiahuaaaa/rex-bots/releases)
[![License: MIT](https://img.shields.io/badge/License-MIT-green.svg)](./LICENSE)

[English](./README.md) | [简体中文](./README.zh-CN.md)

</div>

---

<div align="center">

![rex-bots L2 Bubble Tea Board, Chief pane, one-key Needs You approval, and interactive Step-in demo](./docs/assets/demo.gif)

*L2 Bubble Tea Board + Chief pane in [Rex](https://rex.sh) — approve `Needs You` requests in one keystroke (`a`), inspect diffs in `leaf` (`l`), or `Step in` (`s`) for live takeover.*

</div>

---

## Why `rex-bots`? (Raw Multi-Pane CLIs vs. `rex-bots`)

Running multiple terminal agents by hand turns you into a full-time babysitter. `rex-bots` compiles a local-first Chief Coordinator, worktree isolation, deterministic guardrails, and an L2 [Bubble Tea](https://github.com/charmbracelet/bubbletea) board into a **single Go binary** built natively for [Rex](https://rex.sh) and Rex Remote (Mac & iOS).

| Dimension | Raw Multi-Pane Agent CLIs | `rex-bots` |
| :--- | :--- | :--- |
| **Attention Tax** | Constant terminal polling across noisy panes | **L0 / L1 / L2 routing**: quiet background workers, OSC 7501 status badges, and a single `Needs You` queue (summary ≤ 300 chars) |
| **Branch Collisions** | Agents overwrite each other's files and dirty `git status` | **Up to 4 isolated Git worktrees** with APFS clone-copy for ignored dependency dirs; main checkout stays 100% clean |
| **Trust & Safety** | Unchecked shell commands or noisy global prompt hacks | **Zero-pollution `PreToolUse` guardrails** injected via `.git/info/exclude`; blocks destructive Git/GH writes, sensitive paths, and unsafe HTTP |
| **Quality Control** | Self-grading agents mark broken work as done | **`review_locked=1` independent review**: an isolated reviewer verifies goal, criteria, and diff before `item close` is allowed |
| **Human Takeover** | Copy-pasting context between tabs or killing sessions | **One-key `Step in` (`s`) / `Hand back` (`h`)** natively inside Rex and Rex Remote without losing session state |

---

## Supported Agent CLIs (BYOS — Bring Your Own Subscription)

Use your existing local CLI subscriptions with zero proxy lock-in through the pluggable `HarnessAdapter` interface:

| Agent CLI | Harness | Protocol / Transport | Guardrails (`PreToolUse` / Policy) | `Step in` Takeover |
| :--- | :--- | :--- | :--- | :--- |
| `claude` | [Claude Code](https://docs.anthropic.com/en/docs/claude-code) | Stream-JSON / CLI Adapter | Deterministic command & path policy | Interactive CLI resume |
| `codex` | [Codex CLI](https://github.com/openai/codex) | Exec JSON / CLI Adapter | Deterministic command & path policy | Interactive CLI resume |
| `gemini` | [Gemini CLI](https://github.com/google-gemini/gemini-cli) | ACP / CLI Adapter | `.git/info/exclude` hook + policy | Interactive CLI resume |
| `opencode` | [OpenCode](https://opencode.ai) | ACP / Local Server Adapter | Deterministic command & path policy | Interactive CLI resume |
| `agy` | [Antigravity](https://antigravity.google) | Native ACP (`--stdio`) | `.git/info/exclude` `PreToolUse` + ACP permission callback | Native `agy --conversation <id>` |

---

## Install in 2 Commands

### 1. Install the binary

```bash
# macOS / Linux via Homebrew (recommended)
brew install xiahuaaaa/tap/rex-bots

# Or install directly with Go 1.27+
go install github.com/xiahuaaaa/rex-bots/cmd/rex-bots@latest
```

### 2. Wire up Rex and launch

```bash
rex-bots rex install && rex-bots up
```

Verify your environment, Rex integration, and agent CLIs at any time:

```bash
rex-bots doctor
```

<details>
<summary><strong>Rex Command Palette actions, opt-in keybindings &amp; lifecycle commands</strong></summary>

By default, `rex-bots rex install` registers Command Palette actions (`Rex Bots: Needs You Inbox`, `Rex Bots: Go to bots Session`, `Rex Bots: Toggle Board`) and **binds zero shortcut keys**.

To opt in to default shortcuts, run `rex-bots rex install --with-keys` (or pass `--inbox-key`, `--goto-key`, `--toggle-key` individually; `--no-keys` is kept for backwards compatibility):

- `alt+cmd+b` — Open global `Needs You` inbox (`rex.ui.pick`)
- `alt+cmd+g` — Jump to the `bots` Rex session (42% L2 Board / 58% Chief pane)
- `alt+cmd+u` — Toggle floating `rex-bots ui` board
- `rex-bots status` / `rex-bots down` — Inspect daemon & workers, or stop cleanly
- `rex-bots rex uninstall` — Cleanly remove the managed Rex plugin block

</details>

---

## L2 Dashboard Controls (`rex-bots ui`)

Press **`?`** anywhere inside `rex-bots ui` to open the live shortcut overlay generated directly from `internal/tui/keymap.go`:

| Key | Action | Key | Action |
| :--- | :--- | :--- | :--- |
| `j` / `k` / `↑` / `↓` | Move selection | `a` / `d` | Approve / Deny `Needs You` item |
| `Tab` / `[` `]` | Switch pane / cycle Space | `l` | Open diff or plan in `leaf` |
| `s` / `h` | `Step in` / `Hand back` | `m` / `p` | Local FF merge / Push & create PR |
| `c` / `r` | Focus Chief / Refresh | `?` / `q` | Toggle shortcut overlay / Quit |

---

## Optional macOS iMessage Channel (Off by Default)

`rex-bots` includes an **optional, macOS-only** attention channel for triaging `Needs You` items while away from your desk. It is **disabled by default** (`imessage.enabled: false`) — unless you explicitly enable it and set `self_handle`, `rex-bots` never reads `chat.db` or invokes `Messages.app`.

- **What it reads**: When enabled on macOS, the daemon opens `~/Library/Messages/chat.db` **read-only** (requires granting **Full Disk Access** to the terminal/process running `rex-bots`) and strictly filters queries to your configured `self_handle` self-chat thread. Conversations with other contacts are never read.
- **How it sends & receives**: Outbound notifications are sent via `Messages.app` (`osascript`) exclusively to `self_handle` (any other recipient fails closed) with a `[rex-bots]` prefix and body-hash echo suppression, and only after desktop idle time exceeds `idle_threshold_sec` (default `600`). Inbound replies or Tapbacks (e.g. 👍 approve / 👎 deny) in your self-chat are polled from `chat.db` to resolve `Needs You` items.
- **Configuration** (`~/.local/share/rex-bots/config.json`, mode `0600`):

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

- **Inspect & diagnose** (all read-only by default):
  - `rex-bots channel status` — Show channel enabled/health state (never autostarts the daemon)
  - `rex-bots channel doctor` — Read-only check of `self_handle`, Full Disk Access / `chat.db`, and `osascript` without sending any message
  - `rex-bots channel test` — Dry-run validation by default (`--dry-run=true`); pass `--dry-run=false` to send a real test message to `self_handle`

---

## Documentation & Deep Dives

- **Architecture & Contracts**: [DESIGN.md](./DESIGN.md) — SQLite WAL single source of truth, IPC JSON-RPC 2.0, worktree lifecycle, and RexBridge design
- **Distribution & Launch Kit**: [docs/DISTRIBUTION.md](./docs/DISTRIBUTION.md) — Homebrew Tap setup, `awesome-rex` & Rex Plugins Marketplace submission kit, and release checklist
- **Terminal Demo Script**: [docs/demo.tape](./docs/demo.tape) — [Charmbracelet VHS](https://github.com/charmbracelet/vhs) script to regenerate `docs/assets/demo.gif`
- **Engineering Notes**: [FEASIBILITY_REPORT.md](./FEASIBILITY_REPORT.md) · [SPIKE_ACP_REPORT.md](./SPIKE_ACP_REPORT.md)

---

## Acknowledgements

`rex-bots` draws architectural inspiration from **Orca Bots** (local-first, BYOS automation skeleton) and **MiniMax Code · Bunny** (low-attention-tax coordination, `working_state` ledger, and Spaces discipline), unified into a single Go binary for the [Rex](https://rex.sh) ecosystem.

## License

[MIT](./LICENSE)
