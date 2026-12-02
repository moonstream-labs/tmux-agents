#!/usr/bin/env bash
# test-shell-integration.sh -- regression test for the claude() and codex()
# wrappers in shell-integration.sh.
#
#   scripts/test-shell-integration.sh        run everything, exit 0 if all pass
#
# What it checks: for each way of calling `codex` or `claude`, which arguments
# the real program would receive (including whether --dangerously-skip-permissions
# was added), what exit status comes back, and whether a name was registered
# with the agent server.
#
# It is safe to run at any time. It never starts a Claude or Codex session and
# never talks to the tmux-agents server or to tmux:
#   - `codex`, `claude`, `curl` and `tmux` are replaced by stubs in a temporary
#     directory that is put first on PATH. The stubs only print what they were
#     given and write a line to a log.
#   - TMUX_AGENTS_SERVER points at a dead port as a second line of defence.
#   - The last section asks the real `codex` three `codex help <word>`
#     questions, which read and write nothing. It is skipped if codex is absent.
# Every case runs twice, in `zsh -f` and in `bash --norc`, because the file is
# sourced by either. Those shells have no aliases, so one further section loads
# the file with global aliases defined and in a real interactive zsh. Cases marked tty run under script(1) so that stdin and
# stdout are a terminal, which is what a person typing the command has.
set -u

repo="$(cd "$(dirname "$0")/.." && pwd)"
real_codex="$(command -v codex 2>/dev/null || true)"
T="$(mktemp -d)"; trap 'rm -rf "$T"' EXIT
mkdir -p "$T/bin"
LOG="$T/log"

# ---- stubs -----------------------------------------------------------------
cat > "$T/bin/codex" <<'STUB'
#!/usr/bin/env bash
# `codex help <word>`: answer like the real binary (0 = subcommand, 2 = not),
# or with $STUB_HELP_RC to imitate a broken probe.
if [[ "${1:-}" == help && $# -eq 2 ]]; then
  echo "probe $2" >> "$STUB_LOG"
  [[ -n "${STUB_HELP_RC:-}" ]] && exit "$STUB_HELP_RC"
  case "$2" in
    agents|exec|e|review|login|logout|mcp|plugin|app-server|remote-control|completion|update|doctor|sandbox|debug|apply|a|resume|queue|archive|delete|migrate-rollouts|migrate-nfs-db|unarchive|fork|cloud|exec-server|features|help) exit 0 ;;
    *) exit 2 ;;
  esac
fi
printf 'STUB: %s:' "$#"; for a in "$@"; do printf ' [%s]' "$a"; done
[[ -n "${CODEX_HOME:-}" ]] && printf ' CODEX_HOME=%s' "$CODEX_HOME"
echo
exit 7
STUB
cat > "$T/bin/claude" <<'STUB'
#!/usr/bin/env bash
printf 'STUB: %s:' "$#"; for a in "$@"; do printf ' [%s]' "$a"; done
[[ -n "${CLAUDE_CONFIG_DIR:-}" ]] && printf ' CLAUDE_CONFIG_DIR=%s' "$CLAUDE_CONFIG_DIR"
echo
exit 7
STUB
cat > "$T/bin/curl" <<'STUB'
#!/usr/bin/env bash
echo "curl $*" >> "$STUB_LOG"
STUB
cat > "$T/bin/tmux" <<'STUB'
#!/usr/bin/env bash
echo "sess:1.1"
STUB
chmod +x "$T/bin/"*

# ---- driver: runs one case inside the shell under test ---------------------
cat > "$T/driver.sh" <<'DRIVER'
. "$REPO/scripts/shell-integration.sh"
eval "$CASE"
rc=$?
wait
echo "rc=$rc"
DRIVER

pass=0; fail=0
# t <description> <pipe|tty> <env assignments or ""> <command> <expected output> <expected log regex, or NONE>
# Expected output is the stub's line(s) followed by the exit status, joined by " | ".
t() {
  local desc="$1" mode="$2" envs="$3" cmd="$4" want="$5" wantlog="$6" sh shflags got log
  for sh in zsh bash; do
    command -v "$sh" >/dev/null 2>&1 || continue
    [[ $sh == zsh ]] && shflags="-f" || shflags="--norc --noprofile"
    : > "$LOG"
    local -a base=(env -i HOME="$HOME" PATH="$T/bin:/usr/bin:/bin" TERM=xterm REPO="$repo" STUB_LOG="$LOG"
                   TMUX_AGENTS_SERVER=http://127.0.0.1:1 OUT="$T/out.txt" CASE="$cmd")
    # shellcheck disable=SC2206
    [[ -n "$envs" ]] && base+=($envs)
    if [[ $mode == tty ]]; then
      got="$(script -qefc "$(printf '%q ' "${base[@]}" "$sh" $shflags "$T/driver.sh")" /dev/null </dev/null 2>&1)"
    else
      got="$("${base[@]}" "$sh" $shflags "$T/driver.sh" </dev/null 2>&1)"
    fi
    got="$(printf '%s' "$got" | tr -d '\r' | paste -sd'|' | sed 's/|/ | /g')"
    log="$(paste -sd';' "$LOG")"
    local ok=1
    [[ "$got" == "$want" ]] || ok=0
    if [[ "$wantlog" == NONE ]]; then [[ -z "$log" ]] || ok=0
    else [[ "$log" =~ $wantlog ]] || ok=0; fi
    if [[ $ok -eq 1 ]]; then pass=$((pass + 1))
    else
      fail=$((fail + 1))
      printf 'FAIL [%s] %s\n     command:  %s\n     expected: %s   log: %s\n     got:      %s   log: %s\n' \
        "$sh" "$desc" "$cmd" "$want" "$wantlog" "$got" "${log:-<empty>}"
    fi
  done
}

P='TMUX_PANE=%999'          # "inside a tmux pane", for codex
C='TMUX=/tmp/fake,1,0'      # "inside tmux", for claude (its stub tmux answers sess:1.1)

echo "codex: subcommands and scripted use reach the binary exactly as typed"
t "login status"            pipe ""   'codex login status'             'STUB: 2: [login] [status] | rc=7'                 NONE
t "logout"                  pipe ""   'codex logout'                   'STUB: 1: [logout] | rc=7'                         NONE
t "debug models"            pipe ""   'codex debug models'             'STUB: 2: [debug] [models] | rc=7'                 NONE
t "exec resume"             pipe ""   'codex exec resume ab --json'    'STUB: 4: [exec] [resume] [ab] [--json] | rc=7'    NONE
t "--version"               pipe ""   'codex --version'                'STUB: 1: [--version] | rc=7'                      NONE
t "bare"                    pipe ""   'codex'                          'STUB: 0: | rc=7'                                  NONE
t "piped stdin"             pipe "$P" 'echo hi | codex login status'   'STUB: 2: [login] [status] | rc=7'                 NONE
t "prefix assignment"       pipe ""   'CODEX_HOME=/x codex login status; r=$?; echo "after=${CODEX_HOME:-unset}"; (exit $r)' \
                                                                       'STUB: 2: [login] [status] CODEX_HOME=/x | after=unset | rc=7' NONE
t "not a terminal: a bare word is left alone, and not even probed" \
                            pipe "$P" 'codex my-feature'               'STUB: 1: [my-feature] | rc=7'                     NONE

echo "codex: the same at a terminal, in a tmux pane"
t "login status"            tty "$P"  'codex login status'             'STUB: 2: [login] [status] | rc=7'                 '^probe login$'
t "login"                   tty "$P"  'codex login'                    'STUB: 1: [login] | rc=7'                          '^probe login$'
t "logout"                  tty "$P"  'codex logout'                   'STUB: 1: [logout] | rc=7'                         '^probe logout$'
t "debug models"            tty "$P"  'codex debug models'             'STUB: 2: [debug] [models] | rc=7'                 '^probe debug$'
t "doctor"                  tty "$P"  'codex doctor'                   'STUB: 1: [doctor] | rc=7'                         '^probe doctor$'
t "features"                tty "$P"  'codex features'                 'STUB: 1: [features] | rc=7'                       '^probe features$'
t "apply"                   tty "$P"  'codex apply'                    'STUB: 1: [apply] | rc=7'                          '^probe apply$'
t "review"                  tty "$P"  'codex review --base main'       'STUB: 3: [review] [--base] [main] | rc=7'         '^probe review$'
t "exec with a prompt"      tty "$P"  'codex exec "do a thing"'        'STUB: 2: [exec] [do a thing] | rc=7'              '^probe exec$'
t "exec alias"              tty "$P"  'codex e hi'                     'STUB: 2: [e] [hi] | rc=7'                         '^probe e$'
t "exec, long form"         tty "$P"  'codex exec --json -C /some/dir --output-schema s.json -o result.json -' \
                                      'STUB: 9: [exec] [--json] [-C] [/some/dir] [--output-schema] [s.json] [-o] [result.json] [-] | rc=7' '^probe exec$'
t "exec resume, long form"  tty "$P"  'codex exec resume tid --json --output-schema s.json -o result.json -' \
                                      'STUB: 9: [exec] [resume] [tid] [--json] [--output-schema] [s.json] [-o] [result.json] [-] | rc=7' '^probe exec$'
t "resume --last"           tty "$P"  'codex resume --last'            'STUB: 2: [resume] [--last] | rc=7'                '^probe resume$'
t "fork"                    tty "$P"  'codex fork'                     'STUB: 1: [fork] | rc=7'                           '^probe fork$'
t "--version (no probe)"    tty "$P"  'codex --version'                'STUB: 1: [--version] | rc=7'                      NONE
t "flag-first launch"       tty "$P"  'codex -m gpt-6.2-sol'           'STUB: 2: [-m] [gpt-6.2-sol] | rc=7'               NONE
t "bare launch"             tty "$P"  'codex'                          'STUB: 0: | rc=7'                                  NONE
t "CODEX_HOME + subcommand" tty "$P"  'CODEX_HOME=/x codex exec resume tid --json' \
                                      'STUB: 4: [exec] [resume] [tid] [--json] CODEX_HOME=/x | rc=7'                      '^probe exec$'
t "stdout redirected"       tty "$P"  'codex login status > "$OUT"; r=$?; cat "$OUT"; (exit $r)' \
                                      'STUB: 2: [login] [status] | rc=7'                                                  NONE
t "a name with stdout redirected is left alone" \
                            tty "$P"  'codex my-feature > "$OUT"; r=$?; cat "$OUT"; (exit $r)' \
                                      'STUB: 1: [my-feature] | rc=7'                                                      NONE

echo "codex: a display name is taken only for an interactive launch"
t "name, in a pane: removed and registered" \
                            tty "$P"  'codex my-feature'               'STUB: 0: | rc=7' \
                                      '^probe my-feature;curl .*/codex/register .*\{"name":"my-feature","pane":"%999"\}$'
t "name plus flags"         tty "$P"  'codex my-feature -m gpt-6.2-sol' 'STUB: 2: [-m] [gpt-6.2-sol] | rc=7' \
                                      '^probe my-feature;curl .*"name":"my-feature"'
t "name, outside tmux: removed, nothing registered" \
                            tty ""    'codex my-feature'               'STUB: 0: | rc=7'                                  '^probe my-feature$'

echo "codex: a probe that cannot answer leaves the arguments alone"
t "binary reports 127"      tty "$P STUB_HELP_RC=127" 'codex my-feature' 'STUB: 1: [my-feature] | rc=7'                   '^probe my-feature$'
t "timeout (124)"           tty "$P STUB_HELP_RC=124" 'codex my-feature' 'STUB: 1: [my-feature] | rc=7'                   '^probe my-feature$'
t "some other failure (1)"  tty "$P STUB_HELP_RC=1"   'codex my-feature' 'STUB: 1: [my-feature] | rc=7'                   '^probe my-feature$'

echo "claude: subcommands reach the binary exactly as typed"
t "purge"                   tty "$C"  'claude purge'                   'STUB: 1: [purge] | rc=7'                          NONE
t "setup-token"             tty "$C"  'claude setup-token'             'STUB: 1: [setup-token] | rc=7'                    NONE
t "agents --json"           tty "$C"  'claude agents --json'           'STUB: 2: [agents] [--json] | rc=7'                NONE
t "auth login"              tty "$C"  'claude auth login'              'STUB: 2: [auth] [login] | rc=7'                   NONE
t "project (hidden command)" tty "$C" 'claude project list'            'STUB: 2: [project] [list] | rc=7'                 NONE
t "update"                  pipe ""   'claude update'                  'STUB: 1: [update] | rc=7'                         NONE
t "daemon (hidden command)" tty "$C"  'claude daemon status'           'STUB: 2: [daemon] [status] | rc=7'                NONE
t "sandbox (hidden command)" tty "$C" 'claude sandbox'                 'STUB: 1: [sandbox] | rc=7'                        NONE

echo "claude: session launches (unchanged behaviour)"
t "name, in tmux: -n added and registered" \
                            tty "$C"  'claude my-feature'              'STUB: 3: [-n] [my-feature] [--dangerously-skip-permissions] | rc=7' \
                                      '^curl .*/claude/register .*"name":"my-feature","pane_target":"sess:1.1"'
t "bare launch"             tty "$C"  'claude'                         'STUB: 1: [--dangerously-skip-permissions] | rc=7' NONE
t "continue"                tty "$C"  'claude -c'                      'STUB: 2: [--dangerously-skip-permissions] [-c] | rc=7' NONE
t "resume by id"            tty "$C"  'claude -r abc'                  'STUB: 3: [--dangerously-skip-permissions] [-r] [abc] | rc=7' NONE

echo "claude: non-interactive calls get nothing added"
t "print mode at a terminal" \
                            tty "$C"  'claude -p "hello there"'        'STUB: 2: [-p] [hello there] | rc=7'               NONE
t "--print"                 tty "$C"  'claude --print "hi"'            'STUB: 2: [--print] [hi] | rc=7'                   NONE
t "-p inside a flag group"  tty "$C"  'claude -cp "hi"'                'STUB: 2: [-cp] [hi] | rc=7'                       NONE
t "-p after other options"  tty "$C"  'claude --model m -p "hi"'       'STUB: 4: [--model] [m] [-p] [hi] | rc=7'          NONE
t "--version"               tty "$C"  'claude --version'               'STUB: 1: [--version] | rc=7'                      NONE
t "--help"                  tty "$C"  'claude --help'                  'STUB: 1: [--help] | rc=7'                         NONE
t "print mode, long form"   pipe ""   'CLAUDE_CONFIG_DIR=/x claude -p --resume u --output-format stream-json --verbose "go"' \
                                      'STUB: 7: [-p] [--resume] [u] [--output-format] [stream-json] [--verbose] [go] CLAUDE_CONFIG_DIR=/x | rc=7' NONE
t "print mode with agent and schema" \
                            pipe ""   'claude -p --session-id u --agent reviewer --json-schema s.json --add-dir /x' \
                                      'STUB: 9: [-p] [--session-id] [u] [--agent] [reviewer] [--json-schema] [s.json] [--add-dir] [/x] | rc=7' NONE
t "piped prompt"            pipe "$C" 'echo "prompt" | claude -p --output-format stream-json --verbose' \
                                      'STUB: 4: [-p] [--output-format] [stream-json] [--verbose] | rc=7'                  NONE
t "not a terminal, no -p"   pipe "$C" 'claude -c'                      'STUB: 1: [-c] | rc=7'                             NONE
t "stdout redirected"       tty "$C"  'claude -c > "$OUT"; r=$?; cat "$OUT"; (exit $r)' \
                                      'STUB: 1: [-c] | rc=7'                                                              NONE
# These look a little like -p but are not print mode, so the session flag stays.
t "a long option containing p" \
                            tty "$C"  'claude --permission-mode plan'  'STUB: 3: [--dangerously-skip-permissions] [--permission-mode] [plan] | rc=7' NONE
t "an option value containing p" \
                            tty "$C"  'claude -r session-p1'           'STUB: 3: [--dangerously-skip-permissions] [-r] [session-p1] | rc=7' NONE

echo "zsh: the file still loads when option words are global aliases"
# zsh expands a global alias wherever its word stands alone, including inside a
# function body while the file is being read. An unquoted `-h` or `--help` in a
# case pattern then becomes a parse error and none of the functions get defined.
if command -v zsh >/dev/null 2>&1; then
  got="$(env -i HOME="$HOME" PATH="$T/bin:/usr/bin:/bin" REPO="$repo" STUB_LOG="$LOG" TMUX_AGENTS_SERVER=http://127.0.0.1:1 zsh -f -c '
    # The realistic case: help and version flags piped through a pager.
    for w in -h --help -v --version -V; do
      alias -g -- "$w=$w 2>&1 | cat"
    done
    . "$REPO/scripts/shell-integration.sh" || echo "LOAD FAILED"
    whence -w claude codex opencode' 2>&1 | paste -sd'|' | sed 's/|/ | /g')"
  want='claude: function | codex: function | opencode: function'
  if [[ "$got" == "$want" ]]; then pass=$((pass + 1))
  else fail=$((fail + 1)); printf 'FAIL [zsh] load with global aliases\n     expected: %s\n     got:      %s\n' "$want" "$got"; fi
  # And the real thing: if this machine'"'"'s interactive zsh sources the file,
  # a fresh interactive shell must end up with the functions.
  zrc="${ZDOTDIR:-$HOME}/.zshrc"; [[ -r "$zrc" ]] || zrc="$HOME/.config/zsh/.zshrc"
  if [[ -r "$zrc" ]] && grep -q "shell-integration.sh" "$zrc"; then
    got="$(zsh -ic 'whence -w claude codex opencode' </dev/null 2>/dev/null | grep -oE '(claude|codex|opencode): [a-z]+' | paste -sd'|' | sed 's/|/ | /g')"
    if [[ "$got" == "$want" ]]; then pass=$((pass + 1))
    else fail=$((fail + 1)); printf 'FAIL [zsh] a fresh interactive shell on this machine does not define the functions\n     expected: %s\n     got:      %s\n' "$want" "$got"; fi
  else
    echo "  skipped the interactive-shell check: $zrc does not source this file"
  fi
fi

echo "real codex: the probe's contract"
if [[ -n "$real_codex" ]]; then
  for pair in "login 0" "exec 0" "tmux-agents-no-such-word 2"; do
    w="${pair% *}"; want="${pair#* }"
    "$real_codex" help "$w" >/dev/null 2>&1 </dev/null; got=$?
    if [[ "$got" == "$want" ]]; then pass=$((pass + 1))
    else fail=$((fail + 1)); printf 'FAIL real codex: `codex help %s` exited %s, expected %s (%s)\n' "$w" "$got" "$want" "$("$real_codex" --version 2>/dev/null)"; fi
  done
else
  echo "  skipped: codex is not installed"
fi

echo
echo "$pass passed, $fail failed"
[[ $fail -eq 0 ]]
