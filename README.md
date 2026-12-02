# tmux-agents

A tmux plugin for navigating active and recent Claude Code, OpenCode, and Codex coding agent sessions.

Provides:

- a popup navigator (`prefix + o`)
- one combined status pill covering all three tools
- optional per-tool status pills for Claude Code (󰚩), OpenCode (), and Codex (✦)
- push-based session tracking via a Go background server

## Features

- **Active view**: shows currently attached agent panes with live state (running, permission, idle)
- **Recent view**: ended sessions from all three tools, newest first, with one-key resume (`claude -r` / `opencode -s` / `codex resume`)
- **Status pill**: one combined indicator for all three tools in the tmux status line (independent per-tool pills are also available)
- **Push-based state**: Claude Code hooks, OpenCode SSE, and Codex hooks — no screen scraping
- **Shell wrappers**: `claude`, `opencode`, and `codex` shell functions shadow the real binaries for named session launch with automatic registration (`command <tool>` bypasses them)
- **Fallback discovery**: pane scanner finds sessions started without wrappers

## Requirements

| Dependency | Version | Purpose |
|---|---|---|
| `tmux` | >= 3.3 | popup UI |
| `bash` | >= 4 | plugin scripts |
| `fzf` | any | popup picker |
| `sqlite3` | any | state DB reads from picker |
| `go` | >= 1.26 | build server binary |
| `curl` | any | fzf live reload, wrapper registration |
| `claude` | any | Claude Code sessions |
| `opencode` | any | OpenCode sessions |
| `codex` | >= 0.130 | Codex sessions (lifecycle hooks; enabled by default) |
| `python3` | any | OpenCode wrapper auto-rename (optional) |

Linux is currently required (`/proc` for process inspection).

## Installation

### 1. Build and install the server

```bash
git clone https://github.com/moonstream-labs/tmux-agents.git \
  ~/.local/share/tmux/plugins/tmux-agents

# Build, install binary, set up systemd service
~/.local/share/tmux/plugins/tmux-agents/scripts/install.sh
```

### 2. Add Claude Code hooks

Merge the contents of `.claude/hooks.json` into your `~/.claude/settings.json`. These hooks allow the server to track Claude Code session state in real time.

### 2b. Add Codex hooks

`scripts/install.sh` prints a ready-to-merge `~/.codex/hooks.json` that points every
Codex lifecycle event at `scripts/codex-hook.sh`. Codex only supports command hooks,
so the shim forwards each event (received on stdin, plus the pane via `$TMUX_PANE`)
to the server. After merging, start Codex and run `/hooks` once to review and trust
the hook (or launch with `--dangerously-bypass-hook-trust`).

### 3. Source shell integration

Add to your `.zshrc` or `.bashrc`:

```bash
source ~/.local/share/tmux/plugins/tmux-agents/scripts/shell-integration.sh
```

This provides the `claude`, `opencode`, and `codex` wrapper functions.

### 4. Configure tmux

Add to `tmux.conf`:

```tmux
# With TPM
set -g @plugin 'moonstream-labs/tmux-agents'

# Or manual
run-shell ~/.local/share/tmux/plugins/tmux-agents/agents.tmux
```

### Status pill (manual composition, recommended)

One combined pill for all three tools:

```tmux
set -ag status-right "#($HOME/.local/share/tmux/plugins/tmux-agents/scripts/status_agents.sh)"
```

It shows the most urgent state present across every tool — a permission prompt,
then running, then idle sessions — and the number of sessions in that state.
Which tool a session belongs to is shown per row in the navigator picker.

To show a separate pill per tool instead, compose the per-tool scripts:

```tmux
set -ag status-right "#($HOME/.local/share/tmux/plugins/tmux-agents/scripts/status_opencode.sh)"
set -ag status-right "#($HOME/.local/share/tmux/plugins/tmux-agents/scripts/status_codex.sh)"
set -ag status-right "#($HOME/.local/share/tmux/plugins/tmux-agents/scripts/status_claude.sh)"
```

### Status pill (automatic append)

```tmux
set -g @agents-auto-status-right 'on'
```

Appends the combined pill to `status-right`.

## Usage

### Shell wrappers

The shell integration defines `claude`, `opencode`, and `codex` functions that
shadow the real binaries, adding server registration and an optional session
name. The name is optional — a bare invocation launches immediately and the
session is named from its own title (and any later `/rename`). Use
`command <tool>` to bypass a wrapper.

```bash
claude my-feature       # Launch Claude Code with name "my-feature"
claude                  # Launch immediately (named from its title)
claude -r auth-refactor # Resume a named Claude Code session

opencode trawl-dev      # Launch OpenCode with name on auto-assigned port
opencode                # Launch immediately (named from its title)

codex my-fix            # Launch Codex with display name "my-fix"
codex                   # Launch immediately (named from its title)
codex resume            # Resume a Codex session
codex login status      # Any subcommand runs exactly as typed
```

A leading word is taken as a name only for an interactive launch. Real
subcommands always reach the tool untouched, with nothing added and nothing
registered:

- **`codex`**: the wrapper asks the binary (`codex help <word>`, a few
  milliseconds), so new Codex subcommands need no change here. A word is a name
  only when it is not a subcommand and both stdin and stdout are a terminal;
  piped, redirected and scripted calls are never altered.
- **`claude`**: a fixed list in `scripts/shell-integration.sh`, because
  `claude help <word>` succeeds for any word. When a Claude Code release adds a
  command, add it to that list. The list includes three commands that
  `claude --help` does not show (`daemon`, `project`, `sandbox`), so those
  words cannot be session names.

`scripts/test-shell-integration.sh` checks all of this against stub programs,
in both zsh and bash. It starts no session and contacts neither the server nor
tmux, so it can be run at any time; run it after editing the wrappers.

The `claude` wrapper also injects `--dangerously-skip-permissions`
into every interactive launch. It adds nothing to a non-interactive call: print
mode (`-p` / `--print`), a call whose stdin or stdout is not a terminal, or
`--version` / `--help`. The `codex` wrapper leaves approvals at their default so the
permission pill stays meaningful (the pill shows Codex's own live session title; a
`codex <name>` wrapper name is used until Codex assigns one). All wrappers register
the session with the
background server automatically. Sessions started without the wrappers are
discovered by the pane scanner within ~5 seconds.

### Navigator picker

- Open: `prefix + o`
- Toggle views: left (Active) / right (Recent)
- Select: Enter
- Abort: Esc or Ctrl-c

Active rows show a tool glyph (󰚩, , or ✦), state indicator, session name, directory, and tmux session. Selecting navigates to the pane.

Recent rows show ended sessions from all tools (newest first) with their directory and age. Selecting one resumes it — Claude Code `claude -r <session_id>`, OpenCode `opencode -s <session_id>`, Codex `codex resume <session_id>` — in a **new window**, created in the tmux session you launched the picker from and opened in the session's recorded directory (falling back to your current directory if that path is gone). Navigation and resume target the client/session the popup was opened from, so they stay correct with multiple clients attached.

### Last-window toggle

`@agents-last-window-key` binds a "jump to the previously-focused window" toggle
that works **across sessions** — unlike tmux's built-in `last-window`, which only
remembers the last window *within* the current session. Opt-in (unset by default);
set it to a key to enable:

```tmux
set -g @agents-last-window-key 'a'   # prefix + a toggles to the last window, anywhere
```

It tracks focus via tmux hooks and ping-pongs between your two most recent windows
regardless of which session each lives in. Independent of the status server — no
server, DB, or pill involvement.

### Session navigation

`@agents-nav-prev-key` / `@agents-nav-next-key` bind keys that step **backward /
forward through the active agent sessions** — the same set the Active view shows —
jumping focus straight to each session's pane, no popup. Opt-in (unset by default):

```tmux
set -g @agents-nav-prev-key 'C-S-,'   # previous active session
set -g @agents-nav-next-key 'C-S-.'   # next active session
```

The ring is **stable**: sessions are ordered by tmux pane id (`%N`), so each keeps
its slot until its pane dies — independent of the Active view's priority/recency
display order. Navigation wraps at both ends, and when you're focused on a
non-agent pane it resumes from the last session you visited.

By default the keys bind in the **root** table (no prefix), firing before the
focused pane sees them — needed when the terminal emits a dedicated no-prefix key
for them. Set `@agents-nav-key-table` to `prefix` to bind under the prefix instead
(`prefix` + key), which never reaches the pane. Set `@agents-nav-indicator 'on'` to
flash `name (i/n)` on each step (off by default — the focus change is usually
feedback enough; `(i/n)` is the part the `%N` order doesn't otherwise surface).

### Sessions in another configuration directory

A Claude Code session started with `CLAUDE_CONFIG_DIR=<dir>` keeps its files
under `<dir>` instead of `~/.claude`. Such a session is followed like any other
when it runs in a tmux pane: the server reads the directory from the process
itself, so there is nothing to configure and no list of directories to keep.
Its name comes from `claude -n <name>` or `/rename`. It still needs the hooks
from step 2 in its own settings for its state to update, and it is not added
to the Recent list when it ends (Recent resumes from `~/.claude`).

`scripts/test-claude-config-dir.sh` checks this end to end with stand-in
processes, in a separate tmux server and against a test build of the server on
its own port, so it is safe to run beside live sessions.

### Session naming

- At launch (optional): `claude my-name`, `opencode my-name`, or `codex my-name`
  sets an initial name. Omit it and the session is named from its own title.
- Mid-session renames/auto-titles are reflected for all three: Claude Code via
  fsnotify on the session JSONL, OpenCode via SSE `session.updated`, and Codex by
  reading its live session title from `~/.codex/state_*.sqlite` — the same value
  `codex resume` shows — refreshed ~every 5s. A `codex <name>` wrapper name is used as
  the label until Codex assigns its own title.

## Configuration

Set options before TPM initialization.

```tmux
set -g @agents-popup-key 'o'
set -g @agents-last-window-key 'a'   # toggle to last-focused window across sessions (default: unset)
set -g @agents-nav-prev-key 'C-S-,' # step to previous active session (default: unset)
set -g @agents-nav-next-key 'C-S-.' # step to next active session (default: unset)
set -g @agents-popup-width '70%'
set -g @agents-popup-height '50%'
set -g @agents-popup-border 'rounded'
set -g @agents-popup-bg '#080909'
set -g @agents-popup-fg '#dadada'
set -g @agents-auto-status-right 'off'
```

| Option | Default | Description |
|---|---|---|
| `@agents-popup-key` | `o` | Popup launcher key (with prefix) |
| `@agents-last-window-key` | _(unset)_ | Toggle to the previously-focused window across sessions (with prefix); empty = no binding |
| `@agents-nav-prev-key` | _(unset)_ | Step to the previous active session, stable `%N` order; empty = no binding |
| `@agents-nav-next-key` | _(unset)_ | Step to the next active session; empty = no binding |
| `@agents-nav-key-table` | `root` | Key table for the nav keys: `root` (no prefix) or `prefix` |
| `@agents-nav-indicator` | `off` | Flash `name (i/n)` on navigation |
| `@agents-popup-width` | `70%` | Popup width |
| `@agents-popup-height` | `50%` | Popup height |
| `@agents-popup-border` | `rounded` | Popup border style |
| `@agents-popup-bg` | `#080909` | Popup background |
| `@agents-popup-fg` | `#dadada` | Popup foreground |
| `@agents-auto-status-right` | `off` | Auto-append the combined status pill |

Internal options (managed by the server):

- `@agents-claude-pill` — Claude Code state and count
- `@agents-opencode-pill` — OpenCode state and count
- `@agents-codex-pill` — Codex state and count
- `@agents-gen` — generation counter for picker reload
- `@agents-server-ts` — server heartbeat
- `@agents-nav-cursor` — `%N` of the last-navigated session (the nav ring cursor; set by the nav keys)

Environment variables:

- `TMUX_AGENTS_SERVER` — server URL (default: `http://127.0.0.1:7077`)
- `AGENTS_STATE_DIR` — state directory (default: `/tmp/tmux-agents-<uid>`)

## Architecture

See `docs/IMPLEMENTATION.md` for full details.

## Troubleshooting

- **Popup doesn't open**: verify keybind with `tmux show-options -g | grep @agents-popup-key`
- **No rows in picker**: check server health with `curl http://127.0.0.1:7077/healthz`
- **Pill missing**: ensure `status_agents.sh` (or the per-tool scripts) is in `status-right`
- **Sessions not appearing**: check `systemctl --user status tmux-agents` and server logs via `journalctl --user -u tmux-agents`
- **Claude sessions unnamed**: sessions started without the `claude` wrapper have no name until `/rename` is used

## License

MIT (see `LICENSE`).
