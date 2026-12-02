package tmux

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// fakeEnviron replaces the /proc/<pid>/environ reader for one test. Each entry
// maps a pid to its KEY=VALUE pairs; a pid that is not listed has an
// environment that cannot be read (as for a process that has exited).
func fakeEnviron(t *testing.T, envs map[int][]string) {
	t.Helper()
	orig := readEnviron
	readEnviron = func(pid int) ([]byte, error) {
		kvs, ok := envs[pid]
		if !ok {
			return nil, errors.New("no such process")
		}
		var b []byte
		for _, kv := range kvs {
			b = append(b, kv...)
			b = append(b, 0)
		}
		return b, nil
	}
	t.Cleanup(func() { readEnviron = orig })
}

func writeSessionFile(t *testing.T, configDir string, pid int, body string) {
	t.Helper()
	dir := filepath.Join(configDir, "sessions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.json", pid)), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The configuration directory is taken from the process's own environment.
func TestClaudeConfigDirForPID(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	def := filepath.Join(home, ".claude")
	self := os.Getpid()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	fakeEnviron(t, map[int][]string{
		101:  {"PATH=/usr/bin", "CLAUDE_CONFIG_DIR=/state/dispatch/o/r/orchestrator/home", "TMUX_PANE=%7"},
		102:  {"PATH=/usr/bin", "HOME=/home/u"},
		103:  {"CLAUDE_CONFIG_DIR="},
		104:  {"NOT_CLAUDE_CONFIG_DIR=/wrong", "XCLAUDE_CONFIG_DIR=/wrong"},
		105:  {"CLAUDE_CONFIG_DIR=/a/b/../c/"},
		self: {"CLAUDE_CONFIG_DIR=rel/home"},
	})

	cases := []struct {
		name string
		pid  int
		want string
	}{
		{"set: that directory", 101, "/state/dispatch/o/r/orchestrator/home"},
		{"not set: the default", 102, def},
		{"set but empty: the default", 103, def},
		{"a similarly named variable is not it", 104, def},
		{"the path is cleaned", 105, "/a/c"},
		{"environment unreadable: the default", 999, def},
		{"relative: resolved against the process's working directory", self, filepath.Join(cwd, "rel/home")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ClaudeConfigDirForPID(c.pid); got != c.want {
				t.Errorf("ClaudeConfigDirForPID(%d) = %q, want %q", c.pid, got, c.want)
			}
		})
	}
}

// A process started with CLAUDE_CONFIG_DIR keeps its session file under that
// directory, and that is where it must be read from -- even when a file for the
// same pid exists in the default directory. A process without the variable is
// read from the default directory as before.
func TestReadClaudeSessionByPIDUsesTheProcessConfigDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	def := filepath.Join(home, ".claude")
	roleHome := filepath.Join(t.TempDir(), "orchestrator", "home")

	const inRoleHome, inDefault = 4001, 4002
	fakeEnviron(t, map[int][]string{
		inRoleHome: {"CLAUDE_CONFIG_DIR=" + roleHome},
		inDefault:  {"PATH=/usr/bin"},
	})

	writeSessionFile(t, roleHome, inRoleHome,
		`{"pid":4001,"sessionId":"role-session","cwd":"/repo","name":"repo-orchestrator","nameSource":"user"}`)
	// A stale file for the same pid in the default directory must be ignored.
	writeSessionFile(t, def, inRoleHome, `{"pid":4001,"sessionId":"WRONG","cwd":"/x"}`)
	writeSessionFile(t, def, inDefault, `{"pid":4002,"sessionId":"plain-session","cwd":"/proj"}`)

	sf, err := ReadClaudeSessionByPID(inRoleHome)
	if err != nil {
		t.Fatalf("role-home process: %v", err)
	}
	if sf.SessionID != "role-session" || sf.ConfigDir != roleHome {
		t.Errorf("role-home process = id %q dir %q, want role-session in %q", sf.SessionID, sf.ConfigDir, roleHome)
	}
	if sf.UserName() != "repo-orchestrator" {
		t.Errorf("UserName = %q, want repo-orchestrator", sf.UserName())
	}

	sf, err = ReadClaudeSessionByPID(inDefault)
	if err != nil {
		t.Fatalf("default-dir process: %v", err)
	}
	if sf.SessionID != "plain-session" || sf.ConfigDir != def {
		t.Errorf("default-dir process = id %q dir %q, want plain-session in %q", sf.SessionID, sf.ConfigDir, def)
	}
	if sf.UserName() != "" {
		t.Errorf("a session file with no name has UserName %q, want empty", sf.UserName())
	}

	// A role-home process whose session file does not exist yet (the login or
	// welcome screen) is not bound, and the default directory is not consulted.
	const notStarted = 4003
	fakeEnviron(t, map[int][]string{notStarted: {"CLAUDE_CONFIG_DIR=" + roleHome}})
	writeSessionFile(t, def, notStarted, `{"pid":4003,"sessionId":"WRONG","cwd":"/x"}`)
	if sf, err := ReadClaudeSessionByPID(notStarted); err == nil {
		t.Errorf("no session file in the role home should be an error, got %+v", sf)
	}
}

// Only a name the user chose is shown.
func TestUserNameIgnoresNamesFromOtherSources(t *testing.T) {
	cases := []struct {
		sf   *ClaudeSessionFile
		want string
	}{
		{&ClaudeSessionFile{Name: "mine", NameSource: "user"}, "mine"},
		{&ClaudeSessionFile{Name: "generated summary", NameSource: "auto"}, ""},
		{&ClaudeSessionFile{Name: "no source"}, ""},
		{&ClaudeSessionFile{NameSource: "user"}, ""},
		{nil, ""},
	}
	for _, c := range cases {
		if got := c.sf.UserName(); got != c.want {
			t.Errorf("UserName(%+v) = %q, want %q", c.sf, got, c.want)
		}
	}
}

// The pane scan finds a role-home session through the process tree, with the
// claude process being this test process.
func TestClaudeSessionForPaneInAConfigDir(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	roleHome := filepath.Join(t.TempDir(), "director", "home")
	self := os.Getpid()
	fakeEnviron(t, map[int][]string{self: {"CLAUDE_CONFIG_DIR=" + roleHome}})
	writeSessionFile(t, roleHome, self,
		fmt.Sprintf(`{"pid":%d,"sessionId":"dir-session","cwd":"/repo","name":"repo-director-12","nameSource":"user"}`, self))

	sf := ClaudeSessionForPane(self, 0)
	if sf == nil || sf.SessionID != "dir-session" || sf.ConfigDir != roleHome || sf.UserName() != "repo-director-12" {
		t.Fatalf("first sight = %+v, want dir-session in %q named repo-director-12", sf, roleHome)
	}
	// And again through the known-pid fast path.
	sf = ClaudeSessionForPane(os.Getppid(), self)
	if sf == nil || sf.SessionID != "dir-session" || sf.ConfigDir != roleHome {
		t.Fatalf("fast path = %+v, want dir-session in %q", sf, roleHome)
	}
}

// A pane is a claude candidate under the usual name, and under the bare version
// number a process gets when it is started through the link's resolved path.
func TestIsClaudeCommand(t *testing.T) {
	for cmd, want := range map[string]bool{
		"claude":      true,
		"2.1.334":     true,
		"10.0.12":     true,
		"zsh":         false,
		"codex":       false,
		"claude-x":    false,
		"2.1":         false,
		"2.1.334-rc1": false,
		"v2.1.334":    false,
		"":            false,
	} {
		if got := isClaudeCommand(cmd); got != want {
			t.Errorf("isClaudeCommand(%q) = %v, want %v", cmd, got, want)
		}
	}
}
