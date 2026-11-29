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
