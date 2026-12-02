#!/usr/bin/env bash
# shell-integration.sh -- Wrapper functions for Claude Code, OpenCode and Codex
# Source this file from your .zshrc or .bashrc:
#   source /path/to/tmux-agents/scripts/shell-integration.sh
#
# These functions shadow the 'claude', 'opencode', and 'codex' binaries to add
# server registration and an optional session name. The name is optional — a
# bare invocation starts immediately and the session is named from its own
# title. Use 'command <tool>' to bypass a wrapper.

TMUX_AGENTS_SERVER="${TMUX_AGENTS_SERVER:-http://127.0.0.1:7077}"

# claude -- Launch Claude Code with an optional session name + registration
#
# Usage:
#   claude <name> [args...]   Launch with an explicit name
#   claude [args...]          Launch immediately (named from its title / /rename)
#   claude -r <id>            Resume a session
#   claude -c                 Continue most recent session
#   claude <subcommand> ...   Any real subcommand (auth, mcp, purge, ...) runs
#                             exactly as typed
#   claude -p ...             Print mode and other non-interactive calls keep
#                             their own permission settings (nothing is added)
claude() {
  local name=""

  # Subcommands must reach the real CLI untouched. Without this guard the name
  # logic below eats them: `claude auth login --email x` becomes
  # `claude -n auth --dangerously-skip-permissions login --email x`, which dies
  # with "unknown option '--email'" and registers a phantom agent named "auth".
  # Subcommands get no -n, no --dangerously-skip-permissions and no
  # registration, none of which apply to a non-session invocation.
  #
  # The list is static because the CLI offers no cheap way to ask: `claude help
  # <word>` exits 0 for any word. It was checked against `claude --help` on
  # 2.1.334 (2026-12-02). `daemon`, `project` and `sandbox` are not in that help
  # text but are real commands (`claude sandbox --help` prints its own usage),
  # so none of the words below can be used as a session name. When a new
  # release adds a command, add it here. To test a word:
  #   claude <word> --help | head -1     # "Usage: claude <word> ..." = a command
  case "${1:-}" in
    agents|attach|auth|auto-mode|daemon|doctor|gateway|help|import|install|logs|mcp|plugin|plugins|project|purge|respawn|rm|sandbox|setup-token|stop|kill|ultrareview|update|upgrade)
      command claude "$@"
      return
      ;;
  esac

  # Optional leading session name: `claude my-feature`. A bare `claude` starts
  # immediately; its name then comes from the session title (custom-title via
  # /rename), which the title watcher and pane scanner pick up.
  if [[ $# -gt 0 && "$1" != -* ]]; then
    name="$1"
    shift
  fi

  # If named, pre-register the name + pane so the server binds it instantly
  # (otherwise the scanner binds the pane within a few seconds via /proc).
  if [[ -n "$name" && -n "$TMUX" ]]; then
    local target
    target=$(tmux display-message -p '#{session_name}:#{window_index}.#{pane_index}' 2>/dev/null)
    if [[ -n "$target" ]]; then
      curl -sf -X POST "$TMUX_AGENTS_SERVER/claude/register" \
        -H 'Content-Type: application/json' \
        -d "{\"name\":\"$name\",\"pane_target\":\"$target\",\"cwd\":\"$(pwd)\"}" \
        >/dev/null 2>&1 &
    fi
  fi

  # --dangerously-skip-permissions is added for interactive sessions only: a
  # person at a terminal who can see what the session does. It is NOT added
  # when the call is non-interactive, so a script or a one-shot `claude -p`
  # typed in this shell runs with the permissions it asked for and no more:
  #   - print mode: -p / --print, alone or inside a short-flag group (-pc);
  #   - stdin or stdout is not a terminal (piped, redirected, run by a script);
  #   - a flag that only prints something and exits (--version, --help).
  local skip_permissions=true arg
  [[ -t 0 && -t 1 ]] || skip_permissions=false
  for arg in "$@"; do
    case "$arg" in
      # The option words are quoted on purpose, here and in opencode() below.
      # zsh expands a GLOBAL alias wherever its word stands alone, even inside
      # a function body as it is read, and `alias -g -- --help='--help | bat'`
      # is a common one. Unquoted, that turns this line into a parse error and
      # the whole file fails to load. A quoted word is never alias-expanded.
      '-p'|'--print'|'-v'|'--version'|'-h'|'--help') skip_permissions=false ;;
      --*) ;;                       # any other long option
      -*[!a-zA-Z]*) ;;              # not a plain group of short flags
      -*p*) skip_permissions=false ;;
    esac
  done

  # Build the command using 'command' to call the real binary.
  local -a cmd=(command claude)
  [[ -n "$name" ]] && cmd+=(-n "$name")
  [[ "$skip_permissions" == true ]] && cmd+=(--dangerously-skip-permissions)
  cmd+=("$@")

  "${cmd[@]}"
}

# opencode -- Launch OpenCode with an optional session name and port registration
#
# The --port wiring and server registration are essential (the server discovers
# the OpenCode instance via the --port flag in /proc); the name is optional.
#
# Usage:
#   opencode <name> [args...]      Launch new session with an explicit name
#   opencode -s <id> [args...]     Resume existing session by ID
#   opencode -c [args...]          Continue last session
#   opencode [args...]             Launch immediately (named from its title)
opencode() {
  local name=""
  local resuming=false

  local resume_sid=""

  # Detect resume/continue flags — skip name prompt, extract session ID.
  # Use a simple prev-arg tracker to avoid bash/zsh array indexing differences.
  local prev=""
  for arg in "$@"; do
    case "$arg" in
      '-s'|'--session') resuming=true ;;
      '-c'|'--continue') resuming=true ;;
      *)
        if [[ "$prev" == "-s" || "$prev" == "--session" ]]; then
          resume_sid="$arg"
        fi
        ;;
    esac
    prev="$arg"
  done

  # Optional leading session name: `opencode my-feature`. A bare `opencode`
  # starts immediately; its name then comes from the session title (which the
  # SSE watcher picks up). Resume/continue invocations never take a name.
  if [[ "$resuming" == false && $# -gt 0 && "$1" != -* ]]; then
    name="$1"
    shift
  fi

  # Get current tmux pane target.
  local target=""
  if [[ -n "$TMUX" ]]; then
    target=$(tmux display-message -p '#{session_name}:#{window_index}.#{pane_index}' 2>/dev/null)
  fi

  # Request a port from the agent server, fall back to random.
  local port
  port=$(curl -sf "$TMUX_AGENTS_SERVER/opencode/port" 2>/dev/null)
  if [[ -z "$port" || ! "$port" =~ ^[0-9]+$ ]]; then
    port=$(( 10000 + (RANDOM % 55000) ))
  fi

  # Register in background after a brief delay (opencode needs time to bind).
  # Also rename the active session via the API once the server is up.
  if [[ -n "$target" ]]; then
    (
      sleep 2
      curl -sf -X POST "$TMUX_AGENTS_SERVER/opencode/register" \
        -H 'Content-Type: application/json' \
        -d "{\"port\":$port,\"name\":\"$name\",\"pane_target\":\"$target\",\"session_id\":\"$resume_sid\"}" \
        >/dev/null 2>&1

      # Rename the active session via OpenCode API if a name was provided.
      if [[ -n "$name" ]]; then
        # Get the most recent session ID.
        local sid
        sid=$(curl -sf "http://127.0.0.1:$port/session" 2>/dev/null \
          | python3 -c "import sys,json; ss=json.load(sys.stdin); print(max(ss, key=lambda s: s.get('time_updated',0))['id'])" 2>/dev/null)
        if [[ -n "$sid" ]]; then
          curl -sf -X PATCH "http://127.0.0.1:$port/session/$sid" \
            -H 'Content-Type: application/json' \
            -d "{\"title\":\"$name\"}" >/dev/null 2>&1
        fi
      fi
    ) &
  fi

  command opencode --port "$port" "$@"
}

# codex -- Launch Codex with an optional display name registered with the server
#
# Usage:
#   codex <name> [args...]   Launch with an explicit display name "<name>"
#   codex [args...]          Launch immediately (named from its own title)
#   codex <subcommand> ...   Any real Codex subcommand (login, exec, resume,
#                            debug, ...) runs exactly as typed
#
# Codex has no native session name, so the name is used only by tmux-agents for
# the navigator/pill. Codex self-reports its tmux pane via $TMUX_PANE in its
# lifecycle hooks, so no port/pane wiring is needed here. Approvals are left at
# their default so the permission pill stays meaningful.
# Use 'command codex' to bypass this wrapper.

# _tmux_agents_codex_is_subcommand <word>
# Succeeds when <word> is a Codex subcommand, or when that cannot be established.
# It asks the binary instead of keeping a list: `codex help <word>` exits 0 for
# a subcommand or alias and 2 for anything else (checked on codex-cli 0.172.0,
# about 6 ms, reads and writes nothing). Only that exit status 2 means "not a
# subcommand". A missing binary, a timeout or any other status counts as "is a
# subcommand", so a broken probe leaves the arguments alone instead of eating
# one of them.
_tmux_agents_codex_is_subcommand() {
  if command -v timeout >/dev/null 2>&1; then
    timeout 2 codex help "$1" >/dev/null 2>&1 </dev/null
  else
    command codex help "$1" >/dev/null 2>&1 </dev/null
  fi
  [[ $? -ne 2 ]]
}

codex() {
  local name=""

  # Optional leading display name: `codex my-feature`. The first word is taken
  # as a name, and removed from the arguments, only when ALL of these hold:
  #   - it does not start with "-" (a flag-first launch has no name);
  #   - stdin and stdout are a terminal, i.e. this can be an interactive launch
  #     (so pipes, redirects and scripts always get their arguments untouched);
  #   - it is not a Codex subcommand.
  # Everything else reaches the real binary exactly as typed. Before this
  # check only `resume` and `exec` were recognised, so `codex login status` ran
  # `codex status`, which Codex takes as a PROMPT and starts a session with.
  if [[ $# -gt 0 && "$1" != -* && -t 0 && -t 1 ]] && ! _tmux_agents_codex_is_subcommand "$1"; then
    name="$1"
    shift
  fi

  # Pre-register the name with the agent server, keyed by this pane
  # (fire-and-forget). The SessionStart hook claims it by pane target. Outside
  # tmux there is no pane to register, but the name is still removed above:
  # passing it on would hand Codex the name as a prompt.
  if [[ -n "$name" && -n "${TMUX_PANE:-}" ]]; then
    curl -sf -X POST "$TMUX_AGENTS_SERVER/codex/register" \
      -H 'Content-Type: application/json' \
      -d "{\"name\":\"$name\",\"pane\":\"$TMUX_PANE\"}" \
      >/dev/null 2>&1 &
  fi

  # Keep this the last statement: the function returns the real exit status.
  command codex "$@"
}
