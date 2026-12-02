package claude

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moonstream-labs/tmux-agents/internal/state"
)

// safeReconciler is a Reconciler that may be called from the watcher's
// goroutine while the test reads it.
type safeReconciler struct {
	mu         sync.Mutex
	reconciles int
	recents    []string
}

func (r *safeReconciler) Reconcile() {
	r.mu.Lock()
	r.reconciles++
	r.mu.Unlock()
}

func (r *safeReconciler) AddRecent(_ state.Tool, sessionID, _, _, _ string) {
	r.mu.Lock()
	r.recents = append(r.recents, sessionID)
	r.mu.Unlock()
}

func writeTranscript(t *testing.T, configDir, project, sessionID string, titles ...string) string {
	t.Helper()
	dir := filepath.Join(configDir, "projects", project)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString(`{"type":"user","message":"hello"}` + "\n")
	for _, title := range titles {
		fmt.Fprintf(&b, `{"type":"custom-title","customTitle":%q,"sessionId":%q}`+"\n", title, sessionID)
	}
	path := filepath.Join(dir, sessionID+".jsonl")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func appendTitle(t *testing.T, path, sessionID, title string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fmt.Fprintf(f, `{"type":"custom-title","customTitle":%q,"sessionId":%q}`+"\n", title, sessionID)
}

// waitFor polls until cond holds; the watcher works on another goroutine.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", what)
}

func nameOf(store *Store, id string) string {
	for _, s := range store.Sessions() {
		if s.ID == id {
			return s.Name
		}
	}
	return ""
}

// A session's title is read from the configuration directory it runs under,
// not from the default one.
func TestTitleIsReadFromTheSessionsOwnConfigDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	roleHome := filepath.Join(t.TempDir(), "orchestrator", "home")

	// The same session id has a transcript in both places, with different titles.
	writeTranscript(t, roleHome, "-repo", "sid", "first name", "repo-orchestrator")
	writeTranscript(t, filepath.Join(home, ".claude"), "-other", "sid", "from the default dir")
	writeTranscript(t, filepath.Join(home, ".claude"), "-other", "only-default", "plain")

	if got, err := ScanSessionTitle(roleHome, "sid"); err != nil || got != "repo-orchestrator" {
		t.Errorf("ScanSessionTitle(roleHome) = %q, %v; want the last title in the role home", got, err)
	}
	if got, err := ScanSessionTitle("", "sid"); err != nil || got != "from the default dir" {
		t.Errorf(`ScanSessionTitle("") = %q, %v; want the default directory's title`, got, err)
	}
	if !HasTranscript(roleHome, "sid") || !HasTranscript("", "only-default") {
		t.Error("HasTranscript should find each transcript in its own directory")
	}
	if HasTranscript(roleHome, "only-default") {
		t.Error("a transcript in the default directory is not one in the role home")
	}
	if _, err := ScanSessionTitle(roleHome, "only-default"); err == nil {
		t.Error("ScanSessionTitle should fail for a session with no transcript in that directory")
	}
}

// Bind records where a session's files are; ConfigDirs lists the non-default
// directories that bound sessions use, each once.
func TestStoreTracksConfigDirs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	def := filepath.Join(home, ".claude")
	s := NewStore()

	s.Bind("plain", "/proj", "w:1.1", 1, def)
	s.Bind("unknown-dir", "/proj", "w:2.1", 2, "")
	if dirs := s.ConfigDirs(); len(dirs) != 0 {
		t.Fatalf("default and unknown directories are not extra ones, got %v", dirs)
	}

	sess, _, _ := s.Bind("orch", "/repo", "w:3.1", 3, "/state/orchestrator/home")
	if sess.ConfigDir != "/state/orchestrator/home" || sess.InDefaultConfigDir() {
		t.Fatalf("bound session = %+v, want it to record its config dir", sess)
	}
	s.Bind("dir-a", "/repo", "w:4.1", 4, "/state/12/home/director")
	s.Bind("dir-b", "/repo", "w:5.1", 5, "/state/12/home/director") // same dir, another pane
	s.Ensure("headless", "/repo")                                   // known to hooks only, no pane

	dirs := s.ConfigDirs()
	sort.Strings(dirs)
	want := []string{"/state/12/home/director", "/state/orchestrator/home"}
	if strings.Join(dirs, "|") != strings.Join(want, "|") {
		t.Fatalf("ConfigDirs = %v, want %v", dirs, want)
	}

	// A rebind that does not know the directory must not forget it.
	if sess, _, _ := s.Bind("orch", "/repo", "w:3.1", 3, ""); sess.ConfigDir != "/state/orchestrator/home" {
		t.Errorf("rebind without a directory cleared it: %+v", sess)
	}

	// A directory drops out with its last session.
	s.Remove("dir-a")
	if len(s.ConfigDirs()) != 2 {
		t.Error("one of two sessions left: the directory is still in use")
	}
	s.Remove("dir-b")
	if dirs := s.ConfigDirs(); len(dirs) != 1 || dirs[0] != "/state/orchestrator/home" {
		t.Errorf("after its last session ended the directory should drop out, got %v", dirs)
	}
}

// The name in a session file is applied when the file's name changes, and a
// newer name from the transcript is not undone by the file's older one.
func TestApplyFileName(t *testing.T) {
	s := NewStore()
	s.Bind("sid", "/repo", "w:1.1", 1, "/state/home")

	if !s.ApplyFileName("sid", "repo-orchestrator") || nameOf(s, "sid") != "repo-orchestrator" {
		t.Fatal("the first name read from the file is applied")
	}
	if s.ApplyFileName("sid", "repo-orchestrator") {
		t.Error("the same name again changes nothing")
	}
	// A rename arrives through the transcript while the file still has the old name.
	s.UpdateName("sid", "renamed-in-transcript")
	if s.ApplyFileName("sid", "repo-orchestrator") || nameOf(s, "sid") != "renamed-in-transcript" {
		t.Error("an unchanged file name must not undo a newer name")
	}
	// The file catches up, or reports a rename of its own.
	if !s.ApplyFileName("sid", "renamed-in-file") || nameOf(s, "sid") != "renamed-in-file" {
		t.Error("a changed file name is applied")
	}
	if s.ApplyFileName("sid", "") || s.ApplyFileName("missing", "x") {
		t.Error("an empty name or an unknown session changes nothing")
	}
}

// The watcher follows a session into its configuration directory: it starts
// watching when the session appears, reads a title written before the watch
// existed, sees later renames, and stops watching when the session is gone.
func TestTitleWatcherFollowsConfigDirs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".claude", "projects"), 0o755); err != nil {
		t.Fatal(err)
	}
	roleHome := filepath.Join(t.TempDir(), "orchestrator", "home")
	roleRoot := filepath.Join(roleHome, "projects")

	store, rec := NewStore(), &safeReconciler{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w, err := StartTitleWatcher(ctx, store, rec)
	if err != nil {
		t.Fatal(err)
	}
	watched := func(root string) bool {
		for _, r := range w.Roots() {
			if r == root {
				return true
			}
		}
		return false
	}
	if !watched(filepath.Join(home, ".claude", "projects")) {
		t.Fatal("the default projects directory is always watched")
	}

	// A session binds in a role home that has no transcript directory yet.
	store.Bind("orch", "/repo", "w:1.1", 10, roleHome)
	w.Sync(store.ConfigDirs())
	if watched(roleRoot) {
		t.Fatal("a projects directory that does not exist cannot be watched yet")
	}

	// The session writes its transcript, title included, before any watch
	// exists. The next sync starts the watch and reads the title it missed.
	path := writeTranscript(t, roleHome, "-repo", "orch", "repo-orchestrator")
	w.Sync(store.ConfigDirs())
	if !watched(roleRoot) {
		t.Fatal("the role home's projects directory should now be watched")
	}
	if got := nameOf(store, "orch"); got != "repo-orchestrator" {
		t.Fatalf("name after catch-up = %q, want repo-orchestrator", got)
	}

	// A later rename arrives as a write to the transcript.
	appendTitle(t, path, "orch", "renamed")
	waitFor(t, "the rename to be picked up", func() bool { return nameOf(store, "orch") == "renamed" })

	// A second session in the same role home, in a project directory that is
	// created only now: the new directory is watched and its title is read.
	store.Bind("orch-2", "/elsewhere", "w:2.1", 11, roleHome)
	writeTranscript(t, roleHome, "-elsewhere", "orch-2", "second")
	waitFor(t, "the title in a new project directory", func() bool { return nameOf(store, "orch-2") == "second" })

	// Sessions end: the role home is no longer watched, the default still is.
	store.Remove("orch")
	store.Remove("orch-2")
	w.Sync(store.ConfigDirs())
	if watched(roleRoot) {
		t.Error("a directory no session uses should not be watched")
	}
	if !watched(filepath.Join(home, ".claude", "projects")) {
		t.Error("the default directory must stay watched")
	}

	// Removing the directory itself (a cycle closing) must not upset the watcher.
	store.Bind("gone", "/repo", "w:3.1", 12, roleHome)
	w.Sync(store.ConfigDirs())
	if err := os.RemoveAll(roleHome); err != nil {
		t.Fatal(err)
	}
	store.Remove("gone")
	w.Sync(store.ConfigDirs())
	if watched(roleRoot) {
		t.Error("a removed directory should not stay in the watched set")
	}
}

// An ordinary session's title still arrives through the default directory.
func TestTitleWatcherDefaultDirStillWorks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	def := filepath.Join(home, ".claude")
	path := writeTranscript(t, def, "-proj", "plain")

	store, rec := NewStore(), &safeReconciler{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := StartTitleWatcher(ctx, store, rec); err != nil {
		t.Fatal(err)
	}
	store.Bind("plain", "/proj", "w:1.1", 1, def)

	appendTitle(t, path, "plain", "my-feature")
	waitFor(t, "the title of a default-directory session", func() bool { return nameOf(store, "plain") == "my-feature" })
}

// Recent resumes a session with `claude -r <id>`, which looks in ~/.claude. A
// session that ended in another configuration directory is therefore not
// listed there, while an ordinary one still is.
func TestSessionEndListsOnlyDefaultDirSessionsInRecent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	store, rec := NewStore(), &fakeReconciler{}
	h := NewHandler(store, rec)

	store.Bind("plain", "/proj", "w:1.1", 1, filepath.Join(home, ".claude"))
	store.Bind("orch", "/repo", "w:2.1", 2, "/state/orchestrator/home")

	for _, id := range []string{"plain", "orch"} {
		body := fmt.Sprintf(`{"session_id":%q,"cwd":"/x","hook_event_name":"SessionEnd"}`, id)
		h.handleHook(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/claude/hook", strings.NewReader(body)))
	}

	if len(rec.recents) != 1 || rec.recents[0] != "plain" {
		t.Errorf("Recent = %v, want only the default-directory session", rec.recents)
	}
	if rec.reconciles != 2 {
		t.Errorf("both sessions left a pane, so both ends are visible; reconciled %d times", rec.reconciles)
	}
	if len(store.Sessions()) != 0 {
		t.Error("both sessions should be gone from the store")
	}
}
