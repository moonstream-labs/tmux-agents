package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/moonstream-labs/tmux-agents/internal/claude"
	"github.com/moonstream-labs/tmux-agents/internal/codex"
	"github.com/moonstream-labs/tmux-agents/internal/opencode"
	"github.com/moonstream-labs/tmux-agents/internal/state"
	"github.com/moonstream-labs/tmux-agents/internal/tmux"
)

var (
	version = "dev"
)

func main() {
	port := flag.Int("port", 7077, "HTTP listen port")
	stateDir := flag.String("state-dir", "", "State directory (default: /tmp/tmux-agents-<uid>)")
	flag.Parse()

	if *stateDir == "" {
		*stateDir = fmt.Sprintf("/tmp/tmux-agents-%d", os.Getuid())
	}

	if err := os.MkdirAll(*stateDir, 0700); err != nil {
		log.Fatalf("failed to create state dir: %v", err)
	}

	dbPath := fmt.Sprintf("%s/state.db", *stateDir)
	db, err := state.OpenDB(dbPath)
	if err != nil {
		log.Fatalf("failed to open state db: %v", err)
	}

	opts := tmux.NewOptions()
	reconciler := state.NewReconciler(db, opts)

	// --- Claude Code ---
	claudeStore := claude.NewStore()
	reconciler.RegisterProvider(claudeStore)
	claudeHandler := claude.NewHandler(claudeStore, reconciler)

	// Recover existing Claude Code sessions.
	claude.ScanActiveSessions(claudeStore)
	for _, sess := range claudeStore.Sessions() {
		if title, err := claude.ScanSessionTitle(sess.ConfigDir, sess.ID); err == nil && title != "" {
			claudeStore.UpdateName(sess.ID, title)
		}
	}

	// Start title watcher.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// The watcher starts on ~/.claude/projects; the pane scanner tells it about
	// any other configuration directory a bound session uses (OnScanDone).
	titleWatcher, err := claude.StartTitleWatcher(ctx, claudeStore, reconciler)
	if err != nil {
		log.Printf("warning: claude title watcher failed: %v", err)
	}

	// --- OpenCode ---
	opencodeStore := opencode.NewStore()
	reconciler.RegisterProvider(opencodeStore)
	opencodeHandler := opencode.NewHandler(opencodeStore, reconciler)

	// --- Codex ---
	codexStore := codex.NewStore()
	codexThreads := codex.NewThreadReader()
	reconciler.RegisterProvider(codexStore)
	codexHandler := codex.NewHandler(codexStore, reconciler)

	// Initial reconcile after startup recovery.
	reconciler.Reconcile()

	// --- HTTP ---
	mux := http.NewServeMux()

	claudeHandler.RegisterRoutes(mux)
	opencodeHandler.RegisterRoutes(mux)
	codexHandler.RegisterRoutes(mux)

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"status":             "ok",
			"version":            version,
			"uptime":             time.Since(startTime).Seconds(),
			"claude_sessions":    len(claudeStore.ActivePanes()),
			"claude_unbound":     len(claudeStore.All()) - len(claudeStore.ActivePanes()),
			"claude_config_dirs": claudeStore.ConfigDirs(),
			"opencode_instances": len(opencodeStore.Ports()),
			"codex_sessions":     len(codexStore.All()),
		})
	})

	addr := fmt.Sprintf("127.0.0.1:%d", *port)
	srv := &http.Server{
		Addr:    addr,
		Handler: mux,
		BaseContext: func(l net.Listener) context.Context {
			return ctx
		},
	}

	// Heartbeat goroutine.
	go func() {
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				reconciler.Heartbeat()
			}
		}
	}()

	// Prune stale pending registrations periodically.
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				claudeStore.PruneStalePending(2 * time.Minute)
				claudeStore.PrunePaneless(10 * time.Minute)
				codexStore.PruneStalePending(2 * time.Minute)
			}
		}
	}()

	// Status follower: once a second, read what each bound claude process says
	// about itself in its session file ("busy", "idle", "waiting") and let that
	// correct the state the hooks implied (see Session.resolve). This is what
	// keeps a pane on "permission" for as long as a prompt is actually open:
	// hooks alone cannot, because the main thread and every background agent
	// of a session report under one id, and the next tool call by any of them
	// used to overwrite a prompt another one was still waiting on. Cost: one
	// small file read per bound session per second.
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		// What each session was last seen waiting for ("" = not waiting), so
		// that every wait is logged once, with its reason. Any "waiting" is
		// shown as permission, and the process waits for more than tool
		// permissions (a settings dialog after a turn was seen on 2026-12-08);
		// the log is how to tell which kinds occur, should one prove too noisy
		// to show.
		waitingFor := map[string]string{}
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			changed := false
			seen := map[string]bool{}
			for _, s := range claudeStore.Sessions() {
				if s.PID == 0 || s.PaneTarget == "" {
					continue
				}
				sf, err := tmux.ReadClaudeSessionFile(s.ConfigDir, s.PID)
				if err != nil || sf.SessionID != s.ID {
					// No file, or the process has moved on to another session
					// (the scanner re-binds the pane on its next pass).
					continue
				}
				seen[s.ID] = true
				reason := ""
				if sf.Status == "waiting" {
					reason = sf.WaitingFor
					if reason == "" {
						reason = "(no reason given)"
					}
				}
				if reason != waitingFor[s.ID] {
					if reason != "" {
						log.Printf("claude: session=%s pane=%s is waiting for the user: %s", s.ID, s.PaneTarget, reason)
					} else {
						log.Printf("claude: session=%s pane=%s is no longer waiting (now %s)", s.ID, s.PaneTarget, sf.Status)
					}
					waitingFor[s.ID] = reason
				}
				if claudeStore.ApplyFileStatus(s.ID, sf.Status, sf.StatusTime()) {
					changed = true
				}
			}
			for id := range waitingFor {
				if !seen[id] {
					delete(waitingFor, id) // the session ended or lost its pane
				}
			}
			if changed {
				reconciler.Reconcile()
			}
		}
	}()

	// Pane scanner: discover unwrapped sessions, prune dead panes.
	go tmux.RunScanner(ctx, 5*time.Second, tmux.ScannerCallbacks{
		// Publish the target→pane-id (%N) map each scan; the reconciler stamps
		// PaneRow.PaneID from it without a per-event shell-out.
		OnPanesListed: reconciler.SetPaneIDs,
		IsOpenCodeTracked: func(target string) bool {
			for _, p := range opencodeStore.Ports() {
				inst, ok := opencodeStore.Get(p)
				if ok && inst.PaneTarget == target {
					return true
				}
			}
			return false
		},
		OnClaudePane: func(target string, pid int) {
			// Which session is the claude process in this pane running NOW?
			// Checked on every scan, not just the first: the process can switch
			// session id (`claude --resume` runs under a throwaway id while its
			// picker is open; /clear starts a new one). The pid from the last
			// scan makes the re-check a single file read.
			//
			// The session file is looked up in the process's OWN configuration
			// directory (CLAUDE_CONFIG_DIR from its environment, else ~/.claude),
			// so a session running in another one -- a dispatch role home -- is
			// bound like any other.
			cur, tracked := claudeStore.SessionForTarget(target)
			sf := tmux.ClaudeSessionForPane(pid, cur.PID)
			if sf == nil {
				return
			}
			// A name the user gave (`claude -n`, /rename) is in the session file
			// itself, so it is known from the first bind, before any transcript
			// exists. The file is re-read every pass; the name is applied when
			// the file's name changes (ApplyFileName), which also catches a
			// rename the transcript watcher missed.
			userName := sf.UserName()
			if tracked && cur.ID == sf.SessionID && cur.PID == sf.PID {
				// Same session as last pass -- the common case.
				if claudeStore.ApplyFileName(cur.ID, userName) {
					reconciler.Reconcile()
					log.Printf("scanner: named claude session=%s pane=%s name=%q", cur.ID, target, userName)
				}
				return
			}

			sess, displaced, changed := claudeStore.Bind(sf.SessionID, sf.CWD, target, sf.PID, sf.ConfigDir)
			if displaced != nil {
				// The pane's previous session id is gone. A real session that
				// ended belongs in Recent; a --resume placeholder (no transcript)
				// does not. Nor does a session from another configuration
				// directory: Recent resumes with a plain `claude -r <id>`, which
				// looks in ~/.claude and would not find it.
				if displaced.InDefaultConfigDir() && claude.HasTranscript(displaced.ConfigDir, displaced.ID) {
					reconciler.AddRecent(state.ToolClaude, displaced.ID, displaced.Name, displaced.CWD, target)
				}
				log.Printf("scanner: pane=%s switched claude session %s -> %s", target, displaced.ID, sf.SessionID)
			}
			if claudeStore.ApplyFileName(sf.SessionID, userName) {
				changed = true
			} else if sess.Name == "" && userName == "" {
				if title, err := claude.ScanSessionTitle(sess.ConfigDir, sf.SessionID); err == nil && title != "" {
					claudeStore.UpdateName(sf.SessionID, title)
					changed = true
				}
			}
			if changed {
				reconciler.Reconcile()
				if sess.InDefaultConfigDir() {
					log.Printf("scanner: bound claude session=%s pane=%s", sf.SessionID, target)
				} else {
					log.Printf("scanner: bound claude session=%s pane=%s config_dir=%s", sf.SessionID, target, sess.ConfigDir)
				}
			}
		},
		OnScanDone: func() {
			// Follow the bound sessions: watch the transcript directory of every
			// configuration directory in use, and stop watching the ones no
			// session uses any more.
			if titleWatcher != nil {
				titleWatcher.Sync(claudeStore.ConfigDirs())
			}
		},
		OnOpenCodeDiscovered: func(target string, port int) bool {
			ocCtx, ocCancel := context.WithCancel(ctx)
			opencodeStore.Register(port, target, "", ocCancel)
			client := opencode.NewClient(port, opencodeStore, reconciler)
			go func() {
				client.Run(ocCtx)
				if ocCtx.Err() == nil {
					opencodeStore.Remove(port)
					reconciler.Reconcile()
				}
			}()
			reconciler.Reconcile()
			log.Printf("scanner: discovered opencode port=%d pane=%s", port, target)
			return true
		},
		OnCodexDiscovered: func(target, cwd string, pid int) {
			changed := false
			// Resolve the exact session id from the codex process's open rollout
			// file — avoids cwd ambiguity when sessions share a directory.
			sid := tmux.FindCodexSessionForPaneTree(pid)
			if sid != "" {
				sess, ok := codexStore.SessionForTarget(target)
				if !ok || sess.ID != sid {
					// New pane, or a different session resumed into it: (re)bind.
					if ok {
						codexStore.RemoveByTarget(target)
					}
					codexStore.Upsert(sid, cwd, target) // claims a wrapper-pending name, if any
					changed = true
				}
				// Name the session from Codex's threads DB. A `/rename` (or a
				// Codex-generated summary) — a title NOT derived from the first user
				// message — is adopted and cached. Codex resets the title to the
				// first-message form on resume; for that auto/reset form we restore
				// the last cached custom name instead, so a rename stays stable
				// across exit/resume.
				if th, ok := codexThreads.ByID(sid); ok {
					if !th.IsAutoTitle() {
						if codexStore.SetName(sid, th.Title) {
							changed = true
						}
					} else {
						name, _ := db.LookupName(state.ToolCodex, sid)
						if name == "" {
							name = th.Title
						}
						if codexStore.SetName(sid, name) {
							changed = true
						}
					}
				}
			} else if _, ok := codexStore.SessionForTarget(target); !ok {
				// Couldn't read the rollout fd — show a bare (unnamed) placeholder
				// rather than risk a wrong cwd-matched title.
				changed = codexStore.EnsurePlaceholder(target, cwd, "")
			}
			if changed {
				reconciler.Reconcile()
			}
		},
		GetTrackedTargets: func() []string {
			var targets []string
			for _, s := range claudeStore.All() {
				if s.PaneTarget != "" {
					targets = append(targets, s.PaneTarget)
				}
			}
			for _, p := range opencodeStore.Ports() {
				if inst, ok := opencodeStore.Get(p); ok {
					targets = append(targets, inst.PaneTarget)
				}
			}
			targets = append(targets, codexStore.TrackedTargets()...)
			return targets
		},
		OnPaneGone: func(target string) {
			// Check Claude store.
			for _, s := range claudeStore.All() {
				if s.PaneTarget == target {
					if s.InDefaultConfigDir() { // see the note on Recent in OnClaudePane
						reconciler.AddRecent(state.ToolClaude, s.ID, s.Name, s.CWD, s.PaneTarget)
					}
					claudeStore.Remove(s.ID)
					log.Printf("scanner: pruned claude session=%s pane=%s", s.ID, target)
					reconciler.Reconcile()
					return
				}
			}
			// Check OpenCode store.
			for _, p := range opencodeStore.Ports() {
				if inst, ok := opencodeStore.Get(p); ok && inst.PaneTarget == target {
					sid, name, dir, tgt, rok := opencodeStore.RecentInfo(p)
					opencodeStore.Remove(p)
					if rok {
						reconciler.AddRecent(state.ToolOpenCode, sid, name, dir, tgt)
					}
					log.Printf("scanner: pruned opencode port=%d pane=%s", p, target)
					reconciler.Reconcile()
					return
				}
			}
			// Check Codex store.
			if sess := codexStore.RemoveByTarget(target); sess != nil {
				reconciler.AddRecent(state.ToolCodex, sess.ID, sess.Name, sess.CWD, sess.PaneTarget)
				log.Printf("scanner: pruned codex session=%s pane=%s", sess.ID, target)
				reconciler.Reconcile()
				return
			}
		},
	})

	go func() {
		log.Printf("tmux-agent-server %s listening on %s (state: %s)", version, addr, dbPath)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server error: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("shutting down...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("shutdown error: %v", err)
	}

	db.Close()
	log.Println("stopped")
}

var startTime = time.Now()
