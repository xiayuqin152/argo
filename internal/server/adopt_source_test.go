package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/paths"
	"loom/internal/sessions"
)

func TestAdoptSessionPlanUsesBoundSource(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			ctx := context.Background()
			s, action, id, previous, current := savedLaunchFixture(t, engine)
			bound := providers.ManualSession{Engine: engine, ID: id, CWD: previous.CWD, Transcript: previous.Transcript}
			assertPlan := func(t *testing.T, command string, want model.Profile) {
				t.Helper()
				plan, refused := s.prepareAdoptSession(ctx, action, command, bound)
				if refused != nil {
					t.Fatalf("adopt refused: %+v", refused)
				}
				if plan.m.Transcript != bound.Transcript || plan.m.NativeHome != previous.NativeHome {
					t.Fatalf("adopt planned %q from the wrong source with profile %q, want %q", plan.m.Transcript, plan.m.Profile.Name, bound.Transcript)
				}
				if !reflect.DeepEqual(plan.m.Profile, want) || plan.cli != want.Path || !plan.m.Resume || plan.m.RootSessionID != id {
					t.Fatalf("adopt planned profile %+v, CLI %q, resume=%t, id=%q, want profile %+v and resume of %q", plan.m.Profile, plan.cli, plan.m.Resume, plan.m.RootSessionID, want, id)
				}
			}
			t.Run("single_source", func(t *testing.T) {
				assertPlan(t, current.Command, current)
				assertPlan(t, "", previous.Profile)
			})

			t.Run("same_home_same_basename", func(t *testing.T) {
				alt := current
				alt.Name, alt.Args = "alternate", []string{"--model", "alternate-model"}
				alt.Command = filepath.Join(bound.CWD, "other bin", engine)
				alt.Path = alt.Command
				writeExec(t, alt.Command, "#!/bin/sh\nexit 99\n")
				alias := filepath.Join(bound.CWD, "alternate-cli")
				if err := os.Symlink(alt.Command, alias); err != nil {
					t.Fatal(err)
				}
				for _, order := range [][]model.Profile{{current, alt}, {alt, current}} {
					writeAdoptProfiles(t, order...)
					assertPlan(t, current.Command, current)
					assertPlan(t, `VAR=value "`+alt.Command+`" --resume `+id, alt)
					assertPlan(t, alias, alt)
					assertPlan(t, "./alternate-cli", alt)
					// A saved launch must not break a tie between current CLIs.
					plan, refused := s.prepareAdoptSession(ctx, action, engine, bound)
					if plan != nil || refused == nil || refused.err == nil || !strings.Contains(refused.err.Error(), "请选择") {
						t.Fatalf("ambiguous short command: plan=%+v refusal=%+v", plan, refused)
					}
				}
				// A bare configured command can still have an exact resolved path.
				t.Setenv("PATH", filepath.Dir(current.Path))
				resolved := current
				resolved.Command = engine
				writeAdoptProfiles(t, alt, resolved)
				assertPlan(t, current.Path, resolved)
			})

			t.Run("path_match_preserves_profile_name_case", func(t *testing.T) {
				alt := current
				alt.Name, alt.Command = strings.ToUpper(current.Name), filepath.Join(t.TempDir(), engine)
				writeExec(t, alt.Command, "#!/bin/sh\nexit 99\n")
				writeAdoptProfiles(t, alt, current)
				assertPlan(t, current.Command, current)
			})

			other := current
			other.Name, other.NativeHome, other.Command = "Other "+engine, t.TempDir(), filepath.Join(t.TempDir(), engine)
			writeExec(t, other.Command, "#!/bin/sh\nexit 99\n")
			relative, err := filepath.Rel(previous.NativeHome, bound.Transcript)
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(bound.Transcript)
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(other.NativeHome, relative), string(data))
			writeAdoptProfiles(t, other, current)
			s.sessions.AddHome(engine, other.NativeHome)
			_, _, err = s.sessions.Lookup(ctx, engine, id)
			var ambiguous *sessions.AmbiguousError
			if !errors.As(err, &ambiguous) || len(ambiguous.Choices) != 2 {
				t.Fatalf("fixture needs two indexed homes with the same ID: %v", err)
			}

			t.Run("duplicate_source", func(t *testing.T) {
				assertPlan(t, current.Command, current)
				assertPlan(t, engine, current)
				assertPlan(t, "", previous.Profile)
			})
			writeAdoptProfiles(t, other)
			t.Run("other_home_profile_only", func(t *testing.T) {
				for _, command := range []string{other.Command, engine} {
					plan, refused := s.prepareAdoptSession(ctx, action, command, bound)
					if plan != nil || refused == nil || refused.err == nil || !strings.Contains(refused.err.Error(), "会话目录") {
						t.Fatalf("adopt %q with a profile from another home: plan=%+v refusal=%+v", command, plan, refused)
					}
				}
				// An unregistered file must not select another executable
				// with the same basename. The saved launch names this file.
				assertPlan(t, current.Command, previous.Profile)
			})

			s.sessions = sessions.New(sessions.Options{ClaudeHomes: []string{other.NativeHome}, CodexHomes: []string{other.NativeHome}, CacheDir: t.TempDir()})
			for _, tc := range []struct{ name, transcript string }{
				{"bound_source_unindexed", bound.Transcript},
				{"no_bound_source", ""},
			} {
				t.Run(tc.name, func(t *testing.T) {
					session := bound
					session.Transcript = tc.transcript
					plan, refused := s.prepareAdoptSession(ctx, action, current.Command, session)
					if plan != nil || refused == nil || !errors.Is(refused.err, sessions.ErrSourceChanged) {
						t.Fatalf("adopt without a recoverable source: plan=%+v refusal=%+v", plan, refused)
					}
				})
			}
		})
	}
}

func writeAdoptProfiles(t *testing.T, profiles ...model.Profile) {
	t.Helper()
	for i := range profiles {
		profiles[i].Path = ""
	}
	config, err := json.Marshal(map[string]any{"profiles": profiles})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), string(config))
}

func TestAdoptHandStartedClaudeInSecondHome(t *testing.T) {
	if isolate(t) {
		return
	}
	r := newHandRig(t, fastTiming())
	a, b := filepath.Join(r.e.home, ".claude"), t.TempDir()
	data, err := os.ReadFile(providers.ClaudeTranscriptPath(a, r.root, r.id))
	if err != nil {
		t.Fatal(err)
	}
	record := providers.ClaudeTranscriptPath(b, r.root, r.id)
	write(t, record, string(data))
	term, log := r.startAs("CLAUDE_CONFIG_DIR="+b+" "+filepath.Join(r.bin, "claude"), " --session-id "+r.id)
	// Only A is indexed. Don't exit B to resume the wrong conversation.
	if code, body := r.adopt(term, nil); code != http.StatusConflict || !strings.Contains(body, "session_source_changed") {
		t.Fatalf("unindexed home: %d %s", code, body)
	}
	stayLog(t, log, "", 100*time.Millisecond)
	profiles := []model.Profile{
		{Name: "A", Engine: "claude", Command: filepath.Join(a, "bin", "claude"), NativeHome: a},
		{Name: "B", Engine: "claude", Command: filepath.Join(b, "bin", "claude"), NativeHome: b},
	}
	for _, p := range profiles {
		writeExec(t, p.Command, "#!/bin/sh\nexec sleep 60\n")
	}
	writeAdoptProfiles(t, profiles...)
	r.e.s.sessions.AddHome("claude", b)
	code, body := r.adopt(term, nil)
	var got terminalView
	if code != http.StatusOK || json.Unmarshal([]byte(body), &got) != nil || got.Agent == nil {
		t.Fatalf("adopting B: %d %s", code, body)
	}
	m, err := store.Manifest(got.Agent.Run)
	if err != nil || !m.Resume || m.RootSessionID != r.id || m.Profile.Name != "B" ||
		!paths.SameDir(m.NativeHome, b) || !sameFile(m.Transcript, record) || r.read(log) != "/exit\r" {
		t.Fatalf("adopted wrong source: %+v err=%v keys=%q", m, err, r.read(log))
	}
}

func TestAdoptRejectsReplacedRecordBeforeEnter(t *testing.T) {
	if isolate(t) {
		return
	}
	timing := fastTiming()
	timing.KnownEnterDelay = 500 * time.Millisecond
	r := newHandRig(t, timing)
	term, log := r.start(" --session-id " + r.id)
	path := providers.ClaudeTranscriptPath(filepath.Join(r.e.home, ".claude"), r.root, r.id)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	write(t, path+".new", string(data))
	done := make(chan int, 1)
	go func() { code, _ := r.adopt(term, nil); done <- code }()
	waitLog(t, log, "/exit")
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != http.StatusConflict || r.read(log) != "/exit" {
		t.Fatalf("takeover reached the replacement record: status=%d keys=%q", code, r.read(log))
	}
}

func TestAdoptRechecksRecordAtLaunch(t *testing.T) {
	s, action, id, m, p := savedLaunchFixture(t, "claude")
	bound := providers.ManualSession{Engine: "claude", ID: id, CWD: m.CWD, Transcript: m.Transcript}
	plan, refused := s.prepareAdoptSession(t.Context(), action, p.Command, bound)
	if refused != nil {
		t.Fatalf("adopt refused: %+v", refused)
	}
	path := m.Transcript
	plan.adoptRecord = takeoverRecordAt(path)
	appendQueueTranscript(t, path, "{\"type\":\"summary\"}\n")
	if takeoverRecordAt(path) != plan.adoptRecord {
		t.Fatal("normal CLI flush changed the record identity")
	}
	// Replace the file during the last holder check, after the CLI exited.
	write(t, path+".new", readFile(t, path))
	prev := providers.RegisterExternalSessionOwner(func(string, string, string, func(int) bool) (providers.ExternalSessionError, bool) {
		if err := os.Rename(path+".new", path); err != nil {
			t.Fatal(err)
		}
		return providers.ExternalSessionError{}, false
	})
	t.Cleanup(func() { providers.RegisterExternalSessionOwner(prev) })
	if _, refused := s.launchPlan(plan); refused == nil || !errors.Is(refused.err, sessions.ErrSourceChanged) {
		t.Fatalf("resume after replacement: %+v", refused)
	}
	if _, err := store.Manifest(plan.m.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no resume manifest, got %v", err)
	}
}
