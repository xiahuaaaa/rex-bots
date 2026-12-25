# `rex-bots` Ecosystem Distribution & Launch Kit

Ready-to-use submission copy, metadata, and release checklists for launching `rex-bots` across GitHub, Homebrew, [Rex Plugins Marketplace](https://rexpluginmarketplace.com/), and [beejmaxx/awesome-rex](https://github.com/beejmaxx/awesome-rex).

---

## 1. `beejmaxx/awesome-rex` PR Entry

### Suggested Category
- **Plugins & Integrations** (or **AI & Agent Workflows**, if present in `awesome-rex`)

### Markdown Bullet (Copy-Paste Ready)
```markdown
- [rex-bots](https://github.com/xiahuaaaa/rex-bots) — Local-first coding agent orchestrator & L2 Bubble Tea board for Rex. Runs up to 4 parallel BYOS coding agents (`claude`, `codex`, `gemini`, `opencode`, `agy`) in isolated Git worktrees with zero-pollution `PreToolUse` guardrails, OSC 7501 status badges, independent review hard-locks, and one-key `Step in` / `Hand back` takeover across Rex & Rex Remote.
```

### PR Title & Description Template
- **Title**: `Add rex-bots (parallel coding agent orchestrator & L2 board)`
- **Body**:
  ```markdown
  Adds [rex-bots](https://github.com/xiahuaaaa/rex-bots) — a single-binary Go orchestrator and Bubble Tea L2 dashboard built natively for Rex & Rex Remote.

  **Highlights**:
  - Managed Rex Lua plugin via `rex-bots rex install` (Command Palette only by default; opt-in shortcuts via `--with-keys`; cleanly removable with `rex-bots rex uninstall`)
  - Up to 4 isolated Git worktree workers with APFS clone-copy and `.git/info/exclude` `PreToolUse` guardrails
  - OSC 7501 `Needs You` status badges + global `rex.ui.pick` inbox (Command Palette or opt-in `alt+cmd+b`)
  - One-key `Step in` / `Hand back` takeover and `leaf` diff/plan review integration
  ```

### Submission Checklist
- [ ] Fork `beejmaxx/awesome-rex` and place entry in alphabetical order under the matching section
- [ ] Verify link returns HTTP 200 and `README.md` hero demo GIF is live
- [ ] Confirm `v0.1.0` GitHub Release and Homebrew formula are published before opening the PR

---

## 2. Rex Plugins Marketplace (`rexpluginmarketplace.com`)

### Listing Metadata
| Field | Value |
| :--- | :--- |
| **Plugin Name** | `rex-bots` |
| **Tagline** | Run up to 4 parallel coding agents in isolated Git worktrees — only get interrupted when a human decision matters. |
| **Repository URL** | `https://github.com/xiahuaaaa/rex-bots` |
| **License** | `MIT` |
| **Category** | `AI Agents` / `Workflow Automation` |
| **Tags** | `agents`, `git-worktree`, `bubbletea`, `osc-7501`, `rex-remote`, `byos`, `guardrails` |
| **Supported Platforms** | `macOS (arm64, amd64)`, `Linux (arm64, amd64)` |
| **Media Asset** | `docs/assets/demo.gif` (15–20s VHS recording of `doctor`, L2 Board, `Needs You` approval, and `?` help overlay) |

### Install Snippet (Copy-Paste Ready)
```bash
# 1. Install rex-bots
brew install xiahuaaaa/tap/rex-bots

# 2. Install managed Rex plugin (Command Palette only by default; pass --with-keys for shortcuts) & launch
rex-bots rex install && rex-bots up

# 3. Verify setup
rex-bots doctor
```

### Opt-In Managed Keybindings (`rex-bots rex install --with-keys`)
By default, `rex-bots rex install` binds **no shortcut keys** and only registers actions in the Rex Command Palette. Pass `--with-keys` to opt in to the recommended shortcut set (or bind individual keys via `--inbox-key`, `--goto-key`, `--toggle-key`):

- `alt+cmd+b` — Open global `Needs You` inbox (`rex.ui.pick`)
- `alt+cmd+g` — Jump to the `bots` Rex session (42% L2 Board / 58% Chief pane)
- `alt+cmd+u` — Toggle floating `rex-bots ui` board

*(Cleanly removable at any time via `rex-bots rex uninstall`; `--no-keys` remains accepted for backwards compatibility.)*

---

## 3. Homebrew Tap Setup (`xiahuaaaa/homebrew-tap`)

GoReleaser automatically publishes `Formula/rex-bots.rb` to `xiahuaaaa/homebrew-tap` on every `v*` tag push. Complete this one-time setup before tagging `v0.1.0`:

1. **Create the Tap Repository**:
   - Create a public GitHub repository named `xiahuaaaa/homebrew-tap` initialized with a `main` branch and a short `README.md`.
2. **Create a Fine-Grained Personal Access Token**:
   - Scope it **only** to `xiahuaaaa/homebrew-tap` with `Contents: Read and write` permission.
   - Add it to `xiahuaaaa/rex-bots` → **Settings → Secrets and variables → Actions** as `HOMEBREW_TAP_GITHUB_TOKEN`.
3. **Verify Formula Installation After Release**:
   ```bash
   brew update
   brew install xiahuaaaa/tap/rex-bots
   rex-bots --version
   brew test xiahuaaaa/tap/rex-bots
   ```

---

## 4. First `v0.1.0` Tag Release Checklist

### Pre-Tag Verification
- [ ] All Wave 1 & Wave 2 PRs merged into `main`
- [ ] `docs/assets/demo.gif` recorded via `vhs docs/demo.tape` and committed (optimized < 5 MB)
- [ ] Local quality gates pass cleanly:
  ```bash
  go test -race -count=1 -mod=readonly ./...
  go vet ./...
  go build -mod=readonly ./...
  ```
- [ ] Privacy & secret scan passes with zero matches (no personal paths, emails, tokens, or local configs)
- [ ] Dry-run GoReleaser locally:
  ```bash
  goreleaser check
  goreleaser release --snapshot --clean
  ```

### Tag & Publish
```bash
git checkout main && git pull --ff-only
git tag -a v0.1.0 -m "v0.1.0: Initial public release of rex-bots"
git push origin v0.1.0
```

### Post-Release Verification
- [ ] Confirm `.github/workflows/release.yml` succeeds and uploads all 4 platform archives (`darwin`/`linux` × `amd64`/`arm64`) + `checksums.txt`
- [ ] Confirm `xiahuaaaa/homebrew-tap` receives the updated `Formula/rex-bots.rb` commit
- [ ] Test fresh install via `brew install xiahuaaaa/tap/rex-bots && rex-bots doctor`
- [ ] Submit PR to `beejmaxx/awesome-rex` and submit listing to `rexpluginmarketplace.com`
