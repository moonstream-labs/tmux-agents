package tmux

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// PaneInfo represents a tmux pane from list-panes.
type PaneInfo struct {
	Target  string // session:window.pane
	PaneID  string // pane_id (%N) — stable per pane, used for nav ordering
	Command string // pane_current_command
	PID     int    // pane_pid
	CWD     string // pane_current_path
}

// listPanesFormat is the -F format for ListPanes. pane_id (%N) is last so the
// parser can tolerate older/shorter rows.
const listPanesFormat = "#{session_name}:#{window_index}.#{pane_index}\t#{pane_current_command}\t#{pane_pid}\t#{pane_current_path}\t#{pane_id}"

// ListPanes returns all panes in the tmux server.
func ListPanes() ([]PaneInfo, error) {
	out, err := exec.Command("tmux", "list-panes", "-a", "-F", listPanesFormat).Output()
	if err != nil {
		return nil, err
	}

	var panes []PaneInfo
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if p, ok := parsePaneLine(line); ok {
			panes = append(panes, p)
		}
	}
	return panes, nil
}

// parsePaneLine parses one tmux list-panes row in listPanesFormat. The trailing
// cwd and pane_id fields are optional, so a shorter row still parses.
func parsePaneLine(line string) (PaneInfo, bool) {
	if line == "" {
		return PaneInfo{}, false
	}
	parts := strings.SplitN(line, "\t", 5)
	if len(parts) < 3 {
		return PaneInfo{}, false
	}
	pid, _ := strconv.Atoi(parts[2])
	p := PaneInfo{
		Target:  parts[0],
		Command: parts[1],
		PID:     pid,
	}
	if len(parts) >= 4 {
		p.CWD = parts[3]
	}
	if len(parts) >= 5 {
		p.PaneID = parts[4]
	}
	return p, true
}

// PaneExists checks if a tmux pane target is still alive.
func PaneExists(target string) bool {
	err := exec.Command("tmux", "display-message", "-p", "-t", target, "#{pane_id}").Run()
	return err == nil
}

// ResolvePaneTarget converts a tmux pane id (e.g. "%81" from $TMUX_PANE) into a
// session:window.pane target. Used to correlate Codex hooks, which self-report
// their pane via $TMUX_PANE, to a stable pane target.
func ResolvePaneTarget(paneID string) (string, error) {
	out, err := exec.Command("tmux", "display-message", "-p", "-t", paneID,
		"#{session_name}:#{window_index}.#{pane_index}").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// ClaudeSessionFile is the structure of <config dir>/sessions/<pid>.json, the
// file a running claude process keeps about itself. <config dir> is ~/.claude
// unless the process was started with CLAUDE_CONFIG_DIR.
type ClaudeSessionFile struct {
	PID       int    `json:"pid"`
	SessionID string `json:"sessionId"`
	CWD       string `json:"cwd"`
	// Name is the session's display name and NameSource says who set it:
	// "user" for `claude -n <name>` and /rename.
	Name       string `json:"name"`
	NameSource string `json:"nameSource"`
	// Status is what the process itself says it is doing: "busy", "idle", or
	// "waiting" while a dialog that needs the user is open (WaitingFor then
	// says which, e.g. "permission prompt"). StatusUpdatedAt is when it last
	// changed, in milliseconds since the epoch. Claude Code rewrites the file
	// the moment the status changes; versions that predate the field leave all
	// three empty.
	Status          string `json:"status"`
	WaitingFor      string `json:"waitingFor"`
	StatusUpdatedAt int64  `json:"statusUpdatedAt"`
	// ConfigDir is not in the file. It is the Claude configuration directory
	// the file was found in, i.e. where this process keeps its transcripts.
	ConfigDir string `json:"-"`
}

// StatusTime is when the file's status last changed (zero if it does not say).
func (sf *ClaudeSessionFile) StatusTime() time.Time {
	if sf.StatusUpdatedAt <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(sf.StatusUpdatedAt)
}

// UserName returns the display name if the user set it (`-n`, /rename), or "".
// A name from any other source is ignored, so only a deliberate name is shown.
func (sf *ClaudeSessionFile) UserName() string {
	if sf == nil || sf.NameSource != "user" {
		return ""
	}
	return sf.Name
}

// DefaultClaudeConfigDir is where claude keeps its files when CLAUDE_CONFIG_DIR
// is not set: ~/.claude.
func DefaultClaudeConfigDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude")
}

// readEnviron returns a process's environment block (NUL-separated KEY=VALUE
// entries, as the kernel recorded it when the program started). A variable so
// tests can stand in for /proc.
var readEnviron = func(pid int) ([]byte, error) {
	return os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
}

// ClaudeConfigDirForPID returns the Claude configuration directory a process
// uses: the CLAUDE_CONFIG_DIR it was started with, else the default. The
// process is asked, instead of keeping a list of directories, because tools
// such as dispatch create a directory per role and remove it again.
func ClaudeConfigDirForPID(pid int) string {
	data, err := readEnviron(pid)
	if err != nil {
		return DefaultClaudeConfigDir()
	}
	for _, kv := range bytes.Split(data, []byte{0}) {
		v, ok := bytes.CutPrefix(kv, []byte("CLAUDE_CONFIG_DIR="))
		if !ok || len(v) == 0 {
			continue
		}
		dir := string(v)
		if !filepath.IsAbs(dir) {
			// A relative value is relative to where the process was started.
			if cwd, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", pid)); err == nil {
				dir = filepath.Join(cwd, dir)
			}
		}
		return filepath.Clean(dir)
	}
	return DefaultClaudeConfigDir()
}

// FindClaudeSessionForPaneTree walks the process tree under panePID and
// tries to find a matching <config dir>/sessions/<pid>.json file.
func FindClaudeSessionForPaneTree(panePID int) *ClaudeSessionFile {
	// Try the pane PID directly (when claude is the pane command).
	if sf, err := ReadClaudeSessionByPID(panePID); err == nil {
		return sf
	}
	// Walk children and grandchildren.
	for _, cpid := range findChildPIDs(panePID) {
		if sf, err := ReadClaudeSessionByPID(cpid); err == nil {
			return sf
		}
	}
	return nil
}

// ReadClaudeSessionByPID reads the session file of process pid from that
// process's own configuration directory (see ClaudeConfigDirForPID).
func ReadClaudeSessionByPID(pid int) (*ClaudeSessionFile, error) {
	dir := ClaudeConfigDirForPID(pid)
	if dir == "" {
		return nil, fmt.Errorf("no claude config dir for pid %d", pid)
	}

	return ReadClaudeSessionFile(dir, pid)
}

// ReadClaudeSessionFile reads <configDir>/sessions/<pid>.json. An empty
// configDir means the default one. Unlike ReadClaudeSessionByPID it does not
// look at the process at all, so it is cheap enough to call every second for a
// session whose configuration directory is already known.
func ReadClaudeSessionFile(configDir string, pid int) (*ClaudeSessionFile, error) {
	if configDir == "" {
		configDir = DefaultClaudeConfigDir()
	}
	path := filepath.Join(configDir, "sessions", fmt.Sprintf("%d.json", pid))
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var sf ClaudeSessionFile
	if err := json.Unmarshal(data, &sf); err != nil {
		return nil, err
	}
	if sf.PID == 0 {
		sf.PID = pid
	}
	sf.ConfigDir = configDir
	return &sf, nil
}

// ClaudeSessionForPane returns the session file of the claude process running
// under a pane, or nil if there is none (yet).
//
// knownPID, when non-zero, is the claude pid an earlier scan found for this
// pane. If that process is still alive under the pane its session file is
// re-read directly -- one file read, no process-tree walk -- which is what makes
// it cheap to re-check every claude pane on every scan. Anything else (first
// sight, the process exited, a new claude started in the pane) falls back to
// walking the pane's process tree.
//
// The re-read matters because a claude process does not keep one session id for
// life: `claude --resume` runs under a throwaway id while its picker is open
// and rewrites this file when a session is chosen; /clear does the same.
func ClaudeSessionForPane(panePID, knownPID int) *ClaudeSessionFile {
	if knownPID != 0 && isDescendant(knownPID, panePID) {
		if sf, err := ReadClaudeSessionByPID(knownPID); err == nil && sf.SessionID != "" {
			return sf
		}
	}
	if sf := FindClaudeSessionForPaneTree(panePID); sf != nil && sf.SessionID != "" {
		return sf
	}
	return nil
}

// isDescendant reports whether pid is ancestor itself or a live process
// descended from it, by following parent pids through /proc. A dead pid (no
// /proc entry) is not a descendant.
func isDescendant(pid, ancestor int) bool {
	for depth := 0; pid > 1 && depth < 64; depth++ {
		if pid == ancestor {
			return true
		}
		ppid, ok := parentPID(pid)
		if !ok {
			return false
		}
		pid = ppid
	}
	return false
}

// parentPID reads a process's parent pid from /proc/<pid>/stat. The comm field
// is parenthesised and may itself contain spaces or parentheses, so fields are
// counted from the LAST ')'.
func parentPID(pid int) (int, bool) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, false
	}
	i := strings.LastIndexByte(string(data), ')')
	if i < 0 {
		return 0, false
	}
	fields := strings.Fields(string(data[i+1:])) // state, ppid, ...
	if len(fields) < 2 {
		return 0, false
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, false
	}
	return ppid, true
}

// DiscoverOpenCodePort attempts to find the --port flag from
// /proc/<pid>/cmdline for an opencode process.
func DiscoverOpenCodePort(panePID int) (int, bool) {
	// Walk child processes looking for opencode.
	children := findChildPIDs(panePID)
	children = append(children, panePID)

	for _, cpid := range children {
		cmdline, err := readCmdline(cpid)
		if err != nil {
			continue
		}

		// Check if this is an opencode process.
		isOpenCode := false
		for _, arg := range cmdline {
			if strings.Contains(arg, "opencode") {
				isOpenCode = true
				break
			}
		}
		if !isOpenCode {
			continue
		}

		// Extract --port value.
		for i, arg := range cmdline {
			if arg == "--port" && i+1 < len(cmdline) {
				if port, err := strconv.Atoi(cmdline[i+1]); err == nil {
					return port, true
				}
			}
			if strings.HasPrefix(arg, "--port=") {
				if port, err := strconv.Atoi(strings.TrimPrefix(arg, "--port=")); err == nil {
					return port, true
				}
			}
		}
	}

	return 0, false
}

// claudeVersionRe matches a bare version number such as "2.1.334".
var claudeVersionRe = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

// isClaudeCommand reports whether a pane's current command may be a claude
// process. Normally that command is "claude". But ~/.local/bin/claude is a link
// to a file named after the version (…/versions/2.1.334), and a launcher that
// resolves the link before running it gets a process, and so a pane command,
// named "2.1.334". Treating a bare version number as a candidate costs nothing
// for anything else: a pane is only ever bound if its process has a claude
// session file.
func isClaudeCommand(cmd string) bool {
	return cmd == "claude" || claudeVersionRe.MatchString(cmd)
}

var codexRolloutRe = regexp.MustCompile(`([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})\.jsonl$`)

// CodexSessionIDFromRollout extracts the session (thread) id from a Codex
// rollout file path (…/rollout-<timestamp>-<uuid>.jsonl). Returns "" otherwise.
func CodexSessionIDFromRollout(path string) string {
	if !strings.Contains(path, "rollout-") {
		return ""
	}
	if m := codexRolloutRe.FindStringSubmatch(path); m != nil {
		return m[1]
	}
	return ""
}

// FindCodexSessionForPaneTree walks the process tree under panePID, finds the
// codex process, and returns its session id from the open rollout file
// descriptor. This gives an exact pane→session mapping independent of cwd
// (Codex keeps the rollout JSONL open for the session's lifetime). Returns "".
func FindCodexSessionForPaneTree(panePID int) string {
	pids := append([]int{panePID}, findChildPIDs(panePID)...)
	for _, pid := range pids {
		if sid := codexSessionFromFDs(pid); sid != "" {
			return sid
		}
	}
	return ""
}

func codexSessionFromFDs(pid int) string {
	dir := fmt.Sprintf("/proc/%d/fd", pid)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		target, err := os.Readlink(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		if sid := CodexSessionIDFromRollout(target); sid != "" {
			return sid
		}
	}
	return ""
}

func findChildPIDs(parentPID int) []int {
	out, err := exec.Command("pgrep", "-P", strconv.Itoa(parentPID)).Output()
	if err != nil {
		return nil
	}

	var pids []int
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if pid, err := strconv.Atoi(strings.TrimSpace(line)); err == nil {
			pids = append(pids, pid)
			// Also check grandchildren.
			pids = append(pids, findChildPIDs(pid)...)
		}
	}
	return pids
}

func readCmdline(pid int) ([]string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("empty cmdline")
	}

	// cmdline is null-delimited.
	var args []string
	for _, arg := range strings.Split(string(data), "\x00") {
		if arg != "" {
			args = append(args, arg)
		}
	}
	return args, nil
}

// ScannerCallbacks defines how the scanner notifies the main server
// about discovered and departed panes.
type ScannerCallbacks struct {
	// OnPanesListed is called once per scan with a target→pane-id (%N) map built
	// from the full list-panes pass, before any discovery/prune callback fires.
	// The reconciler stores it and stamps PaneRow.PaneID with no per-event
	// shell-out. It covers every pane (agent or not, tracked or not), so it has
	// no equivalent of the discovery "already tracked → skip" gap.
	OnPanesListed func(paneIDByTarget map[string]string)

	// OnClaudePane is called for EVERY pane running claude, on every scan --
	// tracked or not. The server resolves which session the pane's process is
	// running now and (re)binds it. It must not be gated on "already tracked":
	// a claude process can switch session id after it was first seen
	// (`--resume` picker, /clear), and a pane checked only once stays bound to
	// the dead id forever.
	OnClaudePane func(target string, pid int)

	// OnOpenCodeDiscovered is called when an opencode pane with a known
	// port is found that is not yet tracked.
	OnOpenCodeDiscovered func(target string, port int) bool

	// OnCodexDiscovered is called for each codex pane found, with its cwd and
	// pane pid. Codex hooks fire only on a turn (not on launch/resume/idle) and
	// never carry the session title, so the server uses this to resolve the
	// session id from the codex process's open rollout file and refresh the
	// title from Codex's threads DB.
	OnCodexDiscovered func(target, cwd string, pid int)

	// IsOpenCodeTracked returns true if the given pane target is already
	// tracked as an OpenCode session.
	IsOpenCodeTracked func(target string) bool

	// OnPaneGone is called when a previously tracked pane no longer runs an agent.
	OnPaneGone func(target string)

	// OnScanDone is called at the end of every scan, after all discovery and
	// prune callbacks. The server uses it for work that depends on the set of
	// sessions as a whole (which directories to watch for titles).
	OnScanDone func()

	// GetTrackedTargets returns all pane targets currently tracked by any store.
	GetTrackedTargets func() []string
}

// RunScanner periodically scans tmux panes to discover untracked sessions
// and prune dead panes. Runs until ctx is cancelled.
func RunScanner(ctx context.Context, interval time.Duration, cb ScannerCallbacks) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			scanOnce(cb)
		}
	}
}

func scanOnce(cb ScannerCallbacks) {
	panes, err := ListPanes()
	if err != nil {
		return
	}

	// Publish the target→pane-id map first, so any pane discovered below already
	// sees its own %N when its discovery triggers a reconcile.
	if cb.OnPanesListed != nil {
		ids := make(map[string]string, len(panes))
		for _, p := range panes {
			if p.PaneID != "" {
				ids[p.Target] = p.PaneID
			}
		}
		cb.OnPanesListed(ids)
	}

	// Build set of panes running claude or opencode.
	agentPanes := make(map[string]bool)

	for _, p := range panes {
		cmd := p.Command
		if isClaudeCommand(cmd) {
			cmd = "claude"
		}
		switch cmd {
		case "claude":
			agentPanes[p.Target] = true
			if cb.OnClaudePane != nil {
				cb.OnClaudePane(p.Target, p.PID)
			}

		case "opencode":
			agentPanes[p.Target] = true
			if cb.IsOpenCodeTracked != nil && cb.IsOpenCodeTracked(p.Target) {
				continue
			}
			port, found := DiscoverOpenCodePort(p.PID)
			if found && cb.OnOpenCodeDiscovered != nil {
				cb.OnOpenCodeDiscovered(p.Target, port)
			}

		case "codex":
			// Codex hooks self-report state ($TMUX_PANE), but they fire only on a
			// turn — not on launch/resume/idle — and never carry the title. So the
			// scanner discovers each codex pane here (placeholder + title from the
			// threads DB); hooks refine state. Pruning is handled below.
			agentPanes[p.Target] = true
			if cb.OnCodexDiscovered != nil {
				cb.OnCodexDiscovered(p.Target, p.CWD, p.PID)
			}
		}
	}

	// Prune tracked sessions whose pane no longer runs an agent process.
	if cb.OnPaneGone != nil {
		if cb.GetTrackedTargets != nil {
			for _, target := range cb.GetTrackedTargets() {
				if !agentPanes[target] {
					cb.OnPaneGone(target)
				}
			}
		}
	}

	if cb.OnScanDone != nil {
		cb.OnScanDone()
	}
}
