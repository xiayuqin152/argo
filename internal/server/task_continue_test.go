package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

// Exercise the real handler with two copies of a thread, stopping a permitted
// launch at AgentEnv before it needs a PTY.
func TestContinueTaskKeepsRecordedSession(t *testing.T) {
	for _, which := range []string{
		"other-home", "other-dir", "other-command", "other-profile", "other-alias",
		"symlink", "link-parent", "outside-link", "legacy", "stricter-history",
		"codex-model", "claude-model", "invalid-model",
		"worktree", "removed-worktree", "removed-during-prepare", "recreated-during-prepare", "changed-branch", "redirected-dir",
	} {
		t.Run(which, func(t *testing.T) {
			engine, homeKey, flag := "codex", "CODEX_HOME", "-m"
			if which == "claude-model" {
				engine, homeKey, flag = "claude", "CLAUDE_CONFIG_DIR", "--model"
			}
			f := newResumeOriginFixture(t, engine)
			s, m := f.server, f.old
			s.Exe = "/bin/false"
			m.Leader = false
			m.Profile.NativeHome = ""
			wantModel := "profile-model"
			m.Profile.Args = []string{flag, wantModel}
			cfg, err := json.Marshal(map[string]any{"profiles": []model.Profile{m.Profile}})
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), string(cfg))
			ended, alias := time.Now().UTC(), false
			task := providers.TaskMeta{ID: "finished", Profile: m.Profile.Name, Engine: m.Profile.Engine, CLI: m.Profile.Command,
				ProfileAlias: &alias, SessionID: m.RootSessionID, NativeHome: m.NativeHome, Autonomy: providers.AutonomyReadonly,
				Workdir: m.CWD, Status: providers.TaskDone, Created: ended, Finished: &ended}
			home, refused := m.NativeHome, true
			switch which {
			case "claude-model", "codex-model":
				task.Model, refused = "task-model", false
				wantModel = task.Model
			case "invalid-model":
				task.Model = "--bad-model"
			case "other-home":
				home = t.TempDir()
				b, err := os.ReadFile(m.Transcript)
				if err != nil {
					t.Fatal(err)
				}
				rel, err := filepath.Rel(m.NativeHome, m.Transcript)
				if err != nil {
					t.Fatal(err)
				}
				write(t, filepath.Join(home, rel), string(b))
			case "other-dir":
				task.Workdir = t.TempDir()
			case "redirected-dir":
				if err := os.Rename(m.CWD, m.CWD+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(t.TempDir(), m.CWD); err != nil {
					t.Fatal(err)
				}
			case "worktree", "removed-worktree", "removed-during-prepare", "recreated-during-prepare", "changed-branch":
				repo := t.TempDir()
				git(t, repo, "init", "-q")
				git(t, repo, "commit", "--allow-empty", "-qm", "base")
				git(t, repo, "worktree", "add", "-qb", "original", m.CWD)
				task.Worktree = &providers.TaskWorktree{Repo: repo, Path: m.CWD, Branch: "original"}
				refused = which != "worktree"
				if which == "removed-worktree" {
					task.Worktree.RemovedAt = &ended
				} else if which == "changed-branch" {
					git(t, m.CWD, "checkout", "-qb", "other")
				}
			case "other-command":
				task.CLI = "was-another-command"
			case "other-profile":
				task.Profile = task.CLI // would match the current command as a fallback
			case "other-alias":
				alias = true
			case "symlink":
				task.NativeHome, refused = filepath.Join(t.TempDir(), "same-home"), false
				if err := os.Symlink(home, task.NativeHome); err != nil {
					t.Fatal(err)
				}
			case "link-parent", "outside-link":
				parent, target := t.TempDir(), m.CWD
				if which == "outside-link" {
					parent, target = target, parent
				}
				child := filepath.Join(target, "child")
				if err := os.Mkdir(child, 0700); err != nil {
					t.Fatal(err)
				}
				link := filepath.Join(parent, "link")
				if err := os.Symlink(child, link); err != nil {
					t.Fatal(err)
				}
				task.Workdir, refused = link+"/..", which == "outside-link"
			case "legacy":
				task.NativeHome, task.ProfileAlias, refused = "", nil, false
			case "stricter-history":
				task.Autonomy, m.Autonomy, refused = providers.AutonomyFull, providers.AutonomyReadonly, false
			}
			if err := store.Write(m.ID, "manifest.json", m); err != nil {
				t.Fatal(err)
			}
			putTaskMeta(t, task)
			calls := 0
			s.LoginEnv = func() ([]string, error) {
				calls++
				if which == "removed-during-prepare" || which == "recreated-during-prepare" {
					// Removal and recreation can finish while resolving the session.
					git(t, task.Worktree.Repo, "worktree", "remove", m.CWD)
					if which == "removed-during-prepare" {
						if _, err := providers.MarkWorktreeRemoved(m.CWD); err != nil {
							t.Fatal(err)
						}
					}
					git(t, task.Worktree.Repo, "worktree", "add", "-q", m.CWD, task.Worktree.Branch)
				}
				return []string{"PATH=" + os.Getenv("PATH"), homeKey + "=" + home}, nil
			}
			var got model.Manifest
			s.AgentEnv = func(launch model.Manifest) ([]string, error) {
				got = launch
				return nil, errors.New("stop before PTY")
			}
			req := httptest.NewRequest(http.MethodPost, "/continue", strings.NewReader(`{"ws":"`+f.request.WS+`"}`))
			req.SetPathValue("id", task.ID)
			w := httptest.NewRecorder()
			s.continueTask(w, req)
			if refused {
				runs, err := store.List()
				if err != nil || len(runs) != 1 || got.ID != "" || w.Code != http.StatusBadRequest {
					t.Errorf("task fork crossed %s: runs=%d err=%v status=%d %s", which, len(runs), err, w.Code, w.Body)
				}
			} else if got.Autonomy != providers.AutonomyReadonly || got.NativeHome != m.NativeHome || got.ForkSourceID != task.SessionID || calls != 1 {
				t.Errorf("task fork failed to preserve launch settings: level=%s home=%q login calls=%d %s", got.Autonomy, got.NativeHome, calls, w.Body)
			} else if got.WorkspaceID != m.WorkspaceID || !task.MatchesWorkdir(got.CWD) || !task.MatchesProfile(got.Profile) {
				t.Errorf("continued in workspace %q, cwd %q, profile %q", got.WorkspaceID, got.CWD, got.Profile.Name)
			} else if !slices.Equal(got.Profile.Args, []string{flag, wantModel}) {
				t.Errorf("continued with %q, want %s %s", got.Profile.Args, flag, wantModel)
			}
		})
	}
}

func putTaskMeta(t *testing.T, meta providers.TaskMeta) {
	t.Helper()
	dir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, meta.ID, "meta.json"), string(b))
}

// FT55-03: 「在新 Agent 里接着问」 on an ended background task forks its
// native session in its directory, with its CLI, at its permission level
// (never wider than a later run of the session left it). Running, about to
// auto-continue, sessionless or out-of-workspace tasks are refused before
// anything is recorded; the transcript says which ones offer it.
func TestContinueTaskForksItsSessionAtItsLevel(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	root := sessionRoot(t, e, "sched")
	ws := e.workspace(root)
	other := e.workspace(sessionRoot(t, e, "elsewhere"))
	ended := time.Now().UTC().Add(-time.Minute)
	task := func(id, session, level string, status string) providers.TaskMeta {
		if session != "" {
			writeClaudeSession(t, e.home, root, session, "汇总昨天的告警", "告警汇总")
		}
		return providers.TaskMeta{ID: id, Name: "每日告警汇总", CLI: "fakecc", Engine: "claude", Profile: "Fake CC", Autonomy: level,
			Origin: "schedule", SessionID: session, Workdir: root, Status: status, Created: ended, Finished: &ended}
	}
	const ro, full, carried = "5f0c6a7e-5503-4000-8000-000000000001", "5f0c6a7e-5503-4000-8000-000000000002", "5f0c6a7e-5503-4000-8000-000000000003"
	putTaskMeta(t, task("t-ro", ro, providers.AutonomyReadonly, providers.TaskDone))
	putTaskMeta(t, task("t-full", full, providers.AutonomyFull, providers.TaskFailed))
	putTaskMeta(t, task("t-carried", carried, providers.AutonomyFull, providers.TaskDone))
	putTaskMeta(t, task("t-none", "", providers.AutonomyReadonly, providers.TaskDone))
	queued := task("t-queued", "", providers.AutonomyReadonly, providers.TaskQueued)
	queued.Finished = nil
	putTaskMeta(t, queued)
	// A later Loom run resumed t-carried's session at readonly.
	if err := store.Create(model.Manifest{Version: 1, ID: store.NewID(), Created: time.Now().UTC(), CWD: root, RootSessionID: carried,
		WorkspaceID: ws, NativeHome: filepath.Join(e.home, ".claude"),
		Autonomy: providers.AutonomyReadonly, Profile: model.Profile{Name: "Fake CC", Engine: "claude", Command: "fakecc"}}); err != nil {
		t.Fatal(err)
	}

	for id, want := range map[string]string{"t-ro": "continue", "t-none": "没有记下原生会话", "t-queued": ""} {
		var v transcriptView
		e.api(http.MethodGet, "/api/tasks/"+id+"/transcript", nil, &v)
		if got := map[bool]string{true: "continue"}[v.Continue] + v.NoContinue; !strings.Contains(got, want) || (want == "" && got != "") {
			t.Fatalf("%s transcript: continue=%v noContinue=%q", id, v.Continue, v.NoContinue)
		}
	}

	runs := func() int {
		l, err := store.List()
		if err != nil {
			t.Fatal(err)
		}
		return len(l)
	}
	before := runs()
	// The button was shown on t-ro; its runner is about to continue it when
	// the click arrives.
	pending := task("t-ro", ro, providers.AutonomyReadonly, providers.TaskDone)
	pending.AutoPending = true
	putTaskMeta(t, pending)
	for _, c := range []struct {
		id, ws string
		code   int
		text   string
	}{
		{"t-ro", ws, http.StatusConflict, "还在运行"},
		{"t-queued", ws, http.StatusConflict, "还在运行"},
		{"t-none", ws, http.StatusConflict, "没有记下原生会话"},
		{"t-full", other, http.StatusNotFound, "不在当前工作区"},
		{"nope", ws, http.StatusNotFound, "没有这个后台任务"},
	} {
		if w := e.do(http.MethodPost, "/api/tasks/"+c.id+"/continue", map[string]any{"ws": c.ws}, bearer); w.Code != c.code || !strings.Contains(w.Body.String(), c.text) {
			t.Fatalf("%s in %s: %d %s", c.id, c.ws, w.Code, w.Body)
		}
	}
	if n := runs(); n != before {
		t.Fatalf("refused continues recorded runs: %d -> %d", before, n)
	}
	putTaskMeta(t, task("t-ro", ro, providers.AutonomyReadonly, providers.TaskDone))

	for _, c := range []struct {
		id, session, level string
		low                bool
	}{
		{"t-ro", ro, providers.AutonomyReadonly, true},
		{"t-full", full, "", false},
		{"t-carried", carried, providers.AutonomyReadonly, true},
	} {
		var term terminalView
		e.api(http.MethodPost, "/api/tasks/"+c.id+"/continue", map[string]any{"ws": ws}, &term)
		m, err := store.Manifest(term.Agent.Run)
		if err != nil {
			t.Fatal(err)
		}
		argv := strings.Join(term.Command, " ")
		if m.ForkSourceID != c.session || m.Resume || m.CWD != root || m.Profile.Name != "Fake CC" || m.Autonomy != c.level || m.Leader ||
			!strings.Contains(argv, "--resume "+c.session+" --fork-session") ||
			strings.Contains(argv, "--permission-mode dontAsk") != c.low || strings.Contains(argv, "--dangerously-skip-permissions") == c.low {
			t.Fatalf("%s: manifest=%+v argv=%s", c.id, m, argv)
		}
	}
}
