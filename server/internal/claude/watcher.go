package claude

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/fsnotify/fsnotify"
)

// TitleWatcher watches Claude transcript directories for JSONL writes and
// picks up custom-title changes as they happen.
//
// The default directory, ~/.claude/projects, is always watched. A session
// started with CLAUDE_CONFIG_DIR keeps its transcript somewhere else, so the
// set of watched directories follows the sessions that are bound to a pane:
// Sync adds a directory's projects/ when a session using it appears and drops
// it when the last one is gone. Nothing is globbed for at startup, because such
// directories (dispatch's role homes) are created and removed all the time.
//
// Each watched projects directory is a "root". A root and its immediate
// subdirectories (one per working directory) are watched; transcripts live one
// level down, in <root>/<project>/<session id>.jsonl.
type TitleWatcher struct {
	store      *Store
	reconciler Reconciler
	w          *fsnotify.Watcher

	mu          sync.Mutex
	defaultRoot string
	roots       map[string]map[string]bool // root -> every path watched for it (itself and its subdirs)
}

// StartTitleWatcher creates the watcher, starts watching the default
// directory, and runs until ctx is cancelled.
func StartTitleWatcher(ctx context.Context, store *Store, reconciler Reconciler) (*TitleWatcher, error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	t := &TitleWatcher{
		store:       store,
		reconciler:  reconciler,
		w:           w,
		defaultRoot: ProjectsDir(""),
		roots:       make(map[string]map[string]bool),
	}
	t.Sync(nil)
	if _, ok := t.roots[t.defaultRoot]; !ok {
		log.Printf("claude: projects dir %s does not exist yet; it is watched once it appears", t.defaultRoot)
	}
	go t.run(ctx)
	return t, nil
}

// Sync makes the watched set equal to the default directory plus the given
// configuration directories. It is cheap when nothing changed, so it is called
// after every pane scan. A wanted directory whose projects/ does not exist yet
// (a session that has not written a transcript) is simply tried again on the
// next call.
func (t *TitleWatcher) Sync(configDirs []string) {
	want := make(map[string]bool, len(configDirs)+1)
	if t.defaultRoot != "" {
		want[t.defaultRoot] = true
	}
	for _, d := range configDirs {
		if root := ProjectsDir(d); root != "" {
			want[root] = true
		}
	}

	t.mu.Lock()
	var added []string
	for root, paths := range t.roots {
		if want[root] {
			continue
		}
		for p := range paths {
			_ = t.w.Remove(p) // already gone if the directory was deleted
		}
		delete(t.roots, root)
		log.Printf("claude: stopped watching titles in %s", root)
	}
	for root := range want {
		if _, ok := t.roots[root]; ok {
			continue
		}
		if t.addRootLocked(root) {
			added = append(added, root)
		}
	}
	t.mu.Unlock()

	// A title written before the watch existed produced no event. Read it now.
	for _, root := range added {
		t.catchUp(root, "")
	}
}

// addRootLocked starts watching root and its existing subdirectories. It
// reports false, changing nothing, if root cannot be watched (it does not
// exist yet). Caller holds t.mu.
func (t *TitleWatcher) addRootLocked(root string) bool {
	if err := t.w.Add(root); err != nil {
		return false
	}
	paths := map[string]bool{root: true}
	if entries, err := os.ReadDir(root); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			sub := filepath.Join(root, e.Name())
			if t.w.Add(sub) == nil {
				paths[sub] = true
			}
		}
	}
	t.roots[root] = paths
	if root != t.defaultRoot {
		log.Printf("claude: watching titles in %s", root)
	}
	return true
}

func (t *TitleWatcher) run(ctx context.Context) {
	defer t.w.Close()
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-t.w.Events:
			if !ok {
				return
			}
			t.handleEvent(event)
		case err, ok := <-t.w.Errors:
			if !ok {
				return
			}
			log.Printf("claude: watcher error: %v", err)
		}
	}
}

func (t *TitleWatcher) handleEvent(event fsnotify.Event) {
	if event.Op&(fsnotify.Write|fsnotify.Create) == 0 {
		return
	}

	// A new project subdirectory directly under a root: start watching it, then
	// look inside, because a transcript may have been written into it before
	// the watch was in place.
	if event.Op&fsnotify.Create != 0 {
		if info, err := os.Stat(event.Name); err == nil && info.IsDir() {
			root := filepath.Dir(event.Name)
			t.mu.Lock()
			paths, isRoot := t.roots[root]
			if isRoot && t.w.Add(event.Name) == nil {
				paths[event.Name] = true
			}
			t.mu.Unlock()
			if isRoot {
				t.catchUp(root, event.Name)
			}
			return
		}
	}

	// Only care about .jsonl files.
	if !strings.HasSuffix(event.Name, ".jsonl") {
		return
	}
	handleJSONLChange(event.Name, t.store, t.reconciler)
}

// catchUp reads the title of every still-unnamed session whose transcripts live
// under root, straight from the transcript. With subdir set, only sessions that
// have a transcript in that one project subdirectory are read.
func (t *TitleWatcher) catchUp(root, subdir string) {
	changed := false
	for _, sess := range t.store.Sessions() {
		if sess.Name != "" || ProjectsDir(sess.ConfigDir) != root {
			continue
		}
		if subdir != "" {
			if _, err := os.Stat(filepath.Join(subdir, sess.ID+".jsonl")); err != nil {
				continue
			}
		}
		title, err := ScanSessionTitle(sess.ConfigDir, sess.ID)
		if err != nil || title == "" {
			continue
		}
		if t.store.UpdateName(sess.ID, title) {
			log.Printf("claude: title read session=%s name=%q", sess.ID, title)
			changed = true
		}
	}
	if changed {
		t.reconciler.Reconcile()
	}
}

// Roots returns the directories currently watched (for /healthz and tests).
func (t *TitleWatcher) Roots() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]string, 0, len(t.roots))
	for root := range t.roots {
		out = append(out, root)
	}
	return out
}

func handleJSONLChange(path string, store *Store, reconciler Reconciler) {
	// Extract session ID from filename: <sessionId>.jsonl
	base := filepath.Base(path)
	sessionID := strings.TrimSuffix(base, ".jsonl")
	if sessionID == "" {
		return
	}

	// Only process if we're tracking this session.
	if _, exists := store.Get(sessionID); !exists {
		return
	}

	// Read the last few lines looking for custom-title.
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}

	lines := splitLines(data)
	// Scan last 5 lines (title entries are appended).
	start := len(lines) - 5
	if start < 0 {
		start = 0
	}

	for i := len(lines) - 1; i >= start; i-- {
		var entry struct {
			Type        string `json:"type"`
			CustomTitle string `json:"customTitle"`
			SessionID   string `json:"sessionId"`
		}
		if err := json.Unmarshal(lines[i], &entry); err != nil {
			continue
		}
		if entry.Type == "custom-title" && entry.CustomTitle != "" {
			if store.UpdateName(sessionID, entry.CustomTitle) {
				log.Printf("claude: title updated session=%s name=%q", sessionID, entry.CustomTitle)
				reconciler.Reconcile()
			}
			return
		}
	}
}
