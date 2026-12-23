# rex-bots

**Low-attention-tax coding agent orchestrator and L2 Bubble Tea dashboard for [Rex](https://rex.sh), powered by `agy` ACP.**

`rex-bots` brings the local-first, BYOS-subscription automation skeleton of **Orca Bots** together with the low-attention-tax coordination discipline of **MiniMax Code · Bunny** — compiled into a single Go binary that integrates natively with Rex sessions, Rex Remote (Mac & iOS), OSC 7501 status badges, and `leaf`.

---

## Core Design & Features

- **Single Chief Entry, Isolated Parallel Workers**: One Chief Coordinator manages Spaces, a non-destructive `working_state` ledger, and a unified `Needs You` queue; code edits are delegated to up to **4 concurrent isolated Git worktree workers** (`agy acp --stdio --process-per-session --sandbox`) with APFS clone-copy support for ignored dependency dirs.
- **Structured `Needs You` & Deterministic Guardrails**: Workspace-local `PreToolUse` guardrails (injected via `.git/info/exclude` for zero `git status` pollution) intercept irreversible remote Git/GH writes (`git push`, `git merge`, `git rebase`, `git reset --hard`, `git clean -fd`, `gh pr merge`, `gh issue/pr comment`), sensitive paths (`~/.ssh`, `~/.aws`, `~/.gnupg`, `~/.config/rex`, `~/.gemini`, `~/.local/share/rex-bots`), `rm -rf /`, `sudo`, and non-allowlisted external HTTP writes — escalating cleanly through ACP `session/request_permission` instead of brittle PTY screen scraping.
- **Independent Verification Hard-Lock**: Before closing an item, Chief dispatches an independent reviewer (`review_locked=1`) that evaluates the goal, criteria, and worktree diff without seeing the worker's internal dialogue; `item close` is hard-rejected until a verdict is claimed.
- **Out-of-the-Box Rex & Rex Remote Integration**:
  - `rex-bots rex install` installs a managed Rex plugin block (matching `leaf rex install` style) with automatic Rex Remote fallback via `rex.exec.session`;
  - `rex-bots up` auto-starts the detached background daemon and sets up the `bots` Rex session with a 42% / 58% split (**L2 Bubble Tea Board** on the left + **Chief `agy` pane** on the right);
  - Seamless `Step in` (`session/close` followed by `agy --conversation <id>`), `Hand back`, and `leaf review` / `leaf plan` workflows.
- **Single-Source Declarative Board Keymap**: Press `?` anywhere in `rex-bots ui` to open the live help overlay generated directly from the declarative keymap registry (`internal/tui/keymap.go`), staying permanently in sync with key dispatch and the responsive footer.
- **SQLite Single Source of Truth**: All Spaces, `working_state`, Items, Dispatches, Pending Permissions, and Token/Attention metrics live in `~/.local/share/rex-bots/state.sqlite` (overridable via `REX_BOTS_HOME`).

---

## Requirements

- macOS or Linux with **Go 1.27+** (or compatible Go toolchain)
- [`agy`](https://antigravity.google) (`1.6.2+`) for ACP worker sessions and Chief TUI
- [Rex](https://rex.sh) (`1.0.2+`) for workspace layout, OSC 7501 badges, and Rex Remote
- Optional: `leaf` (`0.22+`) for interactive branch diff and plan reviews

---

## Build & Install

```bash
go build -o ~/.local/bin/rex-bots ./cmd/rex-bots
```

Ensure `~/.local/bin` is in your `PATH`.

---

## Quick Start

1. **Initialize local runtime home** (does not touch `~/.config/rex` or `~/.gemini`):
   ```bash
   rex-bots init
   ```

2. **Install the managed Rex plugin & keybindings** (mirrors `leaf rex install`, cleanly removable with `rex-bots rex uninstall`):
   ```bash
   rex-bots rex install
   ```
   Default Rex keybindings (omit with `--no-keys`, inspect with `rex-bots rex status`):
   - `alt+cmd+b` — Open global `Needs You` inbox (`rex.ui.pick`)
   - `alt+cmd+g` — Jump to the `bots` session (auto-starting daemon & workspace if needed)
   - `alt+cmd+t` — Toggle floating `rex-bots ui` board

3. **Start daemon & open the `bots` workspace**:
   ```bash
   rex-bots up
   ```
   Background daemon autostart (`--autostart=true`) is enabled by default for `ui`, `chief`, `inbox`, `decide`, `step-in`, `hand-back`, `review`, and `chief-ctl` (disable with `--autostart=false`).

4. **Check status or stop cleanly**:
   ```bash
   rex-bots status
   rex-bots down
   ```

---

## L2 Dashboard Controls (`rex-bots ui`)

Press **`?`** inside the board to toggle the complete in-panel shortcut reference (`Esc` or `?` to close). Common actions:

| Key | Action |
| :--- | :--- |
| `j` / `k` / `↑` / `↓` | Move selection |
| `Tab` / `Shift+Tab` | Switch focus between Spaces and Main Board (wide screen) |
| `[` / `]` | Cycle active Space filter |
| `a` / `d` | Approve / Deny selected `Needs You` item or permission |
| `l` | Open `leaf review` / `leaf plan` for selected item |
| `s` / `h` | `Step in` (interactive `agy`) / `Hand back` to daemon |
| `r` | Refresh snapshot |
| `?` | Toggle full shortcut help overlay |
| `q` | Quit board |

---

## Architecture & Testing

```text
cmd/rex-bots/          # Single binary CLI (up/down/status/init/rex/daemon/ui/chief/inbox/decide/chief-ctl/guard-hook)
internal/config/       # REX_BOTS_HOME runtime paths & <95B Unix socket guard
internal/store/        # SQLite WAL single source of truth (7 tables, optimistic locks, review hard-lock)
internal/harness/      # HarnessAdapter contract + agy 1.6.2 ACP stdio JSON-RPC client (json.RawMessage IDs)
internal/guard/        # Deterministic command/path rule engine, fenceQuotedText, PreToolUse hooks
internal/worktree/     # Isolated git worktree lifecycle, APFS clone-copy, .git/info/exclude guard injection
internal/ipc/          # Local Unix socket NDJSON JSON-RPC 2.0 server/client & EventHub
internal/orchestrator/ # 4-slot scheduler, Bunny working_state injection, Triage, AttentionRouter
internal/rexbridge/    # Single persistent Lua observer, OSC 7501 emitter, bots workspace & PTY guard
internal/tui/          # Bubble Tea L2 dashboard + single-source keymap registry (L3 chat slot ready)
assets/                # Embedded Chief/Worker/Rex Lua templates
test/e2e/              # End-to-end verification suite (default + REX_BOTS_LIVE_E2E=1)
```

Run the full test suite with the race detector:

```bash
go test -race -count=1 ./...
go vet ./...
```

Optional live integration tests (require a local authenticated `agy` installation; automatically clean up temporary repos and delete created test conversations):

```bash
REX_BOTS_LIVE_ACP=1 go test -v -race ./internal/harness/agyacp/...
REX_BOTS_LIVE_E2E=1 go test -v -race ./test/e2e/...
```

---

## Design Documents

- [DESIGN.md](./DESIGN.md) — Phase 0 architecture, SQLite schema, IPC & RexBridge contracts
- [FEASIBILITY_REPORT.md](./FEASIBILITY_REPORT.md) — Feasibility study, Orca Bots × Bunny design synthesis, and acceptance assertions
- [SPIKE_ACP_REPORT.md](./SPIKE_ACP_REPORT.md) — Live `agy 1.6.2` ACP wire protocol findings and pitfalls
- [FEASIBILITY_BRIEF.md](./FEASIBILITY_BRIEF.md) — Initial Phase 0 scoping brief

---

## License

[MIT](./LICENSE)
