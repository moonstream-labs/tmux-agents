package claude

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moonstream-labs/tmux-agents/internal/state"
)

// A session's state comes from two sources: hooks, and the status the process
// writes into its own session file. These tests pin how the two combine (see
// Session.resolve). The sequences are the ones observed with a real session on
// 2026-12-07, when a background agent's permission prompt was overwritten by
// the main thread's next tool call.

func boundStore(t *testing.T) *Store {
	t.Helper()
	s := NewStore()
	s.Bind("sess", "/repo", "main:1.1", 100, "")
	return s
}

func stateOf(t *testing.T, s *Store) state.SessionState {
	t.Helper()
	sess, ok := s.Get("sess")
	if !ok {
		t.Fatal("session missing")
	}
	return sess.State
}

// later returns a time safely after every hook sent so far: hook times are the
// server's clock, file times are the process's, and both are "now" in real use.
func later() time.Time { return time.Now().Add(time.Second) }

func TestWaitingInTheSessionFileOutlastsOtherHooks(t *testing.T) {
	s := boundStore(t)
	s.SetState("sess", state.StateRunning)
	s.ApplyFileStatus("sess", "busy", time.Now().Add(-time.Minute))

	// A background agent asks for permission: the hook, then the file.
	s.SetState("sess", state.StatePermission)
	if got := stateOf(t, s); got != state.StatePermission {
		t.Fatalf("after the permission hook: %s", got)
	}
	if !s.ApplyFileStatus("sess", "waiting", time.Now()) && stateOf(t, s) != state.StatePermission {
		t.Fatalf("file says waiting: %s", stateOf(t, s))
	}

	// The main thread and other agents keep making tool calls while the
	// prompt is open. Each used to flip the pane back to running.
	for i := 0; i < 3; i++ {
		s.SetState("sess", state.StateRunning)
		if got := stateOf(t, s); got != state.StatePermission {
			t.Fatalf("tool call %d during an open prompt showed %s, want permission", i, got)
		}
	}

	// The prompt is answered: the file says busy again, with a newer time.
	if !s.ApplyFileStatus("sess", "busy", later()) {
		t.Fatal("answering the prompt should change what the pane shows")
	}
	if got := stateOf(t, s); got != state.StateRunning {
		t.Fatalf("after the prompt was answered: %s, want running", got)
	}
}

func TestWaitingIsShownEvenWithNoPermissionHook(t *testing.T) {
	// A prompt for which no hook is sent (a sandboxed command's network
	// request, a dialog that is not a tool permission) is still a prompt.
	s := boundStore(t)
	s.SetState("sess", state.StateRunning)
	if !s.ApplyFileStatus("sess", "waiting", time.Now()) {
		t.Fatal("waiting should change what the pane shows")
	}
	if got := stateOf(t, s); got != state.StatePermission {
		t.Fatalf("got %s, want permission", got)
	}
}

func TestARefusedPromptDoesNotLeaveThePaneOnPermission(t *testing.T) {
	// Esc on a prompt ends the turn without a Stop hook. Before the file was
	// read the pane stayed on "permission" until the next prompt was typed.
	s := boundStore(t)
	s.SetState("sess", state.StatePermission)
	s.ApplyFileStatus("sess", "waiting", time.Now())
	s.ApplyFileStatus("sess", "idle", later())
	if got := stateOf(t, s); got != state.StateIdle {
		t.Fatalf("got %s, want idle", got)
	}
}

func TestANewerHookBeatsAnOlderFileStatus(t *testing.T) {
	s := boundStore(t)
	s.ApplyFileStatus("sess", "idle", time.Now().Add(-time.Hour))
	if got := stateOf(t, s); got != state.StateIdle {
		t.Fatalf("got %s, want idle", got)
	}
	s.SetState("sess", state.StateRunning) // a prompt was just submitted
	if got := stateOf(t, s); got != state.StateRunning {
		t.Fatalf("got %s, want running: the hook is newer than the file's idle", got)
	}
	// The file catching up with the same news changes nothing visible.
	if s.ApplyFileStatus("sess", "busy", later()) {
		t.Fatal("busy after a running hook should not count as a visible change")
	}
}

func TestAFileWithNoStatusLeavesHooksInCharge(t *testing.T) {
	s := boundStore(t)
	s.SetState("sess", state.StatePermission)
	if s.ApplyFileStatus("sess", "", time.Time{}) {
		t.Fatal("an empty status must be ignored")
	}
	s.SetState("sess", state.StateRunning)
	if got := stateOf(t, s); got != state.StateRunning {
		t.Fatalf("got %s, want running (hooks only, as before the status was read)", got)
	}
}

func TestAnUnchangedFileIsNotAChange(t *testing.T) {
	s := boundStore(t)
	at := time.Now()
	s.ApplyFileStatus("sess", "waiting", at)
	if s.ApplyFileStatus("sess", "waiting", at) {
		t.Fatal("the same status and time, read again a second later, is not a change")
	}
}

func TestARecoveredSessionTakesItsStateFromTheFile(t *testing.T) {
	// Found already running at server start: "unknown" until something is
	// heard. The file is read within a second and says what it is doing.
	s := NewStore()
	s.Register("sess", "/repo")
	s.MarkUnknown("sess")
	s.Bind("sess", "/repo", "main:1.1", 100, "")
	if got := stateOf(t, s); got != state.StateUnknown {
		t.Fatalf("got %s, want unknown", got)
	}
	s.ApplyFileStatus("sess", "busy", time.Now().Add(-time.Minute))
	if got := stateOf(t, s); got != state.StateRunning {
		t.Fatalf("got %s, want running", got)
	}
}

// postRaw sends one hook with an exact JSON body (the helper in handler_test.go
// only sets the event and the session id; these tests need agent_id too).
func postRaw(t *testing.T, h *Handler, body string) {
	t.Helper()
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	req := httptest.NewRequest("POST", "/claude/hook", strings.NewReader(body))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("hook returned %d", rec.Code)
	}
}

func TestABackgroundAgentsStopDoesNotIdleTheSession(t *testing.T) {
	s := boundStore(t)
	h := NewHandler(s, &fakeReconciler{})
	postRaw(t, h, `{"session_id":"sess","hook_event_name":"PreToolUse","tool_name":"Bash"}`)
	postRaw(t, h, `{"session_id":"sess","hook_event_name":"Stop","agent_id":"a1b2","agent_type":"general-purpose"}`)
	if got := stateOf(t, s); got != state.StateRunning {
		t.Fatalf("an agent's Stop made the session %s; the main thread is still working", got)
	}
	postRaw(t, h, `{"session_id":"sess","hook_event_name":"Stop"}`)
	if got := stateOf(t, s); got != state.StateIdle {
		t.Fatalf("the main thread's Stop left the session %s, want idle", got)
	}
}

func TestABackgroundAgentsPermissionRequestCounts(t *testing.T) {
	s := boundStore(t)
	h := NewHandler(s, &fakeReconciler{})
	postRaw(t, h, `{"session_id":"sess","hook_event_name":"PermissionRequest","tool_name":"Bash","agent_id":"a1b2"}`)
	if got := stateOf(t, s); got != state.StatePermission {
		t.Fatalf("got %s, want permission", got)
	}
}
