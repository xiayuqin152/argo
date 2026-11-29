package restore

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

// Protocol-only List/hello peer; unlike newEndedFixture this starts no ptyd.
func viewerR2Peer(t *testing.T, capable bool) *ptyd.Client {
	t.Helper()
	socket := fmt.Sprintf("@argo-restore-viewer-%d-%d", os.Getpid(), time.Now().UnixNano())
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, e := ln.Accept()
			if e != nil {
				return
			}
			func() {
				defer conn.Close()
				conn.SetDeadline(time.Now().Add(time.Second))
				if _, _, e := ptyd.ReadFrame(conn); e != nil {
					return
				}
				ptyd.WriteJSON(conn, ptyd.Response{OK: true, Version: ptyd.Version, AwaitViewer: capable, PID: 1})
				_, raw, e := ptyd.ReadFrame(conn)
				if e != nil {
					return
				}
				var req ptyd.Request
				json.Unmarshal(raw, &req)
				if req.Op == "list" {
					ptyd.WriteJSON(conn, ptyd.Response{OK: true, Terminals: []ptyd.Info{}})
				} else {
					ptyd.WriteJSON(conn, ptyd.Response{Error: "no terminal side effects in fixture"})
				}
			}()
		}
	}()
	t.Cleanup(func() { ln.Close(); <-done })
	return &ptyd.Client{Socket: socket}
}

func TestViewerR2RestoreRequestIntentAndFailureRetention(t *testing.T) {
	for _, mode := range []string{"restore", "ended", "headless", "old-peer"} {
		t.Run(mode, func(t *testing.T) {
			base := t.TempDir()
			t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
			t.Setenv("CODEX_HOME", filepath.Join(base, "codex"))
			root := filepath.Join(base, "root")
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
			s, wsStore, paths := newTestService(t, root)
			ws, err := workspacetest.Create(wsStore, "viewer", []workspace.Root{{Path: root, Kind: workspace.KindFolder}})
			if err != nil {
				t.Fatal(err)
			}
			m := model.Manifest{Version: 1, ID: store.NewID(), Created: time.Now().Add(-time.Hour), WorkspaceID: ws.ID, CWD: root, LaunchID: "old-launch", RootSessionID: "native-session", Profile: model.Profile{Name: "fixture", Engine: "codex", Command: "/bin/false"}}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			if err := store.Write(m.ID, "binding.json", map[string]string{"session_id": "native-session"}); err != nil {
				t.Fatal(err)
			}
			exited := time.Now().Add(-time.Minute)
			if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: m.LaunchID, Exited: &exited, EndReason: model.EndPTYDRestart}); err != nil {
				t.Fatal(err)
			}
			meta, _ := json.Marshal(agentMeta{Run: m.ID, Engine: "codex"})
			entry := ptyd.ManifestEntry{ID: "old-terminal", WS: ws.ID, CWD: root, Agent: meta, Created: m.Created}
			if err := ptyd.UpdateRestorable(paths, func([]ptyd.ManifestEntry) []ptyd.ManifestEntry { return []ptyd.ManifestEntry{entry} }); err != nil {
				t.Fatal(err)
			}
			peer := viewerR2Peer(t, mode != "old-peer")
			s.o.PTY = func() *ptyd.Client { return peer }
			calls := 0
			s.o.Launch = func(got model.Manifest, cli, workspace, cwd, ctx string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
				calls++
				if len(viewer) != 1 || viewer[0] != (mode != "headless") {
					t.Fatalf("restore lost explicit launch intent: %v", viewer)
				}
				if got.LaunchID == m.LaunchID || got.ID != m.ID {
					t.Fatal("restore identity changed incorrectly")
				}
				return ptyd.Info{ID: "new-terminal"}, nil
			}
			body, _ := json.Marshal(map[string]any{"ws": ws.ID, "awaitViewer": mode != "headless"})
			w := httptest.NewRecorder()
			r := httptest.NewRequest("POST", "/restore", bytes.NewReader(body))
			if mode == "ended" {
				s.reopenEnded(w, r)
			} else {
				s.restore(w, r)
			}
			if w.Code != 200 {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			var res result
			if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
				t.Fatal(err)
			}
			if mode == "old-peer" {
				pending, _ := ptyd.Restorable(paths)
				current, _ := store.Manifest(m.ID)
				if calls != 0 || len(res.Failed) != 1 || len(pending) != 1 || current.LaunchID != m.LaunchID {
					t.Fatalf("failure lost retry state: %s", w.Body)
				}
			} else if calls != 1 || len(res.Restored) != 1 || len(res.Failed) != 0 {
				t.Fatalf("wrong restore result: %s", w.Body)
			}
		})
	}
}
