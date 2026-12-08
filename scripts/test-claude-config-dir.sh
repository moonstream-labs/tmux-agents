#!/usr/bin/env bash
# test-claude-config-dir.sh -- end-to-end check that the server follows Claude
# sessions wherever their files are: the default ~/.claude, or another
# directory given with CLAUDE_CONFIG_DIR (a dispatch "role home").
#
#   scripts/test-claude-config-dir.sh        exit 0 if every check passes
#
# It is safe to run beside live sessions. Nothing here touches the real tmux
# server, the real tmux-agents service on port 7077, or ~/.claude:
#   - tmux:    a separate server on its own socket (`tmux -L ta-e2e-<pid>`). The
#              test build of tmux-agent-server reaches tmux only through a shim
#              that adds that -L, so it cannot see or write to the default one.
#   - server:  built from this working tree into a temporary directory, run on a
#              free port with its own state directory and its own HOME.
#   - claude:  stand-ins. A copy of sleep(1) named `claude` gives a pane whose
#              command is "claude" with whatever environment the test sets; the
#              test writes the session file and transcript that a real claude
#              would write. No login, no model call, no real session.
# It needs go, tmux, sqlite3, curl and pgrep. It takes about 40 seconds, most of
# it waiting for the server's 5-second pane scan.
set -u

repo="$(cd "$(dirname "$0")/.." && pwd)"
T="$(mktemp -d)"
SOCK="ta-e2e-$$"
tm() { command tmux -L "$SOCK" "$@"; }
srv_pid=""; headless_pid=""
cleanup() {
  [[ -n "$srv_pid" ]] && kill "$srv_pid" 2>/dev/null
  [[ -n "$headless_pid" ]] && kill "$headless_pid" 2>/dev/null
  tm kill-server 2>/dev/null          # the isolated server only: -L is always passed
  rm -f "${TMUX_TMPDIR:-/tmp}/tmux-$(id -u)/$SOCK"   # its socket file, which tmux leaves behind
  rm -rf "$T"
}
trap cleanup EXIT

pass=0; fail=0
ok()   { pass=$((pass + 1)); printf '  ok    %s\n' "$1"; }
bad()  { fail=$((fail + 1)); printf '  FAIL  %s\n        %s\n' "$1" "$2"; }
check() { # description, actual, expected
  if [[ "$2" == "$3" ]]; then ok "$1"; else bad "$1" "got: [$2]  want: [$3]"; fi
}
wait_s() { ping -c "$(($1 + 1))" -i 1 127.0.0.1 >/dev/null 2>&1 || sleep "$1"; }   # N pings take N-1 seconds

for tool in go tmux sqlite3 curl pgrep; do
  command -v "$tool" >/dev/null 2>&1 || { echo "missing: $tool"; exit 2; }
done

# ---- build and lay out ------------------------------------------------------
mkdir -p "$T/bin" "$T/fake" "$T/home" "$T/state"
( cd "$repo/server" && go build -o "$T/tmux-agent-server" ./cmd/tmux-agent-server ) || { echo "build failed"; exit 2; }
cp "$(command -v sleep)" "$T/fake/claude"
cp "$(command -v sleep)" "$T/fake/2.1.999"         # claude started through its link's resolved path
real_tmux="$(command -v tmux)"
printf '#!/bin/sh\nexec %s -L %s "$@"\n' "$real_tmux" "$SOCK" > "$T/bin/tmux"; chmod +x "$T/bin/tmux"

DEFAULT="$T/home/.claude"                          # the test server's default config dir
ORCH="$T/dispatch/o/r/orchestrator/home"           # a role home
DIRECTOR="$T/dispatch/o/r/12/home/director"        # another one
mkdir -p "$DEFAULT/projects" "$ORCH" "$DIRECTOR"

port=""
for p in 17177 17178 17179 17180 17181; do
  if ! (exec 3<>"/dev/tcp/127.0.0.1/$p") 2>/dev/null; then port=$p; break; fi
done
[[ -n "$port" ]] || { echo "no free test port"; exit 2; }
URL="http://127.0.0.1:$port"

# ---- isolated tmux server and its panes -------------------------------------
env -u CLAUDE_CONFIG_DIR -u TMUX -u TMUX_PANE "$real_tmux" -L "$SOCK" -f /dev/null \
  new-session -d -s e2e -n holder -x 120 -y 30 "sleep 900"
tm new-window -d -n orch     "env CLAUDE_CONFIG_DIR=$ORCH $T/fake/claude 900"
tm new-window -d -n director "env CLAUDE_CONFIG_DIR=$DIRECTOR $T/fake/claude 900"
tm new-window -d -n plain    "$T/fake/claude 900"
tm new-window -d -n welcome  "env CLAUDE_CONFIG_DIR=$T/dispatch/o/r/13/home/actor $T/fake/claude 900"
tm new-window -d -n byversion "env CLAUDE_CONFIG_DIR=$T/dispatch/o/r/14/home/reviewer $T/fake/2.1.999 900"
tm new-window -d -n notclaude "$T/fake/2.1.999 900"   # same command name, but no session file anywhere
# A headless turn: a claude process with a role home and a session file, in NO pane.
env CLAUDE_CONFIG_DIR="$ORCH" "$T/fake/claude" 900 & headless_pid=$!
wait_s 1

target_of() { tm list-panes -a -F '#{window_name} #{session_name}:#{window_index}.#{pane_index}' | awk -v w="$1" '$1==w{print $2}'; }
claude_pid_of() { # the stand-in under a window's pane: the pane process itself, or its only child
  local pp; pp="$(tm list-panes -a -F '#{window_name} #{pane_pid}' | awk -v w="$1" '$1==w{print $2}')"
  case "$(cat "/proc/$pp/comm" 2>/dev/null)" in claude|2.1.999) echo "$pp" ;; *) pgrep -P "$pp" | head -1 ;; esac
}
session_file() { # config dir, pid, session id, cwd, name ("" for none)
  mkdir -p "$1/sessions"
  if [[ -n "$5" ]]; then
    printf '{"pid":%s,"sessionId":"%s","cwd":"%s","kind":"interactive","name":"%s","nameSource":"user"}\n' "$2" "$3" "$4" "$5" > "$1/sessions/$2.json"
  else
    printf '{"pid":%s,"sessionId":"%s","cwd":"%s","kind":"interactive"}\n' "$2" "$3" "$4" > "$1/sessions/$2.json"
  fi
}
transcript_title() { # config dir, project, session id, title  (appends)
  mkdir -p "$1/projects/$2"
  printf '{"type":"custom-title","customTitle":"%s","sessionId":"%s"}\n' "$4" "$3" >> "$1/projects/$2/$3.jsonl"
}
row() { sqlite3 "$T/state/state.db" "SELECT IFNULL(session_id,'') || '|' || IFNULL(name,'') || '|' || state FROM panes WHERE target='$1' AND tool='claude';" 2>/dev/null; }
hook() { curl -sf -X POST "$URL/claude/hook" -H 'Content-Type: application/json' \
           -d "{\"session_id\":\"$1\",\"cwd\":\"/repo\",\"hook_event_name\":\"$2\"}" >/dev/null; }

T_ORCH="$(target_of orch)"; T_DIR="$(target_of director)"; T_PLAIN="$(target_of plain)"; T_WELCOME="$(target_of welcome)"
T_VER="$(target_of byversion)"; T_NOT="$(target_of notclaude)"
P_ORCH="$(claude_pid_of orch)"; P_DIR="$(claude_pid_of director)"; P_PLAIN="$(claude_pid_of plain)"; P_VER="$(claude_pid_of byversion)"

echo "setup"
check "the stand-in panes report the command tmux-agents looks for" \
  "$(tm list-panes -a -F '#{window_name}=#{pane_current_command}' | grep -v holder | sort | paste -sd' ')" \
  "byversion=2.1.999 director=claude notclaude=2.1.999 orch=claude plain=claude welcome=claude"

# What each claude would have written by the time its prompt is up.
session_file "$ORCH"     "$P_ORCH"       sess-orch     /repo ta-test-orchestrator    # named with -n
session_file "$DIRECTOR" "$P_DIR"        sess-director /repo ""                      # no name in the file ...
transcript_title "$DIRECTOR" -repo sess-director ta-test-director-12                 # ... only in its transcript
session_file "$DEFAULT"  "$P_PLAIN"      sess-plain    /proj ""                      # an ordinary session
transcript_title "$DEFAULT" -proj sess-plain plain-title
session_file "$ORCH"     "$headless_pid" sess-headless /repo headless-turn           # in no pane
session_file "$T/dispatch/o/r/14/home/reviewer" "$P_VER" sess-reviewer /repo ta-test-reviewer
# "welcome" has a role home but no session file yet (login / welcome screen).

# ---- the server under test ---------------------------------------------------
# A UTF-8 locale is required: without one tmux replaces the tab characters the
# server's list-panes format relies on, and no pane is recognised at all. The
# real service has LANG set by the user session.
env -i HOME="$T/home" PATH="$T/bin:/usr/bin:/bin" LANG=C.UTF-8 "$T/tmux-agent-server" -port "$port" -state-dir "$T/state" > "$T/server.log" 2>&1 &
srv_pid=$!
for _ in 1 2 3 4 5 6 7 8 9 10; do curl -sf "$URL/healthz" >/dev/null 2>&1 && break; wait_s 1; done
curl -sf "$URL/healthz" >/dev/null 2>&1 || { echo "test server did not start"; cat "$T/server.log"; exit 2; }
wait_s 7                                            # one full pane scan (every 5 s)

echo "binding and names"
check "a role-home session is bound to its pane under its -n name"      "$(row "$T_ORCH")"  "sess-orch|ta-test-orchestrator|idle"
check "a role-home session named only in its transcript gets that name" "$(row "$T_DIR")"   "sess-director|ta-test-director-12|idle"
# Its file existed when the server started, so startup recovery registered it
# first; a recovered session's state is "unknown" until its first hook.
check "an ordinary session under the default directory still binds"     "$(row "$T_PLAIN")" "sess-plain|plain-title|unknown"
check "a role-home process with no session file yet is not bound"       "$(row "$T_WELCOME")" ""
check "a headless process in no pane never appears" \
  "$(sqlite3 "$T/state/state.db" "SELECT count(*) FROM panes WHERE session_id='sess-headless';")" "0"
check "a session whose pane command is a bare version number is bound"  "$(row "$T_VER")"   "sess-reviewer|ta-test-reviewer|idle"
check "another program with a version-like name is not"                 "$(row "$T_NOT")"   ""
check "exactly the four sessions are shown" "$(sqlite3 "$T/state/state.db" "SELECT count(*) FROM panes WHERE tool='claude';")" "4"

echo "state follows the hooks"
hook sess-orch UserPromptSubmit;  wait_s 1; check "prompt submitted: running"      "$(row "$T_ORCH")" "sess-orch|ta-test-orchestrator|running"
hook sess-orch PermissionRequest; wait_s 1; check "permission asked: permission"   "$(row "$T_ORCH")" "sess-orch|ta-test-orchestrator|permission"
hook sess-orch Stop;              wait_s 1; check "turn finished: idle"            "$(row "$T_ORCH")" "sess-orch|ta-test-orchestrator|idle"
hook sess-plain UserPromptSubmit; wait_s 1; check "the ordinary session too"       "$(row "$T_PLAIN")" "sess-plain|plain-title|running"
hook sess-headless UserPromptSubmit; wait_s 1
check "a hook from the headless process does not make it appear" \
  "$(sqlite3 "$T/state/state.db" "SELECT count(*) FROM panes WHERE session_id='sess-headless';")" "0"

echo "state follows the session file's own status, which outranks a later hook"
# The process writes "status" into its session file; the server reads it about
# once a second. "waiting" means a dialog is open. One session reports under one
# id for its main thread and every background agent, so while an agent's prompt
# is open, tool-call hooks from the others keep arriving. They must not hide it.
REVIEWER="$T/dispatch/o/r/14/home/reviewer"
status_file() { # status, waitingFor ("" for none): rewrites the reviewer's session file
  local now; now="$(date +%s%3N)"
  printf '{"pid":%s,"sessionId":"sess-reviewer","cwd":"/repo","kind":"interactive","name":"ta-test-reviewer","nameSource":"user","status":"%s","statusUpdatedAt":%s%s}\n' \
    "$P_VER" "$1" "$now" "${2:+,\"waitingFor\":\"$2\"}" > "$REVIEWER/sessions/$P_VER.json"
}
hook_agent() { curl -sf -X POST "$URL/claude/hook" -H 'Content-Type: application/json' \
           -d "{\"session_id\":\"$1\",\"cwd\":\"/repo\",\"hook_event_name\":\"$2\",\"agent_id\":\"a1b2c3\",\"agent_type\":\"general-purpose\"}" >/dev/null; }
R="sess-reviewer|ta-test-reviewer"
status_file busy; hook sess-reviewer UserPromptSubmit; wait_s 2
check "busy in the file, prompt submitted: running"                     "$(row "$T_VER")" "$R|running"
hook_agent sess-reviewer PermissionRequest; status_file waiting "permission prompt"; wait_s 2
check "an agent asks permission, the file says waiting: permission"     "$(row "$T_VER")" "$R|permission"
hook sess-reviewer PreToolUse; wait_s 1
check "the main thread's next tool call does not hide the open prompt"  "$(row "$T_VER")" "$R|permission"
hook_agent sess-reviewer PreToolUse; hook sess-reviewer PreToolUse; wait_s 2
check "nor do further tool calls, a second later"                       "$(row "$T_VER")" "$R|permission"
status_file busy; wait_s 2
check "the prompt is answered (file says busy): running, with no hook"  "$(row "$T_VER")" "$R|running"
hook_agent sess-reviewer Stop; wait_s 1
check "a background agent finishing does not idle the session"          "$(row "$T_VER")" "$R|running"
status_file waiting "permission prompt"; wait_s 2
check "a prompt that sends no permission hook is still shown"           "$(row "$T_VER")" "$R|permission"
status_file idle; wait_s 2
check "refused with Esc (file says idle, no Stop hook): idle"           "$(row "$T_VER")" "$R|idle"

echo "renames"
transcript_title "$DIRECTOR" -repo sess-director renamed-in-transcript; wait_s 2
check "a rename written to a role-home transcript is seen at once"      "$(row "$T_DIR")"  "sess-director|renamed-in-transcript|idle"
session_file "$ORCH" "$P_ORCH" sess-orch /repo renamed-in-file; wait_s 7
check "a rename in the session file is seen on the next scan"           "$(row "$T_ORCH")" "sess-orch|renamed-in-file|idle"
wait_s 6
check "and the transcript rename is not undone by later scans"          "$(row "$T_DIR")"  "sess-director|renamed-in-transcript|idle"

echo "the session file appears late (after login)"
P_WELCOME="$(claude_pid_of welcome)"
session_file "$T/dispatch/o/r/13/home/actor" "$P_WELCOME" sess-actor /repo ta-test-actor; wait_s 7
check "it is bound once the file exists"                                "$(row "$T_WELCOME")" "sess-actor|ta-test-actor|idle"

echo "watched directories follow the sessions"
dirs() { curl -sf "$URL/healthz" | python3 -c 'import json,sys; print(len(json.load(sys.stdin).get("claude_config_dirs") or []))'; }
check "four role homes are in use" "$(dirs)" "4"
tm kill-window -t e2e:director; wait_s 7
check "the director's pane closed: its session is gone"                 "$(row "$T_DIR")" ""
check "and its role home is no longer in use"                           "$(dirs)" "3"
check "a role-home session that ended is not listed in Recent" \
  "$(sqlite3 "$T/state/state.db" "SELECT count(*) FROM recent WHERE session_id='sess-director';")" "0"
hook sess-plain SessionEnd; wait_s 1
check "an ordinary session that ended is listed in Recent" \
  "$(sqlite3 "$T/state/state.db" "SELECT count(*) FROM recent WHERE session_id='sess-plain';")" "1"
rm -rf "$ORCH"; tm kill-window -t e2e:orch; wait_s 7
check "a role home deleted with its session leaves the server running"  "$(curl -sf "$URL/healthz" >/dev/null && echo up)" "up"
check "two role homes left in use"                                      "$(dirs)" "2"

echo
if [[ $fail -ne 0 ]]; then echo "--- server log"; cat "$T/server.log"; fi
echo "$pass passed, $fail failed"
[[ $fail -eq 0 ]]
