package server

import (
	"bytes"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/debate"
	"loom/internal/paths"
	"loom/internal/ptyd"
	"loom/internal/statefile"
	"loom/internal/workspace"
)

func TestDebateStoreRecoveryOnServerBootAndReload(t *testing.T) {
	if isolate(t) {
		return
	}

	t.Run("schema-corrupt-v1-quarantines-and-recovers", func(t *testing.T) {
		payload := `{"version":1,"items":"corrupt"}`
		var statePath string
		e := newEnvUsing(t, func(token string, ws *workspace.Store, pty *ptyd.Client, web fs.FS, exe string, extras ...Registrar) (*Server, error) {
			var err error
			statePath, err = paths.State("review-debates.json")
			if err != nil {
				return nil, err
			}
			write(t, statePath, payload)
			return newServer(Timing{QueueEvery: time.Hour}, token, ws, pty, web, exe, extras...)
		})

		if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("corrupt %s remained on disk: %v", statePath, err)
		}
		matches, err := filepath.Glob(statePath + ".invalid-*")
		if err != nil || len(matches) != 1 {
			t.Fatalf("quarantine backups = %v, %v; want 1", matches, err)
		}
		if got, err := os.ReadFile(matches[0]); err != nil || string(got) != payload {
			t.Fatalf("quarantined bytes = %q, %v; want %q", got, err, payload)
		}

		var health struct{ Warnings []statefile.Warning }
		e.api("GET", "/api/health", nil, &health)
		if !slices.ContainsFunc(health.Warnings, func(w statefile.Warning) bool {
			return w.Component == "review-debates" && strings.Contains(w.Message, matches[0])
		}) {
			t.Fatalf("health warnings missing review-debates quarantine warning: %+v", health.Warnings)
		}

		rec := e.do("PUT", "/api/review-debates/settings", map[string]any{"maxRounds": 4, "quietRounds": 1}, bearer)
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT settings after quarantine = %d %s, want 200", rec.Code, rec.Body.String())
		}
		if _, err := e.s.debates.store.Create(debate.Debate{WS: "w1", Status: debate.StatusRunning, Config: debate.DefaultConfig()}); err != nil {
			t.Fatalf("store.Create after quarantine failed: %v", err)
		}

		// Runtime TextRewritten reload with corrupt file clears stale debates and recovers writes.
		write(t, statePath, `{"version":1,"items":"corrupt-reload"}`)
		statefile.TextRewritten()
		if got := e.s.debates.store.List(""); len(got) != 0 {
			t.Fatalf("stale debates remained after corrupt reload: %+v", got)
		}
		if _, err := e.s.debates.store.Create(debate.Debate{WS: "w1", Status: debate.StatusRunning, Config: debate.DefaultConfig()}); err != nil {
			t.Fatalf("store.Create after runtime reload failed: %v", err)
		}
	})

	t.Run("incompatible-v2-boots-readonly-with-409", func(t *testing.T) {
		original := []byte(`{"version":2,"items":{"v2":true}}`)
		var statePath string
		e := newEnvUsing(t, func(token string, ws *workspace.Store, pty *ptyd.Client, web fs.FS, exe string, extras ...Registrar) (*Server, error) {
			var err error
			statePath, err = paths.State("review-debates.json")
			if err != nil {
				return nil, err
			}
			write(t, statePath, string(original))
			return newServer(Timing{QueueEvery: time.Hour}, token, ws, pty, web, exe, extras...)
		})

		var health struct{ Warnings []statefile.Warning }
		e.api("GET", "/api/health", nil, &health)
		if !slices.ContainsFunc(health.Warnings, func(w statefile.Warning) bool {
			return w.Component == "review-debates" && w.Reason == "newer-version" && strings.Contains(w.Message, statePath)
		}) {
			t.Fatalf("health warnings missing review-debates newer-version warning: %+v", health.Warnings)
		}

		rec := e.do("PUT", "/api/review-debates/settings", map[string]any{"maxRounds": 4, "quietRounds": 1}, bearer)
		if rec.Code != http.StatusConflict {
			t.Fatalf("PUT settings on read-only v2 = %d %s, want 409", rec.Code, rec.Body.String())
		}
		if after, err := os.ReadFile(statePath); err != nil || !bytes.Equal(original, after) {
			t.Fatalf("newer-version file modified: %v %s", err, after)
		}
	})

	t.Run("compatible-v2-readable-and-tick-does-not-deliver", func(t *testing.T) {
		original := []byte(`{"version":2,"settings":{"maxRounds":6,"quietRounds":2},"items":[{"id":"d-v2","ws":"w1","status":"running","round":1,"outs":[{"seq":1,"to":"reviewer","kind":"review","text":"must not send","expect":true,"sent":false}]}]}`)
		var statePath string
		e := newEnvUsing(t, func(token string, ws *workspace.Store, pty *ptyd.Client, web fs.FS, exe string, extras ...Registrar) (*Server, error) {
			var err error
			statePath, err = paths.State("review-debates.json")
			if err != nil {
				return nil, err
			}
			write(t, statePath, string(original))
			return newServer(Timing{QueueEvery: time.Hour}, token, ws, pty, web, exe, extras...)
		})

		if d, ok := e.s.debates.store.Get("d-v2"); !ok || d.Status != debate.StatusRunning {
			t.Fatalf("compatible v2 debate unreadable: ok=%v d=%+v", ok, d)
		}
		if ids := e.s.debates.store.BusyIDs(); len(ids) != 0 {
			t.Fatalf("compatible v2 BusyIDs = %v, want empty", ids)
		}
		// Ticking the hub must be a safe no-op on a read-only newer-version store.
		e.s.debates.tick()
		if held := e.s.debates.heldOf("d-v2"); held != "" {
			t.Fatalf("tick touched read-only debate (held=%q)", held)
		}
		rec := e.do("PUT", "/api/review-debates/settings", map[string]any{"maxRounds": 4, "quietRounds": 1}, bearer)
		if rec.Code != http.StatusConflict {
			t.Fatalf("PUT settings on compatible v2 = %d %s, want 409", rec.Code, rec.Body.String())
		}
		if after, err := os.ReadFile(statePath); err != nil || !bytes.Equal(original, after) {
			t.Fatalf("compatible v2 file modified: %v %s", err, after)
		}
	})
}
