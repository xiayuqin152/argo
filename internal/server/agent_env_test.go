package server

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/fetch"
	"loom/internal/hostenv"
	"loom/internal/loginenv"
)

// FT64-03: a new Agent's environment starts from the login shell's exports;
// the daemon-wide entries come after it (they win in exec) and the adb
// directory stays in front of the login shell's PATH.
func TestAgentEnvStartsFromTheLoginShell(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // no tool directories (U175 has its own test)
	login := func() ([]string, error) { return []string{"FT64_VAR=new", "PATH=/home/u/go/bin:/usr/bin"}, nil }
	for _, tc := range []struct {
		name   string
		login  func() ([]string, error)
		prefix string
		want   []string
		note   bool
	}{
		{"no snapshot", nil, "/adb", []string{"LOOM_DEVICE_ENV=/d", "PATH=/adb:/serve/bin"}, false},
		{"snapshot failed", func() ([]string, error) { return nil, errors.New("登录 shell bash 在 3s 内没有结束") }, "/adb", []string{"LOOM_DEVICE_ENV=/d", "PATH=/adb:/serve/bin"}, true},
		{"snapshot", login, "/adb", []string{"FT64_VAR=new", "PATH=/home/u/go/bin:/usr/bin", "LOOM_DEVICE_ENV=/d", "PATH=/adb:/home/u/go/bin:/usr/bin"}, false},
		{"snapshot, no adb", login, "", []string{"FT64_VAR=new", "PATH=/home/u/go/bin:/usr/bin", "LOOM_DEVICE_ENV=/d"}, false},
		{"snapshot without PATH", func() ([]string, error) { return []string{"FT64_VAR=new"}, nil }, "/adb", []string{"FT64_VAR=new", "LOOM_DEVICE_ENV=/d", "PATH=/adb:/serve/bin"}, false},
	} {
		prefix := tc.prefix
		s := &Server{LoginEnv: tc.login, PathPrefix: func() string { return prefix }, TerminalEnv: func() []string {
			env := []string{"LOOM_DEVICE_ENV=/d"}
			if prefix != "" {
				env = append(env, "PATH="+prefix+":/serve/bin")
			}
			return env
		}}
		env, note := s.agentEnv(t.TempDir())
		if !slices.Equal(env, tc.want) {
			t.Errorf("%s: env %q, want %q", tc.name, env, tc.want)
		}
		if (note != "") != tc.note || tc.note && !strings.Contains(note, "没有结束") {
			t.Errorf("%s: note %q", tc.name, note)
		}
	}
}

func (s *Server) fixtureLaunch(cwd string, p model.Profile, cli string) resolvedAgent {
	env, note := s.agentEnv(cwd)
	return resolvedAgent{profile: p, cli: cli, env: env, note: note}
}

// The session info shows the note of the run's current launch only.
func TestEnvNoteBelongsToItsLaunch(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	req := agentRequest{CWD: t.TempDir()}
	stop := errors.New("fixture stopped before terminal creation")
	var m model.Manifest
	s := Server{AgentEnv: func(launch model.Manifest) ([]string, error) {
		m = launch
		return nil, stop
	}}
	launch := func() {
		t.Helper()
		// A pending launch retry reuses the run with a fresh launch ID.
		if _, err := s.startAgent(t.Context(), "run-env", m.ID != "", req, s.fixtureLaunch(req.CWD, model.Profile{Engine: "other"}, "/bin/false")); !errors.Is(err, stop) {
			t.Fatal(err)
		}
	}
	launch()
	if err := store.Read(m.ID, launchEnvFile, &launchEnvNote{}); !os.IsNotExist(err) {
		t.Fatalf("expected no empty launch note, got %v", err)
	}
	if envNote(m) != "" {
		t.Fatal("note without a record")
	}
	s.LoginEnv = func() ([]string, error) { return nil, errors.New("fixture login failure") }
	launch()
	if note := envNote(m); !strings.Contains(note, "fixture login failure") {
		t.Fatalf("note %q", note)
	}
	s.LoginEnv = nil
	launch()
	if envNote(m) != "" {
		t.Fatal("a previous launch's note shown")
	}
}

// FT64-04: the session info's environment line is the current launch's
// record against the latest snapshot, without running the shell.
func TestEnvDiffOfTheCurrentLaunch(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	m := model.Manifest{ID: "run-diff", LaunchID: "l2", CWD: "/x"}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	snapshot := []string{"PATH=/home/u/go/bin:/usr/bin", "GOPATH=/home/u/go"}
	ran := false
	s := &Server{LoginEnv: func() ([]string, error) { ran = true; return snapshot, nil },
		LoginEnvLast: func() ([]string, bool) { return snapshot, true }}
	if s.envDiff(m) != nil {
		t.Fatal("a diff without a launch record")
	}
	write := func(launch string, env ...string) {
		store.WriteCache(m.ID, loginenv.AgentFile, loginenv.AgentRecord{Launch: launch, Digest: loginenv.DigestOf(env)})
	}
	write("l1", "PATH=/usr/bin")
	if s.envDiff(m) != nil {
		t.Fatal("a previous launch's record compared")
	}
	write("l2", "PATH=/adb:/usr/bin", "LOOM_RUN_ID=run-diff")
	v := s.envDiff(m)
	if v == nil || v.Summary != "少了：GOPATH；不同：PATH（少了 /home/u/go/bin）" {
		t.Fatalf("view %+v", v)
	}
	write("l2", "PATH=/adb:/home/u/go/bin:/usr/bin", "GOPATH=/home/u/go")
	if v := s.envDiff(m); v != nil {
		t.Fatalf("matching environments reported: %+v", v)
	}
	if ran {
		t.Fatal("the view ran the login shell")
	}
}

// FT158-01: Argo's proxy only fills in what the user's login shell does not
// set; in either case a variable the rc exports wins.
func TestAgentEnvKeepsTheRcProxy(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // no tool directories (U175 has its own test)
	term := []string{"HTTPS_PROXY=http://argo:1", "https_proxy=http://argo:1", "ALL_PROXY=http://argo:1", "NO_PROXY=localhost"}
	s := &Server{TerminalEnv: func() []string { return term },
		LoginEnv: func() ([]string, error) { return []string{"https_proxy=http://mine:2", "PATH=/usr/bin"}, nil }}
	env, _ := s.agentEnv(t.TempDir())
	want := []string{"https_proxy=http://mine:2", "PATH=/usr/bin", "ALL_PROXY=http://argo:1", "NO_PROXY=localhost"}
	if !slices.Equal(env, want) {
		t.Fatalf("env %q, want %q", env, want)
	}
}

// FT158-01: PUT sets the switch; a request without it keeps the saved one.
func TestNetworkRequestTerminalsSwitch(t *testing.T) {
	on, mode := true, "custom"
	cur := fetch.NetworkSettings{Mode: "custom", Proxy: "http://p:1"}
	next, err := applyNetworkRequest(cur, networkRequest{Mode: &mode, Terminals: &on})
	if err != nil || !next.Terminals {
		t.Fatalf("set: %+v %v", next, err)
	}
	kept, err := applyNetworkRequest(next, networkRequest{Mode: &mode})
	if err != nil || !kept.Terminals {
		t.Fatalf("kept: %+v %v", kept, err)
	}
}

// U175: an Agent's PATH has the user's tool directories whether it comes from
// the login shell (an rc that sets PATH without them) or, without a
// snapshot, from the daemon's own minimal one.
func TestAgentEnvFindsUserTools(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	local := filepath.Join(home, ".local", "bin")
	os.MkdirAll(local, 0700)
	os.WriteFile(filepath.Join(local, "libra-cli"), []byte("#!/bin/sh\n"), 0700)
	for _, tc := range []struct {
		name  string
		login func() ([]string, error)
	}{
		{"login shell", func() ([]string, error) { return []string{"PATH=/usr/local/bin:/usr/bin:/bin"}, nil }},
		{"no snapshot", nil},
	} {
		s := &Server{LoginEnv: tc.login, TerminalEnv: func() []string { return []string{"PATH=/usr/bin:/bin"} }}
		env, _ := s.agentEnv(t.TempDir())
		path := ""
		for _, e := range env {
			if v, ok := strings.CutPrefix(e, "PATH="); ok {
				path = v // exec keeps the last
			}
		}
		if hostenv.LookPath("libra-cli", path) != filepath.Join(local, "libra-cli") {
			t.Errorf("%s: PATH %q", tc.name, path)
		}
	}
}
