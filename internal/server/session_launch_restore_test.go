package server

import (
	"context"
	"encoding/json"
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
	"loom/internal/workspace/workspacetest"
)

// This fixture calls preparation only: no Server loops, PTY, shell or CLI.
func savedLaunchFixture(t *testing.T, engine string) (*Server, sessionAction, string, model.Manifest, model.Profile) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	// Where XDG is supported this disables the detector before scheduling probes.
	// The nonexistent shell and empty CLI directory also keep discovery inert
	// on platforms whose cache directory does not follow XDG.
	t.Setenv("XDG_CACHE_HOME", "relative-test-cache")
	t.Setenv("LOOM_CLI_PATH", t.TempDir())
	t.Setenv("SHELL", filepath.Join(t.TempDir(), "no-shell"))
	root, home := t.TempDir(), t.TempDir()
	wsStore := workspace.OpenAt(filepath.Join(t.TempDir(), "workspaces.json"))
	ws, err := workspacetest.Create(wsStore, "saved launch", []workspace.Root{{Path: root, Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	writeFile := func(path string, data []byte, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, mode); err != nil {
			t.Fatal(err)
		}
	}
	cli := filepath.Join(t.TempDir(), engine)
	writeFile(cli, []byte("fixture: never executed\n"), 0700)
	saved := model.Profile{Name: "Saved " + engine, Engine: engine, Command: engine, Path: cli, NativeHome: home,
		Args: []string{"--model", "saved-model"}}
	current := saved
	current.Command, current.Args = cli, []string{"--model", "current-model"}
	if engine == "claude" {
		saved.FallbackModels, current.FallbackModels = []string{"saved-fallback"}, []string{"current-fallback"}
	}
	configured := current
	configured.Path = "" // config stores command; Catalog resolves its path
	config, _ := json.Marshal(map[string]any{"profiles": []model.Profile{configured}})
	writeFile(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), config, 0600)
	id := store.UUID()
	var transcript string
	if engine == "codex" {
		transcript = filepath.Join(home, "sessions", "2026", "11", "15", "rollout-"+id+".jsonl")
		meta, _ := json.Marshal(map[string]any{"type": "session_meta", "timestamp": "2026-11-15T10:00:00Z", "payload": map[string]any{"id": id, "cwd": root}})
		user := []byte("\n" + `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"saved launch"}]}}` + "\n")
		writeFile(transcript, append(meta, user...), 0600)
	} else {
		transcript = providers.ClaudeTranscriptPath(home, root, id)
		meta, _ := json.Marshal(map[string]any{"type": "user", "sessionId": id, "cwd": root, "timestamp": "2026-11-15T10:00:00Z", "message": map[string]any{"role": "user", "content": "saved launch"}})
		writeFile(transcript, append(meta, '\n'), 0600)
	}
	previous := model.Manifest{Version: 2, ID: store.NewID(), Created: time.Now().UTC().Add(-time.Hour), CWD: root, WorkspaceID: ws.ID,
		Profile: saved, NativeHome: home, RootSessionID: id, Transcript: transcript, Leader: true, LeadPromptHash: "saved-template", LaunchID: "saved-launch",
		LeadPrompt: &model.LeadPromptSnapshot{Text: "private saved LD template", Source: providers.LeadCustom}}
	if engine == "codex" {
		window, compact := int64(1200), int64(900)
		previous.CodexContext = &model.CodexContext{WindowTokens: &window, AutoCompactTokens: &compact}
	}
	if err := store.Create(previous); err != nil {
		t.Fatal(err)
	}
	// A newer run on the same native ID in another workspace is not a source
	// of launch settings or authority for this workspace.
	foreign := previous
	foreign.ID, foreign.WorkspaceID, foreign.Created = store.NewID(), "foreign-workspace", previous.Created.Add(time.Minute)
	foreign.Profile.Args = []string{"--model", "foreign-model"}
	foreign.LeadPrompt = &model.LeadPromptSnapshot{Text: "foreign LD template", Source: providers.LeadCustom}
	if err := store.Create(foreign); err != nil {
		t.Fatal(err)
	}
	ix := sessions.New(sessions.Options{ClaudeHomes: []string{home}, CodexHomes: []string{home}, CacheDir: t.TempDir()})
	s := &Server{WS: wsStore, sessions: ix}
	return s, sessionAction{WS: ws.ID, Engine: engine}, id, previous, current
}

func TestSessionResumeSavedLaunchDefaults(t *testing.T) {
	for _, engine := range []string{"codex", "claude"} {
		t.Run(engine, func(t *testing.T) {
			s, body, id, previous, _ := savedLaunchFixture(t, engine)
			for _, newTab := range []bool{false, true} {
				body.NewTab = newTab
				p, refused := s.prepareSession(context.Background(), body, id, false)
				if refused != nil {
					t.Fatalf("resume refused: %+v", refused)
				}
				if !reflect.DeepEqual(p.m.Profile, previous.Profile) {
					t.Fatalf("saved launch profile replaced: got %+v, want %+v", p.m.Profile, previous.Profile)
				}
				if !p.m.Leader || p.m.LeadPromptHash != previous.LeadPromptHash || !reflect.DeepEqual(p.m.LeadPrompt, previous.LeadPrompt) || !reflect.DeepEqual(p.m.CodexContext, previous.CodexContext) || p.m.Autonomy != previous.Autonomy {
					t.Fatalf("lost saved LD settings: %+v", p.m)
				}
				if p.m.TeamID != previous.ID || p.carryLedger != previous.ID || !p.m.Resume || p.m.RootSessionID != id || p.m.ID == previous.ID {
					t.Fatalf("lost resume identity: %+v, ledger %q", p.m, p.carryLedger)
				}
			}
			// Preparing never persists a new run or mutates the predecessor.
			if saved, err := store.Manifest(previous.ID); err != nil || !reflect.DeepEqual(saved, previous) {
				t.Fatalf("preparation changed saved launch: %+v %v", saved, err)
			}
			if runs, err := store.List(); err != nil || len(runs) != 2 {
				t.Fatalf("preparation wrote a run: %d %v", len(runs), err)
			}
		})
	}
}

func TestSessionResumeNewTabUsesExplicitRootWithMissingDefault(t *testing.T) {
	s, body, id, _, _ := savedLaunchFixture(t, "codex")
	primary, selected := t.TempDir(), t.TempDir()
	project, ws, err := s.WS.CreateProject("resume destination", primary)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.WS.AddProjectRoot(project.ID, selected); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(primary); err != nil {
		t.Fatal(err)
	}
	body.NewTab, body.WS, body.Context = true, ws.ID, "root:"+selected
	p, refused := s.prepareSession(context.Background(), body, id, false)
	if refused != nil {
		t.Fatalf("explicit resume destination refused: %v", refused.err)
	}
	if p.m.CWD != selected || p.context != body.Context {
		t.Fatalf("new-tab resume cwd/context = %q/%q", p.m.CWD, p.context)
	}
}

func TestSessionResumeLaunchChoicesAndForkIdentity(t *testing.T) {
	s, body, id, previous, current := savedLaunchFixture(t, "codex")
	explicit := body
	explicit.Profile = current.Name // an explicit API choice, even the same name
	p, refused := s.prepareSession(context.Background(), explicit, id, false)
	if refused != nil || !reflect.DeepEqual(p.m.Profile, current) || !p.m.Leader || !reflect.DeepEqual(p.m.LeadPrompt, previous.LeadPrompt) {
		t.Fatalf("explicit profile lost priority: %+v %+v", p, refused)
	}
	for _, value := range []*model.CodexContext{nil, {WindowTokens: previous.CodexContext.WindowTokens}} {
		updated := body
		updated.CodexContext = model.CodexContextUpdate{Present: true, Value: value}
		p, refused := s.prepareSession(context.Background(), updated, id, false)
		if refused != nil || !reflect.DeepEqual(p.m.CodexContext, value) || !reflect.DeepEqual(p.m.Profile, previous.Profile) {
			t.Fatalf("explicit context update/clear lost priority: %+v %+v", p, refused)
		}
	}
	p, refused = s.prepareSession(context.Background(), body, id, true)
	if refused != nil || !reflect.DeepEqual(p.m.Profile, current) || p.m.Leader || p.m.LeadPrompt != nil || p.m.CodexContext != nil || p.m.TeamID != "" || p.carryLedger != "" || p.m.Resume || p.m.ForkSourceID != id {
		t.Fatalf("fork inherited old launch/team: %+v %+v", p, refused)
	}
	// A reduced launch never widens to LD/full on resume.
	previous.Leader, previous.CodexContext, previous.Autonomy = false, nil, providers.AutonomyReadonly
	if err := store.Write(previous.ID, "manifest.json", previous); err != nil {
		t.Fatal(err)
	}
	p, refused = s.prepareSession(context.Background(), body, id, false)
	if refused != nil || p.m.Leader || p.m.Autonomy != providers.AutonomyReadonly {
		t.Fatalf("resume widened saved autonomy: %+v %+v", p, refused)
	}
	body.Leader = true
	if _, refused := s.prepareSession(context.Background(), body, id, false); refused == nil || refused.err == nil || !strings.Contains(refused.err.Error(), "完全自主") {
		t.Fatalf("LD choice bypassed saved autonomy: %+v", refused)
	}
}

func TestSessionResumeRequiresTrustedSavedLaunch(t *testing.T) {
	for _, scope := range []string{"workspace", "home", "session"} {
		t.Run(scope, func(t *testing.T) {
			s, body, id, previous, current := savedLaunchFixture(t, "codex")
			switch scope {
			case "workspace":
				previous.WorkspaceID = "other-workspace"
			case "home":
				previous.NativeHome = t.TempDir()
				previous.Transcript = filepath.Join(previous.NativeHome, "sessions", "rollout-"+id+".jsonl")
			case "session":
				previous.RootSessionID = store.UUID()
				previous.Transcript = filepath.Join(previous.NativeHome, "sessions", "rollout-"+previous.RootSessionID+".jsonl")
			}
			if err := store.Write(previous.ID, "manifest.json", previous); err != nil {
				t.Fatal(err)
			}
			body.Profile = current.Name
			p, refused := s.prepareSession(context.Background(), body, id, false)
			if refused != nil || p.m.Leader || p.m.LeadPrompt != nil || p.m.CodexContext != nil || p.carryLedger != "" || p.m.TeamID == previous.ID || !reflect.DeepEqual(p.m.Profile, current) {
				t.Fatalf("restored untrusted launch across %s: %+v %+v", scope, p, refused)
			}
		})
	}
}

func TestSessionLeadSnapshotHistoryAndForks(t *testing.T) {
	for _, engine := range []string{"codex", "claude"} {
		t.Run(engine, func(t *testing.T) {
			s, body, id, previous, _ := savedLaunchFixture(t, engine)
			path, _ := providers.LeadPromptPath()
			if err := os.WriteFile(path, []byte("current handoff LD template"), 0600); err != nil {
				t.Fatal(err)
			}
			body.Leader = true
			p, refused := s.prepareSession(context.Background(), body, id, true)
			if refused != nil || !reflect.DeepEqual(p.m.LeadPrompt, previous.LeadPrompt) || p.m.TeamID != "" {
				t.Fatalf("native fork lost its trusted snapshot or inherited a team: %+v", refused)
			}
			fresh, err := handoffManifest(previous.Profile, previous.CWD, previous.WorkspaceID, true)
			if err != nil || fresh.LeadPrompt == nil || fresh.LeadPrompt.Text != "current handoff LD template" || fresh.LeadPromptHash == previous.LeadPromptHash {
				t.Fatalf("new handoff did not capture today's template: %v", err)
			}
			// Native legacy sessions cannot recover original text from a hash.
			previous.LeadPrompt = nil
			if err := store.Write(previous.ID, "manifest.json", previous); err != nil {
				t.Fatal(err)
			}
			for _, fork := range []bool{false, true} {
				p, refused = s.prepareSession(context.Background(), body, id, fork)
				if refused != nil || p.m.LeadPrompt != nil || p.m.LeadPromptHash != previous.LeadPromptHash {
					t.Fatalf("fabricated a historical snapshot: %+v", refused)
				}
			}
		})
	}
}

func TestStartAgentCapturesLeadBeforeLaunch(t *testing.T) {
	s, body, _, previous, _ := savedLaunchFixture(t, "codex")
	path, _ := providers.LeadPromptPath()
	if err := os.WriteFile(path, []byte("private original template"), 0600); err != nil {
		t.Fatal(err)
	}
	// Force a bounded failure during argv construction, before any PTY/CLI.
	if err := os.WriteFile(filepath.Join(previous.NativeHome, "config.toml"), []byte("invalid=["), 0600); err != nil {
		t.Fatal(err)
	}
	s.Exe = "/example/argo"
	for _, pending := range []bool{false, true} {
		id := store.NewID()
		if pending {
			if err := store.CreatePending(id); err != nil {
				t.Fatal(err)
			}
		}
		_, err := s.startAgent(id, pending, agentRequest{Leader: true, CWD: previous.CWD, WS: body.WS}, previous.Profile, previous.Profile.Path)
		if err == nil || !strings.Contains(err.Error(), "Codex 启动指令配置失败") {
			t.Fatalf("expected launch-argument refusal before native CLI: %v", err)
		}
		m, err := store.Manifest(id)
		if err != nil || m.Version != 2 || m.LeadPrompt == nil || m.LeadPrompt.Text != "private original template" {
			t.Fatalf("new/pending LD launch did not persist the snapshot: %v", err)
		}
		// Existing public views expose only metadata, never the saved body.
		view := buildTeam(m, "", model.Snapshot{}, time.Now(), "")
		data, err := json.Marshal(view)
		if err != nil || strings.Contains(string(data), "private original template") || strings.Contains(string(data), "lead_prompt") {
			t.Fatalf("team view exposed the private snapshot: %v", err)
		}
	}
}
