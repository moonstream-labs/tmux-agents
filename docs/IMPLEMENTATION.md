# Implementation Notes

## 1. Runtime Topology

`tmux-agents` has four components:

1. **`agents.tmux`** — TPM entrypoint. Installs keybinding, ensures server is running, optionally appends status modules.

2. **Go status server** (`server/`) — Background HTTP server on `127.0.0.1:7077`. Receives push events from all three tools, maintains state DB, publishes tmux signaling options. Runs as systemd user service.

3. **`scripts/_navigator_picker.sh`** — Renders Active/Recent views from state DB. Hosts interactive fzf picker. Routes selection actions per tool.

4. **Status pill scripts** — `status_claude.sh` (󰚩), `status_opencode.sh` (), and `status_codex.sh` (✦). Read per-tool pill options. `status_agents.sh` folds the three into one combined pill and is what auto-append mode adds.

## 2. Go Server Architecture

### Goroutine Layout

```
main
 ├─ net/http.ListenAndServe
 │   POST /claude/hook         (Claude Code hook receiver)
 │   POST /claude/register     (pre-registration from claude wrapper)
 │   POST /opencode/register   (instance registration from opencode wrapper)
 │   GET  /opencode/port       (port assignment)
 │   POST /codex/hook          (Codex hook receiver, via shim)
 │   POST /codex/register      (pre-registration from codex wrapper)
 │   GET  /healthz
 │
 ├─ claude.TitleWatcher        (fsnotify on <config dir>/projects/*/*.jsonl: ~/.claude always,
 │                              plus the config dir of every bound session)
 ├─ claude.ScanActiveSessions  (startup: scan ~/.claude/sessions/*.json)
 ├─ tmux.RunScanner            (periodic 5s: pane discovery + target assignment)
 ├─ [per OC instance] sse.Client (GET /event on OpenCode server)
 ├─ heartbeat ticker           (1s: write @agents-server-ts)
 └─ pending prune ticker       (30s: remove stale pre-registrations and silent pane-less sessions)
```

### State Flow

All state mutations from any goroutine call `state.Reconciler.Reconcile()`, which holds a `sync.Mutex` and:

1. Collects `ActivePanes()` from all registered providers (Claude, OpenCode, Codex stores)
2. Collects recent (ended) sessions from the shared `Recents` ring
3. Computes per-tool pill values: `permission|N` > `running|N` > `active|N` > `idle|0`
4. Compares pills with previous — if changed: writes DB snapshot, bumps `@agents-gen`, sets pill options, refreshes tmux clients

### State DB Schema

SQLite at `/tmp/tmux-agents-<uid>/state.db`, WAL mode:

```sql
CREATE TABLE panes (
  target     TEXT PRIMARY KEY,
  tool       TEXT NOT NULL,      -- 'claude' | 'opencode' | 'codex'
  state      TEXT NOT NULL,      -- 'idle' | 'running' | 'permission' | 'unknown'
  session_id TEXT,
  name       TEXT,
  dir        TEXT,
  updated    INTEGER,
  host       TEXT NOT NULL DEFAULT 'local'
);

CREATE TABLE recent (
  tool         TEXT NOT NULL,
  session_id   TEXT NOT NULL,
  name         TEXT,
  dir          TEXT,
  updated      INTEGER,
  host         TEXT NOT NULL DEFAULT 'local',
  tmux_session TEXT,
  PRIMARY KEY(tool, session_id, host)
);

CREATE TABLE session_names (   -- persistent name cache; survives restarts
  tool       TEXT NOT NULL,
  session_id TEXT NOT NULL,
  name       TEXT NOT NULL,
  dir        TEXT,
  updated    INTEGER,
  PRIMARY KEY(tool, session_id)
);
```

### tmux Signaling Options

- `@agents-claude-pill` — format: `state|count`
- `@agents-opencode-pill` — format: `state|count`
- `@agents-codex-pill` — format: `state|count`
- `@agents-gen` — monotonic counter, incremented on any state change
- `@agents-server-ts` — unix epoch heartbeat

### Combined pill

`status_agents.sh` renders one pill for all tools from the three per-tool
options; there is no server-side aggregate option. It takes the highest-priority
state present (`permission` > `running` > `active`) and sums the counts of the
tools reporting that state. Each per-tool count is already "sessions in that
tool's top state", so the result equals `computePill` run over every pane at
once. The three options are read in a single chained `tmux` invocation. Any
per-tool change already bumps `@agents-gen` and refreshes clients, so the
combined pill needs no change detection of its own.

## 3. Claude Code Integration

### State via HTTP Hooks

Claude Code hooks (`type: "http"`, `async: true`) POST JSON to `/claude/hook`. Configured in `~/.claude/settings.json`.

| Hook Event | State Transition |
|---|---|
| `UserPromptSubmit` | → running |
| `PreToolUse` | → running (reinforces) |
| `PermissionRequest` | → permission |
| `Notification` (permission_prompt) | → permission |
| `Stop` | → idle |
| `SessionEnd` | Remove → recent |

`SessionStart` is deliberately not configured. Claude Code does not deliver it to
`http` hooks — across three months of server logs not one arrived, against over
a hundred `SessionEnd`s — so the pane scanner is what registers a session. The
handler still accepts a `SessionStart` if one is wired as a command hook.

Hooks carry no pane, so a hook never binds one. A hook for a session that is not
bound yet creates it pane-less and records the state (`Store.Ensure` +
`SetState`); the scanner's next pass binds the pane with that state intact, so
the event is held rather than dropped. Pane-less sessions (Claude running outside
tmux, headless runs) are invisible, never enter Recent, and are pruned after 10
minutes of silence.

### Session Identity

- Hook payloads include `session_id` (UUID) and `cwd`
- Active sessions discoverable from `<config dir>/sessions/<pid>.json`. The
  file also carries the session's `name` and `nameSource` (`"user"` for
  `claude -n` and `/rename`)
- **`<config dir>` is per process.** It is `~/.claude` unless the process was
  started with `CLAUDE_CONFIG_DIR`; see Configuration directories below
- **A claude process does not keep one session id for life.** `claude --resume`
  runs under a throwaway id (one with no transcript) while its picker is open,
  then rewrites `<pid>.json` with the chosen session's id; `/clear` starts a new
  id the same way
- Session names stored as `custom-title` entries in `<config dir>/projects/<project>/<sessionId>.jsonl`
  (the first line of the transcript, and re-appended as it grows)

### Pane Correlation

The pane scanner is the only thing that binds a pane to a session. On **every**
pass, for **every** pane running `claude`, it resolves which session the pane's
process is running *now* and calls `Store.Bind`:

1. First sight: walk the pane's process tree to the claude pid and read its
   `<config dir>/sessions/<pid>.json`, where `<config dir>` comes from that
   process's own environment.
2. Later passes: re-read that pid's file directly — one file read. The tree walk
   is the fallback when the pid is no longer alive under the pane.
3. `Bind` keeps pane↔session one-to-one: a *different* session bound to the pane
   is displaced. A displaced session with a transcript goes to Recent; one
   without (the `--resume` placeholder) is simply dropped.

The re-check is what keeps a pane from sticking. Checked only once, a pane first
seen during the `--resume` picker stays bound to the throwaway id forever, and
every later hook — which arrives under the live id — misses it: the session
shows unnamed and idle no matter what it is doing.

The `claude` shell wrapper (which shadows the real binary and injects
`--dangerously-skip-permissions`) pre-registers `{name, pane_target, cwd}` via
`POST /claude/register`; `Bind` claims that name by exact pane target.

### Configuration directories

A claude process started with `CLAUDE_CONFIG_DIR=<dir>` keeps everything under
`<dir>` instead of `~/.claude`: its session file, its transcripts, its settings.
dispatch runs each agent role this way, in a generated "role home" under
`~/.local/state/dispatch/<owner>/<repo>/…/home/…`, and role homes are created
and removed as cycles open and close. So the server keeps no list of
directories. It asks each process:

- **Resolving.** `tmux.ClaudeConfigDirForPID` reads `CLAUDE_CONFIG_DIR` from
  `/proc/<pid>/environ` (the environment the process was started with; readable
  because it is the same user) and falls back to `~/.claude`.
  `ReadClaudeSessionByPID` reads the session file from there and returns the
  directory with it.
- **Recording.** `Store.Bind` stores the directory on the session
  (`Session.ConfigDir`; empty means not known yet and is treated as the
  default). `HasTranscript` and `ScanSessionTitle` take it as their first
  argument, so a session's transcript is looked up where that session keeps it.
- **Watching.** After every pane scan (`OnScanDone`) the title watcher is
  synced to `Store.ConfigDirs()`, the non-default directories that bound
  sessions use: a directory's `projects/` is watched from the session's first
  scan and dropped when its last session is gone. A `projects/` that does not
  exist yet is retried on each sync, and a title written before the watch was
  in place is read at that moment (catch-up), so nothing is missed in between.
- **Recent.** A session from a non-default directory is not added to Recent
  when it ends: Recent resumes with a plain `claude -r <id>`, which looks in
  `~/.claude` and would not find it.
- **What stays invisible.** Binding starts from a tmux pane whose command is
  `claude`. A headless `claude -p` in no pane is never bound, whatever directory
  it uses and even though it writes a session file there; a hook from one only
  creates a pane-less session, which is never shown and is pruned after ten
  minutes. Startup recovery (`ScanActiveSessions`) still reads only
  `~/.claude/sessions`; a live session elsewhere is bound by the first pane scan.

What a launcher has to do for its interactive session to appear: claude must be
the pane's foreground command (exec it; do not keep the launcher in front as the
parent), the session needs the six HTTP hooks for its state to follow, and a
name is best given with `-n`. The pane command is normally `claude`. Started
through the resolved path of the `~/.local/bin/claude` link, the process is
named after the version (`2.1.334`); the scanner accepts a bare version number
too (`isClaudeCommand`), since a pane is only bound if its process has a claude
session file.

### Title Propagation

Two sources, both for names the user chose:

- **The transcript.** fsnotify watches `<config dir>/projects/*/` for JSONL
  writes. On write, the last lines are checked for a `custom-title` entry.
- **The session file.** Its `name` (when `nameSource` is `"user"`) is read on
  every pane scan. It is applied when the file's name changes, not on every
  pass (`Store.ApplyFileName`), so it names a session at first bind, before any
  transcript exists, and catches a rename the watcher missed, without undoing a
  newer name that arrived through the transcript.

## 4. OpenCode Integration

### State via SSE

Each OpenCode TUI instance runs an embedded HTTP server. The `opencode` shell wrapper passes `--port <N>` and registers with the Go server.

Per-instance SSE goroutine connects to `GET /event`:

| SSE Event | State Transition |
|---|---|
| `session.idle` | → idle |
| `session.status` | → idle/running (maps OpenCode status idle/busy/retry) |
| `message.part.updated` | → running (only when not already idle — avoids racing a late idle) |
| `permission.asked` | → permission |
| `permission.replied` | → re-check /session/status |
| `session.created` | Register session |
| `session.updated` | Re-fetch metadata (catches renames) |
| `session.deleted` | Remove session |
| `session.error` | → idle |
| `server.connected` | Fetch all sessions |

Connection loss triggers exponential backoff retry (1s → 30s max).

### Instance Lifecycle

- One instance = one tmux pane = one SSE goroutine
- Multiple sessions per instance, but `ActivePanes()` returns only the most recently active session per instance
- Instance removed when SSE drops and process is dead, or when pane vanishes from tmux

### Session Metadata

- `GET /session` — list all sessions (title, directory)
- `GET /session/status` — per-session status (idle, busy, retry)
- `PATCH /session/:id` — rename (propagated via `session.updated` SSE event)

## 5. Codex Integration

### State via command hooks

Codex lifecycle hooks (in `~/.codex/hooks.json` or `~/.codex/config.toml`, enabled
by default) are **command** hooks — Codex has no HTTP hook type — so each event
runs `scripts/codex-hook.sh`, which forwards the event JSON (received on stdin) to
`POST /codex/hook` and adds the pane id via an `X-Tmux-Pane` header. The shim
detaches the curl and returns immediately because Codex runs hooks synchronously,
and emits no stdout (Codex warns on non-JSON hook output). The payload schema
mirrors Claude Code's (`session_id`, `cwd`, `hook_event_name`, `transcript_path`, …).

| Hook Event | State Transition |
|---|---|
| `SessionStart` | Register → idle |
| `UserPromptSubmit` | → running |
| `PreToolUse` | → running |
| `PostToolUse` | → running |
| `PermissionRequest` | → permission |
| `Stop` | → idle |
| `PreCompact` / `PostCompact` / `SubagentStart` / `SubagentStop` | tracked, no state change |

Two Codex limitations shape the rest of the design: hooks fire **only on a turn**
(not on launch, resume, or while idle), and there is no `SessionEnd`. So hooks alone
can't see an idle or just-resumed session, and a finished session is removed by the
pane scanner when its pane disappears.

### Discovery, titles & correlation

Codex's on-disk session index is the `threads` table in `~/.codex/state_<N>.sqlite`
(the store behind `codex resume`): `id` (= the session id and the uuid embedded in
the rollout filename), `title`, `cwd`, `updated_at`. `codex.ThreadReader` reads it
**read-only and best-effort** — globbing the highest schema version, tolerating a
missing/changed DB, and degrading to "no title" rather than erroring (the schema is
undocumented and version-numbered).

Two sources combine, mirroring Claude's *(session file + hooks)*:

- **Pane scanner (every 5s)** finds each `codex` pane by `pane_current_command`,
  walks the pane's process tree to the `codex` process, and reads its **open rollout
  file descriptor** (`/proc/<pid>/fd/* → …/rollout-<ts>-<uuid>.jsonl`). The uuid is
  the exact session id, so the scanner registers the (idle) session and titles it via
  `ThreadReader.ByID(id)` — no cwd guessing. This makes a launched- or
  resumed-but-idle session visible and correctly named before its first turn, and
  rebinds the pane if a different session is resumed into it. (cwd matching was
  dropped because sessions sharing a directory would borrow each other's titles.) If
  the rollout fd can't be read, the scanner falls back to a bare, unnamed placeholder
  rather than risk a wrong title.
- **Hooks** self-report the pane via `$TMUX_PANE` (resolved to a target with
  `tmux display-message`) and drive state transitions; the handler upserts on every
  event, self-healing after a server restart.

`ActivePanes()` dedupes by pane target (a hook binding retires any placeholder for
that pane). Title/rename changes propagate within one scan (~5s).

- The display name is Codex's live session title from `threads.title` (the value
  `codex resume` shows), refreshed each scan by exact session id — so auto-titles and
  renames are reflected. A `codex` wrapper name is the initial label until Codex sets a
  title (the scanner only overwrites with a non-empty title). The pill therefore always
  matches what Codex itself shows for the session, including after a resume.
- Recent resume uses `codex resume <session_id>`.

### Trust

Non-managed Codex command hooks must be reviewed once via `/hooks` (or bypassed per
invocation with `--dangerously-bypass-hook-trust`); trust is keyed to the hook's
hash, so editing the shim command requires re-trusting.

## 6. Pane Scanner Fallback

Background goroutine (5s interval) runs `tmux list-panes -a`. For each pane:

- Running `claude`: on every pass, resolves the session the pane's process is running now from `<config dir>/sessions/<pid>.json` (the process's own config dir) and (re)binds the pane to it (see Pane Correlation and Configuration directories)
- Running `opencode`: discovers `--port` flag from `/proc/<pid>/cmdline`, registers SSE connection
- Running `codex`: resolves the exact session id from the codex process's open rollout fd, registers the (idle) session, and titles it from the threads DB by id; state comes from hooks; the session is pruned when the pane disappears (Codex has no `SessionEnd`)

Handles sessions started without wrappers and server restarts while sessions are active.

## 7. Picker Rendering

`_navigator_picker.sh` reads from state DB. Rows include a tool glyph column (󰚩 /  / ✦) between the state dot and session name.

View switching via fzf `--listen` + background watcher polling `@agents-gen`.

Selection routing by tool:
- Active: navigate to the tmux pane (all tools)
- Recent Claude: `claude -r <session_id> --dangerously-skip-permissions`
- Recent OpenCode: `opencode --port <N> -s <session_id>` (explicit `--port` so the pane scanner can discover the resumed instance; `<N>` from `GET /opencode/port`, random fallback)
- Recent Codex: `codex resume <session_id>`

All recent selections open a **new window**, always — there is no in-place/send-keys mode. The window is created in the invoking session (`new-window -t <SRC_SESSION>:`) and in the recent session's recorded directory, falling back to the invoking pane's cwd, then tmux's default (`resume_dir`/`open_resume_window`).

#### Invoking-context capture

The popup is launched with the triggering client: the keybinding passes `#{client_name}` (expanded by `run-shell`) to `navigator.sh`, which derives the session and cwd *from that client* and forwards `AGENTS_SRC_CLIENT` / `AGENTS_SRC_SESSION` / `AGENTS_SRC_PATH` into the picker via `display-popup -e`. The picker then `-t`/`-c`-targets every `new-window`, `switch-client`, etc. on that captured context instead of tmux's ambiguous "current" client — so resume and navigation land on the right terminal even with several clients attached. Capture happens before `ensure_server_running` so a cold-start delay can't let focus drift.

### Recent sessions

When a session is removed — Claude `SessionEnd` (or scanner prune), OpenCode SSE-drop or pane prune, Codex pane-close prune — the call site invokes `Reconciler.AddRecent`, which records it in a shared in-memory `Recents` ring (`state/recent.go`): most-recent first, deduped by `tool+session_id+host`, capped at 50, with empty name/dir filled from the `session_names` cache. `Reconcile()` sources `allRecent` from the ring and `WriteSnapshot` writes it to the `recent` table each pass.

Because `WriteSnapshot` rewrites the `recent` table on every reconcile, the ring is seeded from the DB at startup (`db.LoadRecent`) so the list survives a server restart (the first reconcile re-persists the reloaded rows rather than wiping them). For OpenCode the representative session of a removed instance is captured (via `Store.RecentInfo`, read under lock before removal); Codex placeholders (no session id) are skipped.

## 8. Process Lifecycle

Server runs as `tmux-agents.service` (systemd user unit, `Type=exec`, `Restart=on-failure`).

`agents.tmux` checks `GET /healthz` on plugin load. If unreachable, starts the service via `systemctl --user start`.

Graceful shutdown on SIGTERM: stops HTTP listener, cancels all SSE goroutines, writes final state, closes DB.

## 9. Last-Window Toggle

A small convenience that is **independent of the Go server** — pure tmux hooks +
shell (`scripts/last-window.sh`), so it works even when the status server is down.
It tracks the previously-focused window *across sessions* (tmux's built-in
`last-window` is per-session only).

- **`track`** — invoked by the `session-window-changed` and `client-session-changed`
  hooks. Records the current and previous focus as `session:window.pane` in two
  global options, `@agents-lastwin-cur` / `@agents-lastwin-prev`. Redundant
  same-window fires are ignored so `prev` is never clobbered with `cur`.
- **`jump`** — bound to `@agents-last-window-key` (opt-in; unset = no binding).
  Switches to `@agents-lastwin-prev` via `select-window` → `select-pane` →
  `switch-client` (mirroring the picker's navigation), guarded so a since-closed
  target is a silent no-op. Because the jump itself fires the tracking hooks, the
  binding ping-pongs between the two most recent windows.

`agents.tmux` registers the hooks once per server, guarded by the
`@agents-lastwin-hooked` sentinel option: this file is re-sourced on every
tmux/TPM reload, so the guard prevents duplicate appended hooks; it clears on
server restart, exactly when the hooks themselves reset. Hooks are appended with
`set-hook -ga`, so the tracker coexists with any future consumer of those hooks.
The feature touches none of the server, DB, reconciler, pills, or picker.

## 10. Session Navigation

Prev/next keys that walk the **active** sessions (the Active set — the `panes`
table) without the popup, jumping focus to each session's pane. Opt-in via
`@agents-nav-prev-key` / `@agents-nav-next-key`.

### Stable ordering

The ring is ordered by tmux **pane id (`%N`)**, not by the Active view's
priority→recency display sort. `%N` is monotonic by pane creation and never
renumbered or reused for a pane's life, so a session keeps its slot until its
pane dies — "retains relative order until the process is killed." `panes.target`
(`session:window.pane`) can't do this: `renumber-windows on` rewrites it when a
window closes.

`pane_id` is sourced **off the hot path**. The scanner adds `#{pane_id}` to its
existing 5s `list-panes` pass and publishes a `target→%N` map via the
`OnPanesListed` callback — fired *before* the discovery/prune callbacks, so a
freshly-discovered pane already sees its own `%N`. The reconciler stores the map
and stamps `PaneRow.PaneID` from it in `Reconcile()` — no shell-out on a path
that runs per hook/SSE event. Before the first scan the map is empty and
`PaneID` is blank; `navigate.sh` resolves `%N` live as a fallback. (A
target-keyed map shares a ≤5s post-`renumber` window with any other approach;
fully escaping it would mean keying `panes` on `%N` — a `PRIMARY KEY` change,
out of scope.)

### navigate.sh

Reads the state DB directly — no `ensure_server_running`, so a keypress never
stalls on a cold start:

1. Build the ring: `SELECT pane_id, target FROM panes WHERE host='local'`,
   ordered by numeric `%N` (live `display-message` fallback for a blank
   `pane_id`).
2. Current position: the focused pane's `%N` if it's in the ring; else the
   `@agents-nav-cursor` option (`%N` of the last jump — "resume from last
   agent"); else unanchored (next → first, prev → last).
3. Move ±1 with wrap; `switch-client` the invoking client to the target via the
   shared `agents_switch_to_pane` helper; update `@agents-nav-cursor`.

### Binding & shared helper

`agents.tmux` binds the keys in the **root** table (default; intercepts before
the pane, for a no-prefix terminal key) or the **prefix** table
(`@agents-nav-key-table prefix`, which never reaches the pane). The invoking
client is passed via `#{client_name}` (expanded by `run-shell`), the same
discipline as the popup. `@agents-nav-indicator` optionally flashes `name (i/n)`.

`navigate.sh` and the picker's `navigate_to_pane` both route through
`agents_switch_to_pane` (`helpers.sh`) so the two paths can't diverge; the helper
passes `-Z`, preserving a zoomed destination (a deliberate change from the
picker's prior unzoom-on-select). `last-window.sh`'s `jump()` is a follow-up to
bring onto the same form — it can't share the *sourced* helper without adding a
fork to its hot `track()` path.
