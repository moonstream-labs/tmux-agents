package claude

import (
	"sync"
	"time"

	"github.com/moonstream-labs/tmux-agents/internal/state"
)

type Session struct {
	ID         string
	Name       string
	PaneTarget string
	CWD        string
	// PID is the claude process whose <config dir>/sessions/<pid>.json named
	// this session (0 if unknown). The scanner re-reads that file each pass to
	// notice the process switching to a different session.
	PID int
	// ConfigDir is the Claude configuration directory the session's process
	// uses, learned from the process when its pane is bound. Empty means not
	// known yet, which is treated as the default (~/.claude). It is where the
	// session's transcript, and so its title, is looked up.
	ConfigDir string
	// FileName is the user-given name last read from the session file. It is
	// kept so that the file's name is applied when IT changes, not on every
	// scan: a rename that arrived through the transcript is then never undone
	// by an older value still sitting in the file.
	FileName string
	// State is what the pane shows. It is derived (see resolve) from the two
	// things the server hears about a session:
	//
	//   - hooks: hookState is the state the last hook implied, hookAt when it
	//     arrived. Instant, but a session has ONE stream of hooks for its main
	//     thread and all its background agents, so "the last hook" says little
	//     about the session as a whole.
	//   - the process's own session file: fileStatus ("busy", "idle",
	//     "waiting") and fileStatusAt, when the process says it changed. Read
	//     about once a second; it is the process's own account of itself.
	State        state.SessionState
	hookState    state.SessionState
	hookAt       time.Time
	fileStatus   string
	fileStatusAt time.Time
	UpdatedAt    time.Time
}

// resolve recomputes State from the hook state and the session file's status,
// and reports whether it changed.
//
//   - The file says "waiting": a dialog is open and needs the user. That is
//     shown whatever the hooks say. This is the case that was wrong before
//     2026-12-07: a background agent's permission prompt set the state, and
//     the next tool call by the main thread or another agent, seconds later,
//     set it back to running while the prompt was still on screen.
//   - Otherwise the newer of the two wins. A hook is usually first (it is
//     instant); the file corrects it when it speaks later, e.g. "busy" the
//     moment a prompt is answered, or "idle" after a prompt is refused with
//     Esc, for which no hook is sent at all.
//   - A file with no status (an older Claude Code) leaves the hooks in charge.
func (sess *Session) resolve() bool {
	st := sess.hookState
	switch sess.fileStatus {
	case "waiting":
		st = state.StatePermission
	case "busy":
		if !sess.fileStatusAt.Before(sess.hookAt) {
			st = state.StateRunning
		}
	case "idle":
		if !sess.fileStatusAt.Before(sess.hookAt) {
			st = state.StateIdle
		}
	}
	changed := st != sess.State
	sess.State = st
	return changed
}

// newSession returns a session in the state every new session starts in.
func newSession(id, cwd string) *Session {
	return &Session{
		ID:        id,
		CWD:       cwd,
		State:     state.StateIdle,
		hookState: state.StateIdle,
		UpdatedAt: time.Now(),
	}
}

// pendingReg is a pre-registration from the claude() wrapper, made before the
// session is known to the server. Bind claims it by pane target.
type pendingReg struct {
	Name       string
	PaneTarget string
	CWD        string
	CreatedAt  time.Time
}

type Store struct {
	mu       sync.RWMutex
	sessions map[string]*Session // sessionID -> Session
	pending  []pendingReg
}

func NewStore() *Store {
	return &Store{
		sessions: make(map[string]*Session),
	}
}

func (s *Store) Get(sessionID string) (*Session, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sess, ok := s.sessions[sessionID]
	return sess, ok
}

// SetState records a session's state. It reports whether the change is visible
// -- i.e. the session is bound to a pane and so appears in ActivePanes. A
// session that is known but not yet bound still remembers the state (returning
// false), so it is correct the moment the scanner binds its pane.
func (s *Store) SetState(sessionID string, st state.SessionState) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[sessionID]
	if !ok {
		return false
	}
	sess.hookState = st
	sess.hookAt = time.Now()
	sess.resolve()
	sess.UpdatedAt = sess.hookAt
	return sess.PaneTarget != ""
}

// ApplyFileStatus records what the session's process says about itself in its
// session file (status, and when it last changed) and reports whether that
// changed what a pane shows. An empty status (the file has none) is ignored.
// Called about once a second for every bound session, so it does nothing when
// the file says what it said last time.
func (s *Store) ApplyFileStatus(sessionID, status string, at time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[sessionID]
	if !ok || status == "" {
		return false
	}
	if sess.fileStatus == status && sess.fileStatusAt.Equal(at) {
		return false
	}
	sess.fileStatus, sess.fileStatusAt = status, at
	if !sess.resolve() {
		return false
	}
	sess.UpdatedAt = time.Now()
	return sess.PaneTarget != ""
}

// MarkUnknown sets a session's state to "unknown": it was found already
// running when the server started, and nothing has been heard from it yet. Its
// session file, read moments later, replaces this with the real state.
func (s *Store) MarkUnknown(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess, ok := s.sessions[sessionID]; ok {
		sess.hookState = state.StateUnknown
		sess.State = state.StateUnknown
	}
}

// Ensure makes sure a session exists for sessionID, creating a pane-less one if
// it is unknown, and reports whether it was created. Hook events call this so
// that an event for a session the scanner has not bound yet is held rather than
// dropped. Unlike Register it never claims a wrapper pre-registration: a hook
// carries no pane, and matching one by cwd alone could bind the wrong pane.
func (s *Store) Ensure(sessionID, cwd string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sessions[sessionID]; ok {
		return false
	}
	s.sessions[sessionID] = newSession(sessionID, cwd)
	return true
}

// SessionForTarget returns a copy of the session bound to a pane target.
func (s *Store) SessionForTarget(target string) (Session, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, sess := range s.sessions {
		if sess.PaneTarget == target {
			return *sess, true
		}
	}
	return Session{}, false
}

// Bind attaches sessionID to a pane: "the claude process in this pane is
// running this session". It is the single place a pane<->session association is
// made, and it keeps the association one-to-one:
//
//   - The session is created if unknown (a session a hook already created keeps
//     the state that hook set).
//   - Any OTHER session bound to the same pane is removed and returned as
//     displaced. This is what un-sticks a pane whose process changed session id
//     after it was first seen -- e.g. `claude --resume` runs under a throwaway
//     id while its picker is open, then switches to the chosen session.
//   - A wrapper pre-registration for exactly this pane supplies the name if the
//     session has none.
//
// It returns a copy of the bound session, the displaced session (nil if none),
// and whether anything visible changed.
func (s *Store) Bind(sessionID, cwd, target string, pid int, configDir string) (Session, *Session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	changed := false

	var displaced *Session
	for id, other := range s.sessions {
		if id != sessionID && other.PaneTarget == target {
			delete(s.sessions, id)
			displaced = other
			changed = true
		}
	}

	sess, ok := s.sessions[sessionID]
	if !ok {
		sess = newSession(sessionID, "")
		s.sessions[sessionID] = sess
		changed = true
	}
	if sess.PaneTarget != target {
		sess.PaneTarget = target
		changed = true
	}
	if pid != 0 {
		sess.PID = pid
	}
	if configDir != "" {
		sess.ConfigDir = configDir
	}
	if cwd != "" && sess.CWD != cwd {
		sess.CWD = cwd
		changed = true
	}
	if sess.Name == "" {
		for i := len(s.pending) - 1; i >= 0; i-- {
			if s.pending[i].PaneTarget == target {
				sess.Name = s.pending[i].Name
				s.pending = append(s.pending[:i], s.pending[i+1:]...)
				changed = true
				break
			}
		}
	}

	return *sess, displaced, changed
}

// PrunePaneless removes sessions that never got bound to a pane and have been
// silent for maxAge -- sessions running outside tmux (or headless), which hooks
// make known but which will never have a pane. Returns how many were removed.
// A pruned session that speaks again is simply re-created by its next hook.
func (s *Store) PrunePaneless(maxAge time.Duration) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	cutoff := time.Now().Add(-maxAge)
	n := 0
	for id, sess := range s.sessions {
		if sess.PaneTarget == "" && sess.UpdatedAt.Before(cutoff) {
			delete(s.sessions, id)
			n++
		}
	}
	return n
}

func (s *Store) Register(sessionID, cwd string) *Session {
	s.mu.Lock()
	defer s.mu.Unlock()

	if sess, ok := s.sessions[sessionID]; ok {
		sess.CWD = cwd
		sess.UpdatedAt = time.Now()
		return sess
	}

	sess := newSession(sessionID, cwd)

	// Try to claim a pending registration.
	if reg, idx := s.matchPending(cwd); reg != nil {
		sess.Name = reg.Name
		sess.PaneTarget = reg.PaneTarget
		s.pending = append(s.pending[:idx], s.pending[idx+1:]...)
	}

	s.sessions[sessionID] = sess
	return sess
}

func (s *Store) Remove(sessionID string) *Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[sessionID]
	if !ok {
		return nil
	}
	delete(s.sessions, sessionID)
	return sess
}

func (s *Store) UpdateName(sessionID, name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[sessionID]
	if !ok {
		return false
	}
	sess.Name = name
	sess.UpdatedAt = time.Now()
	return true
}

// ApplyFileName takes a user-given name read from a session's own session file
// (`claude -n`, /rename). It is applied only when it differs from the name last
// read from that file, and it reports whether the visible name changed.
func (s *Store) ApplyFileName(sessionID, name string) bool {
	if name == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[sessionID]
	if !ok || sess.FileName == name {
		return false
	}
	sess.FileName = name
	if sess.Name == name {
		return false
	}
	sess.Name = name
	sess.UpdatedAt = time.Now()
	return true
}

func (s *Store) AddPending(name, paneTarget, cwd string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending = append(s.pending, pendingReg{
		Name:       name,
		PaneTarget: paneTarget,
		CWD:        cwd,
		CreatedAt:  time.Now(),
	})
}

// PruneStalePending removes registrations older than the given duration.
func (s *Store) PruneStalePending(maxAge time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cutoff := time.Now().Add(-maxAge)
	filtered := s.pending[:0]
	for _, r := range s.pending {
		if r.CreatedAt.After(cutoff) {
			filtered = append(filtered, r)
		}
	}
	s.pending = filtered
}

// matchPending finds a pending registration by CWD (used by Register, which has
// no pane to match on; Bind matches by pane target instead).
// Caller must hold s.mu.
func (s *Store) matchPending(cwd string) (*pendingReg, int) {
	// Prefer most recent match.
	for i := len(s.pending) - 1; i >= 0; i-- {
		if s.pending[i].CWD == cwd {
			return &s.pending[i], i
		}
	}
	return nil, -1
}

func (s *Store) ActivePanes() []state.PaneRow {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows := make([]state.PaneRow, 0, len(s.sessions))
	for _, sess := range s.sessions {
		if sess.PaneTarget == "" {
			continue
		}
		rows = append(rows, state.PaneRow{
			Target:    sess.PaneTarget,
			Tool:      state.ToolClaude,
			State:     sess.State,
			SessionID: sess.ID,
			Name:      sess.Name,
			Dir:       sess.CWD,
			Updated:   sess.UpdatedAt.UnixMilli(),
			Host:      "local",
		})
	}
	return rows
}

// Sessions returns a copy of every session, bound or not.
func (s *Store) Sessions() []Session {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		out = append(out, *sess)
	}
	return out
}

// ConfigDirs returns the distinct non-default configuration directories of the
// sessions currently bound to a pane. These are the extra places the title
// watcher has to watch; a directory drops out when its last session ends.
func (s *Store) ConfigDirs() []string {
	def := DefaultConfigDir()
	s.mu.RLock()
	defer s.mu.RUnlock()
	seen := make(map[string]bool)
	var dirs []string
	for _, sess := range s.sessions {
		d := sess.ConfigDir
		if sess.PaneTarget == "" || d == "" || d == def || seen[d] {
			continue
		}
		seen[d] = true
		dirs = append(dirs, d)
	}
	return dirs
}

// InDefaultConfigDir reports whether a session runs under the default Claude
// configuration directory (or one not known yet).
func (sess Session) InDefaultConfigDir() bool {
	return sess.ConfigDir == "" || sess.ConfigDir == DefaultConfigDir()
}

func (s *Store) All() []*Session {
	s.mu.RLock()
	defer s.mu.RUnlock()
	all := make([]*Session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		all = append(all, sess)
	}
	return all
}
