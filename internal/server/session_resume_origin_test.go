package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/sessions"
	"loom/internal/workspace"
)

// This fixture only prepares plans: no server listener, PTY or native CLI.
type resumeOriginFixture struct {
	server  *Server
	old     model.Manifest
	request sessionAction
}

func newResumeOriginFixture(t *testing.T, engine string) resumeOriginFixture {
	t.Helper()
	base := t.TempDir()
	for _, key := range []string{"XDG_STATE_HOME", "XDG_CONFIG_HOME"} {
		t.Setenv(key, filepath.Join(base, key))
	}
	// Disable background CLI discovery before Catalog reads, as the saved
	// launch fixture does; no probe may outlive this fixture's temp directory.
	t.Setenv("XDG_CACHE_HOME", "relative-test-cache")
	for _, key := range []string{"LOOM_RUN_ID", "LOOM_RUN_DIR", "LOOM_TASK_ID", "LOOM_LAUNCH_ID"} {
		t.Setenv(key, "")
	}
	homes := map[string]string{"claude": filepath.Join(base, "claude"), "codex": filepath.Join(base, "codex")}
	t.Setenv("CLAUDE_CONFIG_DIR", homes["claude"])
	t.Setenv("CODEX_HOME", homes["codex"])
	root := filepath.Join(base, "repo")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	wsStore := workspace.OpenAt(filepath.Join(base, "workspace.json"))
	_, ws, err := wsStore.CreateProject("origin", root)
	if err != nil {
		t.Fatal(err)
	}
	profile := model.Profile{Name: "original", Engine: engine, Command: "/bin/false", NativeHome: homes[engine]}
	chosen := profile
	chosen.Name = "chosen"
	otherEngine := "codex"
	if engine == "codex" {
		otherEngine = "claude"
	}
	other := model.Profile{Name: "other-engine", Engine: otherEngine, Command: "/bin/false", NativeHome: homes[otherEngine]}
	config, err := json.Marshal(map[string]any{"profiles": []model.Profile{profile, chosen, other}})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), string(config))
	id := "5f0c6a7e-5555-4000-8000-000000000090"
	transcript := filepath.Join(homes[engine], "projects", providers.ClaudeProjectPath(root), id+".jsonl")
	if engine == "codex" {
		transcript = filepath.Join(homes[engine], "sessions", "2026", "11", "14", "rollout-"+id+".jsonl")
		write(t, transcript, `{"type":"session_meta","timestamp":"2026-11-14T00:00:00Z","payload":{"id":"`+id+`","cwd":"`+root+`"}}`+"\n"+
			`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"original task"}]}}`+"\n")
	} else {
		write(t, transcript, `{"type":"user","sessionId":"`+id+`","cwd":"`+root+`","timestamp":"2026-11-14T00:00:00Z","message":{"role":"user","content":"original task"}}`+"\n")
	}
	old := model.Manifest{Version: 1, ID: "original-lead", Created: time.Now().Add(-time.Hour), CWD: root, WorkspaceID: ws.ID,
		Profile: profile, NativeHome: homes[engine], RootSessionID: id, Transcript: transcript,
		Leader: true, Title: "argo", LeadPromptHash: "original-prompt", Notify: model.NotifyNeeds}
	if err := store.Create(old); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(old.ID, "binding.json", providers.Binding{SessionID: "s1", Transcript: filepath.Join(filepath.Dir(transcript), "s1.jsonl")}); err != nil {
		t.Fatal(err)
	}
	s := &Server{WS: wsStore, sessions: sessions.New(sessions.Options{ClaudeHomes: []string{homes["claude"]}, CodexHomes: []string{homes["codex"]}, CacheDir: filepath.Join(base, "index-cache")})}
	return resumeOriginFixture{s, old, sessionAction{WS: ws.ID, Engine: engine, Profile: profile.Name}}
}

func (f resumeOriginFixture) prepare(t *testing.T, fork bool) *sessionPlan {
	t.Helper()
	p, refused := f.server.prepareSession(context.Background(), f.request, f.old.RootSessionID, fork)
	if refused != nil {
		t.Fatalf("prepare refused: %+v", refused)
	}
	return p
}

func TestPrepareSessionRestoresTrustedOrigin(t *testing.T) {
	for _, layout := range []string{"claude", "claude-launch-id", "codex"} {
		t.Run(layout, func(t *testing.T) {
			engine := strings.Split(layout, "-")[0]
			f := newResumeOriginFixture(t, engine)
			if layout == "claude-launch-id" {
				f.old.Transcript = "" // normal Claude launch records its ID before a transcript exists
				if err := store.Write(f.old.ID, "manifest.json", f.old); err != nil {
					t.Fatal(err)
				}
			}
			p := f.prepare(t, false)
			if p.m.ID == f.old.ID || p.m.TeamID != f.old.ID || !p.m.Leader || p.m.Title != "argo" || p.m.LeadPromptHash != f.old.LeadPromptHash || p.carryLedger != f.old.ID || p.m.Notify != f.old.Notify {
				t.Fatalf("original session lost its trusted source: %+v ledger=%q", p.m, p.carryLedger)
			}
			for _, mode := range []string{"native", "handoff"} {
				f.request.Mode = mode
				if mode == "handoff" {
					f.request.Profile = "other-engine"
				}
				fork := f.prepare(t, true)
				if fork.m.Resume || fork.m.TeamID != "" || fork.m.Leader || fork.m.Title != "" || fork.m.LeadPromptHash != "" || fork.carryLedger != "" || fork.m.Notify != f.old.Notify {
					t.Fatalf("%s fork inheritance: %+v ledger=%q", mode, fork.m, fork.carryLedger)
				}
				if mode == "native" && fork.m.ForkSourceID != f.old.RootSessionID || mode == "handoff" && (fork.m.Profile.Engine == engine || fork.m.NativeHome == f.old.NativeHome) {
					t.Fatalf("%s fork lost target identity: %+v", mode, fork.m)
				}
			}
		})
	}
}

func TestPrepareSessionOriginClearAndExplicitOptions(t *testing.T) {
	f := newResumeOriginFixture(t, "claude")
	latest := f.old
	latest.ID, latest.Created, latest.Resume, latest.TeamID = "latest", f.old.Created.Add(time.Minute), true, f.old.ID
	latest.Title, latest.Leader, latest.LeadPromptHash, latest.Notify = "", false, "latest-prompt", ""
	if err := store.Create(latest); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(latest.ID, "binding.json", providers.Binding{SessionID: "s2", Transcript: filepath.Join(filepath.Dir(latest.Transcript), "s2.jsonl")}); err != nil {
		t.Fatal(err)
	}
	// A newer run in the same team but on s1 is not the source of s0's name.
	other := latest
	other.ID, other.Created, other.RootSessionID, other.Transcript = "other-session", latest.Created.Add(time.Minute), "s1", filepath.Join(filepath.Dir(latest.Transcript), "s1.jsonl")
	other.Title, other.Leader = "another session", true
	if err := store.Create(other); err != nil {
		t.Fatal(err)
	}
	p := f.prepare(t, false)
	if p.m.TeamID != f.old.ID || p.m.Title != "" || p.m.Leader || p.m.Notify != "" || p.m.LeadPromptHash != latest.LeadPromptHash || p.carryLedger != latest.ID {
		t.Fatalf("newest source's clear was lost: %+v ledger=%q", p.m, p.carryLedger)
	}
	f.request.Leader, f.request.Profile = true, "chosen"
	p = f.prepare(t, false)
	if !p.m.Leader || p.m.Profile.Name != "chosen" || p.m.Title != "" || p.carryLedger != latest.ID {
		t.Fatalf("explicit choices lost: %+v ledger=%q", p.m, p.carryLedger)
	}
}

func TestPrepareSessionOriginKeepsAutonomy(t *testing.T) {
	f := newResumeOriginFixture(t, "claude")
	f.old.Leader, f.old.Autonomy = false, providers.AutonomyReadonly
	if err := store.Write(f.old.ID, "manifest.json", f.old); err != nil {
		t.Fatal(err)
	}
	for _, fork := range []bool{false, true} {
		p := f.prepare(t, fork)
		if p.m.Autonomy != providers.AutonomyReadonly || p.m.Leader {
			t.Fatalf("fork=%v widened source permission: %+v", fork, p.m)
		}
		f.request.Leader = true
		_, refused := f.server.prepareSession(context.Background(), f.request, f.old.RootSessionID, fork)
		if refused == nil || refused.err == nil || !strings.Contains(refused.err.Error(), "团队 Leader") {
			t.Fatalf("fork=%v allowed restricted source as Leader: %+v", fork, refused)
		}
		f.request.Leader = false
	}
}

// A wrapper can bind a different home's copy of the launch ID. Both
// transcripts retain the restriction, but only the launch can supply its team.
func TestSessionHistoryBoundHome(t *testing.T) {
	for _, engine := range []string{"codex", "claude"} {
		t.Run(engine, func(t *testing.T) {
			f := newResumeOriginFixture(t, engine)
			m := f.old
			m.Leader, m.Autonomy = false, providers.AutonomyReadonly
			if err := store.Write(m.ID, "manifest.json", m); err != nil {
				t.Fatal(err)
			}
			b := sessions.Session{Engine: engine, ID: m.RootSessionID, Home: t.TempDir(), CWD: m.CWD}
			b.Transcript = writeSessionReadOutput(t, engine, b.Home, b.CWD, b.ID, "bound", "review", "ok")
			alias := filepath.Join(t.TempDir(), "alias")
			if err := os.Symlink(b.Home, alias); err != nil {
				t.Fatal(err)
			}
			bound := providers.Binding{SessionID: b.ID, Transcript: alias + strings.TrimPrefix(b.Transcript, b.Home)}
			if err := store.Write(m.ID, "binding.json", bound); err != nil {
				t.Fatal(err)
			}
			target := m.Profile
			target.Name, target.NativeHome = "bound", b.Home
			writeAdoptProfiles(t, m.Profile, target)
			f.server.sessions.AddHome(engine, b.Home)
			if err := f.server.sessions.Scan(t.Context()); err != nil {
				t.Fatal(err)
			}
			f.server.LoginEnvPeek = func() ([]string, bool) { return []string{"PATH=" + os.Getenv("PATH")}, true }
			f.request.Profile, f.request.Source = target.Name, sessions.SessionSource(b)
			for _, fork := range []bool{false, true} {
				plan := f.prepare(t, fork)
				if plan.m.Autonomy != providers.AutonomyReadonly || plan.m.NativeHome != b.Home || plan.sess.Transcript != b.Transcript ||
					plan.trustedRunID != "" || plan.carryLedger != "" || plan.m.TeamID == m.ID || plan.m.Title != "" {
					t.Fatalf("fork=%t: autonomy=%q home=%q transcript=%q trusted=%q ledger=%q team=%q title=%q",
						fork, plan.m.Autonomy, plan.m.NativeHome, plan.sess.Transcript, plan.trustedRunID, plan.carryLedger, plan.m.TeamID, plan.m.Title)
				}
			}
			preview, refused := f.server.prepareSessionPreview(t.Context(), f.request, b.ID)
			if refused != nil || preview.resumePreview().Autonomy != providers.AutonomyReadonly {
				t.Fatalf("readonly preview: plan=%+v refusal=%+v", preview, refused)
			}
			f.request.Leader = true
			if _, r := f.server.prepareSession(t.Context(), f.request, b.ID, false); r == nil || r.err == nil || !strings.Contains(r.err.Error(), "团队 Leader") {
				t.Fatalf("restricted source allowed Leader: %+v", r)
			}
			if engine == "claude" {
				// Claude can report the worktree's synthetic project path
				// while still writing the original record in the bound home.
				hook := providers.Binding{SessionID: b.ID, Transcript: filepath.Join(alias, "projects", "worktree", b.ID+".jsonl")}
				if err := store.Write(m.ID, "binding.json", hook); err != nil {
					t.Fatal(err)
				}
				if h, err := inspectSessionHistory(t.Context(), b, "other"); err != nil || h.strictestAutonomy != m.Autonomy || !h.hasForeignWS {
					t.Fatalf("worktree hook lost bound permissions: %+v %v", h, err)
				}
				if _, r := f.server.prepareSessionPreview(t.Context(), f.request, b.ID); r == nil || r.err == nil || !strings.Contains(r.err.Error(), "团队 Leader") {
					t.Fatalf("worktree preview allowed restricted Leader: %+v", r)
				}
			}

			a := sessions.Session{Engine: engine, ID: b.ID, Home: m.NativeHome, Transcript: m.Transcript}
			if h, err := inspectSessionHistory(t.Context(), a, "other"); err != nil || h.strictestAutonomy != m.Autonomy || !h.hasForeignWS || h.newestWorkspace != m.WorkspaceID {
				t.Fatalf("lost original launch: %+v %v", h, err)
			}
			other := b
			other.Transcript = filepath.Join(filepath.Dir(b.Transcript), "other.jsonl")
			if h, err := inspectSessionHistory(t.Context(), other, "other"); err != nil || h != (sessionHistoryMeta{}) {
				t.Fatalf("same ID, different transcript inherited history: %+v %v", h, err)
			}
			m.WorkspaceID = "other"
			if err := store.Write(m.ID, "manifest.json", m); err != nil {
				t.Fatal(err)
			}
			f.request.Leader = false
			caller := context.WithValue(t.Context(), cliCallerKey{}, cliCaller{Agent: true, Workspace: f.request.WS})
			if _, r := f.server.prepareSession(caller, f.request, b.ID, false); r == nil || r.status != http.StatusForbidden {
				t.Fatalf("foreign binding escaped the workspace check: %+v", r)
			}
			if err := store.WriteFile(m.ID, "binding.json", []byte("{broken")); err != nil {
				t.Fatal(err)
			}
			if _, err := inspectSessionHistory(t.Context(), a, m.WorkspaceID); err == nil || !strings.Contains(err.Error(), "绑定记录不可读") {
				t.Fatalf("unreadable restricted binding accepted: %v", err)
			}
		})
	}
}

func TestSessionHistoryThroughParentOfLink(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			f := newResumeOriginFixture(t, engine)
			old := f.old
			other := t.TempDir()
			child, link := filepath.Join(old.NativeHome, "child"), filepath.Join(other, "link")
			if err := os.Mkdir(child, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(child, link); err != nil {
				t.Fatal(err)
			}
			// Both homes contain the same native ID and relative transcript.
			suffix := strings.TrimPrefix(old.Transcript, old.NativeHome)
			write(t, other+suffix, "{}\n")
			old.NativeHome = link + "/.."
			old.Transcript = old.NativeHome + suffix
			old.Leader, old.Autonomy = false, providers.AutonomyReadonly
			if err := store.Write(old.ID, "manifest.json", old); err != nil {
				t.Fatal(err)
			}
			binding := providers.Binding{SessionID: old.RootSessionID, Transcript: old.Transcript}
			for _, home := range []string{f.old.NativeHome, other} {
				want := home == f.old.NativeHome
				record := sessions.Session{Engine: engine, ID: old.RootSessionID, Home: home, Transcript: home + suffix}
				if (sessionSourceOf(engine, binding) == sessions.SessionSource(record)) != want {
					t.Errorf("incorrect source for %s in %q, want match=%t", engine, home, want)
				}
				hist, err := inspectSessionHistory(t.Context(), record, old.WorkspaceID)
				if err != nil || (hist.strictestAutonomy == old.Autonomy) != want {
					t.Errorf("permission history in %q: %+v, want match=%t, err=%v", home, hist, want, err)
				}
				next := model.Manifest{ID: store.NewID(), Created: time.Now(), WorkspaceID: old.WorkspaceID, Profile: old.Profile,
					Resume: true, NativeHome: home, RootSessionID: record.ID, Transcript: record.Transcript}
				_, prev, err := providers.ResolveResumeFrom(next, []model.Manifest{old})
				if err != nil || (prev.ID == old.ID) != want {
					t.Errorf("resume predecessor in %q: %q, want match=%t, err=%v", home, prev.ID, want, err)
				}
			}
			// Queue migration follows the current binding, not a launch alias.
			if err := store.Write(old.ID, "binding.json", binding); err != nil {
				t.Fatal(err)
			}
			next := f.old
			next.ID = store.NewID()
			if runs, err := runsOfSession(next, next.NativeHome, binding.SessionID); err != nil || !reflect.DeepEqual(runs, []string{old.ID}) {
				t.Errorf("lost the original queue: %v, %v", runs, err)
			}
			if !sameQueueTranscript(binding.Transcript, next.Transcript) || sameQueueTranscript(binding.Transcript, other+suffix) {
				t.Error("receipt cursor followed the copy")
			}
			live := liveRuns{{m: old}}
			index := live.index()
			copy := sessions.Session{Engine: engine, ID: binding.SessionID, Home: other, Transcript: other + suffix}
			if _, owned := live.owner(copy); owned {
				t.Error("live run blocked the copy")
			}
			for _, snapshot := range [][]sessions.Session{nil, {copy}} {
				got := f.server.liveSearchCandidates(index, "", "", snapshot, map[string]liveOwner{})
				if len(got) != 1 || got[0].Transcript != next.Transcript {
					t.Errorf("live search followed the copy (indexed=%d): %+v", len(snapshot), got)
				}
			}
		})
	}
}

func TestClaudeLaunchProjectThroughParentOfLink(t *testing.T) {
	f := newResumeOriginFixture(t, "claude")
	old := f.old
	old.Transcript, old.Leader, old.Autonomy = "", false, providers.AutonomyReadonly
	other := t.TempDir()
	link, child := filepath.Join(other, "link"), filepath.Join(old.CWD, "child")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(child, link); err != nil {
		t.Fatal(err)
	}
	old.CWD = link + "/.."
	if err := store.Write(old.ID, "manifest.json", old); err != nil {
		t.Fatal(err)
	}
	// The current binding has already moved. Only the launch cwd can
	// distinguish these copies of the original ID under the same home.
	for _, cwd := range []string{f.old.CWD, other} {
		want := cwd == f.old.CWD
		s := sessions.Session{Engine: "claude", ID: old.RootSessionID, CWD: cwd, Home: old.NativeHome}
		s.Transcript = filepath.Join(s.Home, "projects", providers.ClaudeProjectPath(cwd), s.ID+".jsonl")
		if !want {
			write(t, s.Transcript, "{}\n")
		}
		h, err := inspectSessionHistory(t.Context(), s, old.WorkspaceID)
		if err != nil || (h.strictestAutonomy == old.Autonomy) != want {
			t.Errorf("launch permission for %q: %+v, want match=%t, err=%v", cwd, h, want, err)
		}
		next := f.old
		next.ID, next.Created, next.Resume, next.Transcript, next.CWD = store.NewID(), time.Now(), true, s.Transcript, cwd
		_, prev, err := providers.ResolveResumeFrom(next, []model.Manifest{old})
		if err != nil || (prev.ID == old.ID) != want {
			t.Errorf("launch predecessor for %q: %q, want match=%t, err=%v", cwd, prev.ID, want, err)
		}
	}
}

func TestSessionHistoryRecordedTranscripts(t *testing.T) {
	for _, engine := range []string{"codex", "claude"} {
		t.Run(engine, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			b := sessions.Session{Engine: engine, ID: store.UUID(), Home: t.TempDir(), CWD: t.TempDir()}
			b.Transcript = writeSessionReadOutput(t, engine, b.Home, b.CWD, b.ID, "review", "task", "ok")
			// With no binding file, the manifest transcript itself records B.
			m := model.Manifest{Version: 1, ID: store.NewID(), Created: time.Now(), Profile: model.Profile{Engine: engine},
				WorkspaceID: "foreign", CWD: b.CWD, NativeHome: t.TempDir(), RootSessionID: b.ID, Transcript: b.Transcript, Autonomy: providers.AutonomyWorkspace}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			// An older manifest format can have only the launch ID. The
			// binding after /clear is its only evidence of the native home.
			m.ID, m.Created, m.WorkspaceID = store.NewID(), m.Created.Add(time.Second), "local"
			m.NativeHome, m.Transcript, m.Autonomy = "", "", providers.AutonomyShell
			m.CWD = filepath.Join(t.TempDir(), "linked-project")
			if err := os.Symlink(b.CWD, m.CWD); err != nil {
				t.Fatal(err)
			}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			next := providers.Binding{SessionID: store.UUID()}
			next.Transcript = writeSessionReadOutput(t, engine, b.Home, b.CWD, next.SessionID, "after", "clear", "ok")
			if err := store.Write(m.ID, "binding.json", next); err != nil {
				t.Fatal(err)
			}
			// Neither workspace nor workspace-shell contains the other.
			h, err := inspectSessionHistory(t.Context(), b, "local")
			if err != nil || h.strictestAutonomy != providers.AutonomyReadonly || !h.hasForeignWS || h.newestWorkspace != "local" {
				t.Fatalf("lost one of the two restrictions: %+v %v", h, err)
			}
			if engine == "claude" {
				b.CWD = t.TempDir()
				b.Transcript = writeSessionReadOutput(t, engine, b.Home, b.CWD, b.ID, "unrelated", "task", "ok")
				if h, err := inspectSessionHistory(t.Context(), b, "local"); err != nil || h != (sessionHistoryMeta{}) {
					t.Fatalf("unrelated Claude project inherited launch restrictions: %+v %v", h, err)
				}
			}
		})
	}
}

func TestPrepareSessionOriginRejectsForeignIdentity(t *testing.T) {
	for _, change := range []string{"workspace", "home", "engine", "session", "transcript", "forged-team", "unreadable-binding", "current-workspace", "current-home"} {
		t.Run(change, func(t *testing.T) {
			f := newResumeOriginFixture(t, "claude")
			old := f.old
			switch change {
			case "workspace", "current-workspace":
				old.WorkspaceID = "another-workspace"
			case "home", "current-home":
				old.NativeHome = filepath.Join(t.TempDir(), "another-home")
			case "engine":
				old.Profile.Engine = "codex"
			case "session":
				old.RootSessionID = "another-session"
			case "transcript":
				old.Transcript = filepath.Join(filepath.Dir(old.Transcript), "another-session.jsonl")
			case "forged-team":
				old.Resume, old.TeamID = true, "unrecorded-team"
			case "unreadable-binding":
				if err := store.WriteFile(old.ID, "binding.json", []byte("{")); err != nil {
					t.Fatal(err)
				}
			}
			if strings.HasPrefix(change, "current-") {
				if err := store.Write(old.ID, "binding.json", providers.Binding{SessionID: f.old.RootSessionID, Transcript: f.old.Transcript}); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.Write(old.ID, "manifest.json", old); err != nil {
				t.Fatal(err)
			}
			p := f.prepare(t, false)
			if p.m.TeamID != p.m.ID || p.m.Leader || p.m.Title != "" || p.m.Notify != "" || p.m.LeadPromptHash != "" || p.carryLedger != "" {
				t.Fatalf("inherited a foreign source: %+v ledger=%q", p.m, p.carryLedger)
			}
		})
	}
}

// Reopen uses the same resume preparation as history and takeover, without
// launching a terminal. A user pin overrides only this new run's manual name.
func TestPrepareSessionReopenTitle(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		for _, c := range []struct {
			name string
			body map[string]any
			want string
		}{
			{"omitted", map[string]any{}, "argo"},
			{"null", map[string]any{"title": nil}, "argo"},
			{"manual", map[string]any{"title": "  我的排查  "}, "我的排查"},
			{"manual-spacing", map[string]any{"title": "排查  收尾"}, "排查  收尾"},
			{"clear", map[string]any{"title": ""}, ""},
			{"blank-clear", map[string]any{"title": "  "}, ""},
			{"rune-limit", map[string]any{"title": strings.Repeat("排", 200)}, strings.Repeat("排", 200)},
		} {
			t.Run(engine+"/"+c.name, func(t *testing.T) {
				f := newResumeOriginFixture(t, engine)
				f.request.Profile = "" // unmanaged display labels are not profile identifiers
				// This fixture originally moved its live binding to s1; an
				// omitted profile needs evidence for the session being resumed.
				if err := store.Write(f.old.ID, "binding.json", providers.Binding{SessionID: f.old.RootSessionID, Transcript: f.old.Transcript}); err != nil {
					t.Fatal(err)
				}
				data, err := json.Marshal(c.body)
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(data, &f.request); err != nil {
					t.Fatal(err)
				}
				p, refused := f.server.prepareSession(context.Background(), f.request, f.old.RootSessionID, false)
				if refused != nil {
					t.Fatalf("valid reopened title refused: %v", refused.err)
				}
				if p.m.Title != c.want {
					t.Fatalf("reopened manual title = %q, want %q", p.m.Title, c.want)
				}
				if !p.m.Resume || p.m.RootSessionID != f.old.RootSessionID || p.m.Transcript != f.old.Transcript || p.m.NativeHome != f.old.NativeHome || p.m.CWD != f.old.CWD || p.m.WorkspaceID != f.old.WorkspaceID || p.m.Profile.Name != f.old.Profile.Name || p.m.TeamID != f.old.ID || p.carryLedger != f.old.ID {
					t.Fatalf("title option changed native resume identity: %+v", p.m)
				}
				if old, err := store.Manifest(f.old.ID); err != nil || old.Title != "argo" {
					t.Fatalf("title option changed original manifest: %+v, %v", old, err)
				}
			})
		}
	}
}

func TestPrepareSessionReopenTitleRejectsInvalidOrFork(t *testing.T) {
	for _, c := range []struct {
		name, title, message string
		fork                 bool
	}{
		{"newline", "a\nb", "标题不能", false},
		{"control", "a\x00b", "标题不能", false},
		{"too-long", strings.Repeat("排", 201), "标题不能", false},
		{"fork-name", "我的排查", "分叉不支持 title", true},
		{"fork-clear", "", "分叉不支持 title", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newResumeOriginFixture(t, "claude")
			data, err := json.Marshal(map[string]any{"title": c.title})
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(data, &f.request); err != nil {
				t.Fatal(err)
			}
			plan, refused := f.server.prepareSession(context.Background(), f.request, f.old.RootSessionID, c.fork)
			if plan != nil || refused == nil || refused.err == nil || !strings.Contains(refused.err.Error(), c.message) {
				t.Fatalf("title must refuse before launch: plan=%+v, refused=%+v", plan, refused)
			}
		})
	}
}

func TestPrepareSessionReopenTitleWithoutPriorRun(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		for _, pinned := range []bool{false, true} {
			name := "automatic"
			if pinned {
				name = "pinned"
			}
			t.Run(engine+"/"+name, func(t *testing.T) {
				f := newResumeOriginFixture(t, engine)
				// Only test-created files under t.TempDir are removed/reconfigured.
				dir, err := store.Dir(f.old.ID)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.RemoveAll(dir); err != nil {
					t.Fatal(err)
				}
				config, err := json.Marshal(map[string]any{"profiles": []model.Profile{f.old.Profile}})
				if err != nil {
					t.Fatal(err)
				}
				write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), string(config))
				f.request.Profile = ""
				want := ""
				if pinned {
					want = "我的排查"
					if err := json.Unmarshal([]byte(`{"title":"我的排查"}`), &f.request); err != nil {
						t.Fatal(err)
					}
				}
				p := f.prepare(t, false)
				if p.m.Title != want || !p.m.Resume || p.m.RootSessionID != f.old.RootSessionID || p.m.Transcript != f.old.Transcript || p.m.NativeHome != f.old.NativeHome || p.m.Profile.Name != f.old.Profile.Name || p.m.TeamID != p.m.ID || p.carryLedger != "" {
					t.Fatalf("unmanaged session without a prior run: %+v, ledger=%q", p.m, p.carryLedger)
				}
			})
		}
	}
}

func TestPrepareSessionReopenTitleDoesNotGuessProfile(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			f := newResumeOriginFixture(t, engine)
			f.request.Profile = "" // two same-home profiles, live binding moved to s1
			f.old.Profile.Args = []string{"--model", "saved-model"}
			if err := store.Write(f.old.ID, "manifest.json", f.old); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(`{"title":"我的排查"}`), &f.request); err != nil {
				t.Fatal(err)
			}
			// The original launch is still a trusted predecessor after its
			// live binding moved. Its saved profile, not the title, decides.
			plan, refused := f.server.prepareSession(context.Background(), f.request, f.old.RootSessionID, false)
			if refused != nil || plan == nil {
				t.Fatalf("trusted launch must restore: plan=%+v, refused=%+v", plan, refused)
			}
			if !reflect.DeepEqual(plan.m.Profile, f.old.Profile) || plan.m.Title != "我的排查" || !plan.m.Leader || plan.m.TeamID != f.old.ID || plan.carryLedger != f.old.ID || plan.m.LeadPromptHash != f.old.LeadPromptHash {
				t.Fatalf("trusted launch lost saved settings: %+v ledger=%q", plan.m, plan.carryLedger)
			}
			// Without that trusted record, neither the manual title nor two
			// same-home profiles establish which CLI this session used.
			dir, err := store.Dir(f.old.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(dir); err != nil { // test-owned t.TempDir only
				t.Fatal(err)
			}
			plan, refused = f.server.prepareSession(context.Background(), f.request, f.old.RootSessionID, false)
			if plan != nil || refused == nil || refused.err == nil || !strings.Contains(refused.err.Error(), "无法确定这个会话原来用哪个 CLI") {
				t.Fatalf("manual title must not choose a CLI without a trusted launch: plan=%+v, refused=%+v", plan, refused)
			}
		})
	}
}

// History metadata is keyed only by engine/session. It can name a removed
// profile from a different workspace/home, so only ResolveResume may decide
// whether an automatic CLI candidate should yield to a saved launch.
func TestSessionResumeProfileSelectionIntent(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		for _, scope := range []string{"trusted", "none", "workspace", "home"} {
			t.Run(engine+"/"+scope, func(t *testing.T) {
				f := newResumeOriginFixture(t, engine)
				f.old.Profile.Args = []string{"--model", "saved-model"}
				available := f.old.Profile
				available.Name, available.Args = "available", []string{"--model", "current-model"}
				unavailable := available
				unavailable.Name, unavailable.Command = "unavailable", filepath.Join(t.TempDir(), "missing-cli")
				writeProfiles := func(list ...model.Profile) {
					t.Helper()
					for i := range list {
						list[i].Path = "" // Path is resolved by Catalog, never stored in config.
					}
					data, err := json.Marshal(map[string]any{"profiles": list})
					if err != nil {
						t.Fatal(err)
					}
					write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), string(data))
				}
				writeProfiles(available, unavailable)
				switch scope {
				case "none":
					dir, err := store.Dir(f.old.ID)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.RemoveAll(dir); err != nil { // fixture-owned only
						t.Fatal(err)
					}
				case "workspace":
					f.old.WorkspaceID = "foreign-workspace"
				case "home":
					f.old.NativeHome = t.TempDir()
				}
				if scope != "none" {
					if err := store.Write(f.old.ID, "manifest.json", f.old); err != nil {
						t.Fatal(err)
					}
					if err := store.Write(f.old.ID, "binding.json", providers.Binding{SessionID: f.old.RootSessionID, Transcript: f.old.Transcript}); err != nil {
						t.Fatal(err)
					}
				}
				catalog, err := providers.Catalog()
				if err != nil {
					t.Fatal(err)
				}
				if len(catalog) != 2 || !catalog[0].Available || catalog[1].Available {
					t.Fatalf("catalog: %+v", catalog)
				}
				available = providers.ProfilesFromCatalog(catalog)[0]
				runs, err := newestRunsBySession()
				if err != nil {
					t.Fatal(err)
				}
				run, hasRun := runs[sessionHomeKey(engine, f.old.RootSessionID, available.NativeHome)]
				name, missing := originProfile(providers.ProfilesFromCatalog(catalog), engine, available.NativeHome, run, hasRun)
				// Display provenance follows the observed transcript home, even
				// when the saved manifest's home prevents trusted inheritance.
				if name != "" || hasRun != (scope != "none") || (hasRun && missing != "original") || (!hasRun && missing != "") {
					t.Fatalf("row provenance: profile=%q missing=%q hasRun=%v", name, missing, hasRun)
				}
				decode := func(fields map[string]any) sessionAction {
					t.Helper()
					fields["ws"], fields["engine"], fields["newTab"] = f.request.WS, engine, true
					data, err := json.Marshal(fields)
					if err != nil {
						t.Fatal(err)
					}
					var body sessionAction
					if err := json.Unmarshal(data, &body); err != nil {
						t.Fatal(err)
					}
					return body
				}
				trusted := scope == "trusted"
				_, refused := f.server.prepareSession(context.Background(), decode(map[string]any{}), f.old.RootSessionID, false)
				if trusted && refused != nil || !trusted && refused == nil {
					t.Fatalf("default trust decision: %+v", refused)
				}
				body := decode(map[string]any{"autoProfile": available.Name})
				plan, refused := f.server.prepareSession(context.Background(), body, f.old.RootSessionID, false)
				if refused != nil || plan == nil {
					t.Fatalf("automatic candidate refused: %+v", refused)
				}
				want := available
				if trusted {
					want = f.old.Profile
				}
				if !reflect.DeepEqual(plan.m.Profile, want) || plan.m.Leader != trusted {
					t.Fatalf("automatic candidate replaced scoped default: got %+v want %+v", plan.m, want)
				}
				if trusted && (plan.m.TeamID != f.old.ID || plan.carryLedger != f.old.ID) || !trusted && (plan.m.TeamID != plan.m.ID || plan.carryLedger != "" || plan.m.LeadPromptHash != "" || plan.m.CodexContext != nil) {
					t.Fatalf("automatic candidate inherited foreign identity: %+v", plan)
				}
				// Real API query parsing must resolve the same scoped intent as POST.
				q := url.Values{"ws": {f.request.WS}, "engine": {engine}, "autoProfile": {available.Name}, "newTab": {"1"}, "context": {"root:" + f.old.CWD}}
				r := httptest.NewRequest(http.MethodGet, "/api/sessions/fixture/resume-check?"+q.Encode(), nil)
				r.SetPathValue("id", f.old.RootSessionID)
				w := httptest.NewRecorder()
				f.server.checkSessionResume(w, r)
				var check struct{ Leader bool }
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &check) != nil || check.Leader != trusted {
					t.Fatalf("resume-check lost selection intent: %d %s", w.Code, w.Body.String())
				}
				// Even a same-name explicit choice uses the current configuration;
				// it wins over a saved launch and any automatic fallback.
				currentSameName := available
				currentSameName.Name = "original"
				writeProfiles(currentSameName, available, unavailable)
				explicit := decode(map[string]any{"profile": currentSameName.Name, "autoProfile": unavailable.Name})
				plan, refused = f.server.prepareSession(context.Background(), explicit, f.old.RootSessionID, false)
				if refused != nil {
					t.Fatalf("explicit same-name choice refused: %v", refused.err)
				}
				if plan == nil || !reflect.DeepEqual(plan.m.Profile, currentSameName) || plan.m.Leader != trusted {
					t.Fatalf("explicit same-name choice lost precedence: %+v %+v", plan, refused)
				}
				if !trusted {
					body = decode(map[string]any{"autoProfile": unavailable.Name})
					if _, refused := f.server.prepareSession(context.Background(), body, f.old.RootSessionID, false); refused == nil {
						t.Fatal("unavailable automatic CLI admitted")
					}
					otherHome := available
					otherHome.Name, otherHome.NativeHome = "other-home", t.TempDir()
					writeProfiles(otherHome)
					body = decode(map[string]any{"autoProfile": otherHome.Name})
					if _, refused := f.server.prepareSession(context.Background(), body, f.old.RootSessionID, false); refused == nil {
						t.Fatal("automatic CLI bypassed native-home boundary")
					}
				}
			})
		}
	}
}
