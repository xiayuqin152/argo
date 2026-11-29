package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/restore"
)

// Same in-process Unix frame fixture used by agent_input_test. No PTY,
// daemon, wrapper or target command is started by this peer.
func viewerR2Wire(t *testing.T, capable bool, answer func(ptyd.Request) ptyd.Response) *ptyd.Client {
	t.Helper()
	socket := fmt.Sprintf("@argo-viewer-r2-%d-%d", os.Getpid(), time.Now().UnixNano())
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var connections sync.WaitGroup
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			connections.Add(1)
			go func() {
				defer connections.Done()
				defer conn.Close()
				conn.SetDeadline(time.Now().Add(10 * time.Second))
				if _, _, err := ptyd.ReadFrame(conn); err != nil {
					return
				}
				ptyd.WriteJSON(conn, ptyd.Response{OK: true, Version: ptyd.Version, PID: 1, AwaitViewer: capable})
				_, raw, err := ptyd.ReadFrame(conn)
				if err != nil {
					return
				}
				var req ptyd.Request
				if json.Unmarshal(raw, &req) != nil {
					return
				}
				ptyd.WriteJSON(conn, answer(req))
			}()
		}
	}()
	t.Cleanup(func() { ln.Close(); <-done; connections.Wait() })
	return &ptyd.Client{Socket: socket}
}

func viewerR2Server(t *testing.T, f resumeOriginFixture, peer *ptyd.Client) *Server {
	t.Helper()
	s := f.server
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.PTY, s.Exe = peer, "/fixture/argo"
	s.agents, s.ends = newAgentHub(s), newEndRecorder(s)
	s.continues, s.trust = newContinueEngine(s), newTrustNotices()
	s.queue = &queueHub{s: s, runs: map[string]*runQueue{}, kickCh: make(chan string, 32)}
	t.Cleanup(func() { s.cancel(); s.bg.Wait() })
	// The generic origin fixture deliberately moves its binding to s1. For
	// native fork/restart here use the real fixture transcript instead.
	if err := store.Write(f.old.ID, "binding.json", map[string]string{"session_id": f.old.RootSessionID, "transcript_path": f.old.Transcript}); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestViewerR2PageResumeAndForkReachStrictCreate(t *testing.T) {
	for _, action := range []string{"new-agent", "resume", "session-fork", "agent-fork", "background"} {
		t.Run(action, func(t *testing.T) {
			f := newResumeOriginFixture(t, "codex")
			creates := make(chan ptyd.Request, 2)
			meta, _ := json.Marshal(agentMeta{Run: f.old.ID, Launch: f.old.LaunchID, Engine: "codex", Profile: f.old.Profile.Name})
			source := ptyd.Info{ID: "source", Alive: true, WS: f.old.WorkspaceID, CWD: f.old.CWD, Agent: meta, Cols: 80, Rows: 24}
			if action != "agent-fork" {
				source.Agent = nil
			}
			var listingMu sync.Mutex
			listing := []ptyd.Info{source}
			peer := viewerR2Wire(t, true, func(req ptyd.Request) ptyd.Response {
				listingMu.Lock()
				defer listingMu.Unlock()
				switch req.Op {
				case "list":
					return ptyd.Response{OK: true, Terminals: append([]ptyd.Info(nil), listing...)}
				case "create", "create-await-viewer":
					creates <- req
					info := ptyd.Info{ID: "new", Alive: true, WS: req.Spec.WS, CWD: req.Spec.CWD, Agent: req.Spec.Agent, AwaitingViewer: req.Op == "create-await-viewer", ViewerDeadline: time.Now().Add(time.Minute)}
					listing = append(listing, info)
					// Response metadata is irrelevant to view rendering in this fixture.
					return ptyd.Response{OK: true, Terminal: &ptyd.Info{ID: "new", Alive: true}}
				default:
					return ptyd.Response{Error: "offline reader unavailable"}
				}
			})
			s := viewerR2Server(t, f, peer)
			body := map[string]any{"ws": f.old.WorkspaceID, "engine": "codex", "profile": f.old.Profile.Name, "awaitViewer": action != "background"}
			if action == "session-fork" || action == "agent-fork" || action == "new-agent" {
				body["prompt"] = "keep this fork instruction"
				body["cwd"] = f.old.CWD
			}
			raw, _ := json.Marshal(body)
			r := httptest.NewRequest("POST", "/fixture", bytes.NewReader(raw))
			r.SetPathValue("id", f.old.RootSessionID)
			r.SetPathValue("run", f.old.ID)
			w := httptest.NewRecorder()
			if action == "new-agent" {
				s.createAgent(w, r)
			} else if action == "agent-fork" {
				s.forkAgent(w, r)
			} else {
				s.launchSession(w, r, action == "session-fork")
			}
			if w.Code != 200 {
				t.Fatalf("%d %s", w.Code, w.Body.String())
			}
			var req ptyd.Request
			select {
			case req = <-creates:
			case <-time.After(time.Second):
				t.Fatal("no creation request")
			}
			protected := action != "background"
			if (req.Op == "create-await-viewer") != protected {
				t.Fatalf("unprotected creation: %+v", req)
			}
			if strings.Contains(strings.Join(req.Spec.Command, " "), "--await-viewer") != protected {
				t.Fatal("wrapper intent lost", req.Spec.Command)
			}
			var agent agentMeta
			json.Unmarshal(req.Spec.Agent, &agent)
			if agent.Run == "" || agent.Launch == "" {
				t.Fatal("creation lost launch identity")
			}
			if action == "session-fork" || action == "agent-fork" || action == "new-agent" {
				s.bg.Wait()
				var saved queueDoc
				if err := store.Read(agent.Run, "queue.json", &saved); err != nil {
					t.Fatal(err)
				}
				if len(saved.Items) != 1 || saved.Items[0].Text != "keep this fork instruction" || !saved.Items[0].Submit {
					t.Fatalf("lost first message after startup failure: %+v", saved)
				}
				q := s.queue.runs[agent.Run]
				if q != nil && !q.starting {
					t.Fatal("failed launch released first message")
				}
			}
		})
	}
}

func TestViewerR2RestartOldPeerRefusesBeforeAnyOldTerminalOperation(t *testing.T) {
	f := newResumeOriginFixture(t, "codex")
	var operations []string
	peer := viewerR2Wire(t, false, func(req ptyd.Request) ptyd.Response {
		operations = append(operations, req.Op)
		return ptyd.Response{Error: "must not touch terminal"}
	})
	s := viewerR2Server(t, f, peer)
	s.AgentResumable = func(model.Manifest) bool { return true }
	s.ReopenAgent = func(string, string, string, string, int, int, *model.Profile) (ptyd.Info, bool, error) {
		t.Error("unexpected reopen")
		return ptyd.Info{}, false, nil
	}
	s.ReopenAgentWithContext = func(string, string, string, string, int, int, *model.Profile, model.CodexContextUpdate, ...bool) (ptyd.Info, bool, error) {
		t.Error("unexpected reopen")
		return ptyd.Info{}, false, nil
	}
	q := &runQueue{loaded: true, doc: queueDoc{Items: []queueItem{{ID: "keep", Text: "saved failure input"}}}}
	s.queue.runs[f.old.ID] = q
	r := httptest.NewRequest("POST", "/restart", strings.NewReader(`{"awaitViewer":true,"force":true}`))
	r.SetPathValue("run", f.old.ID)
	w := httptest.NewRecorder()
	s.agentRestart(w, r)
	if w.Code == 200 || !strings.Contains(w.Body.String(), "不支持等待页面就绪") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if len(operations) != 0 || len(q.doc.Items) != 1 || q.doc.Items[0].Text != "saved failure input" {
		t.Fatalf("old terminal or queue changed: %v %+v", operations, q.doc.Items)
	}
}

func TestViewerR2RestartPropagatesToRestoreLaunch(t *testing.T) {
	f := newResumeOriginFixture(t, "codex")
	creates := make(chan ptyd.Request, 1)
	meta, _ := json.Marshal(agentMeta{Run: f.old.ID, Launch: f.old.LaunchID, Engine: "codex"})
	peer := viewerR2Wire(t, true, func(req ptyd.Request) ptyd.Response {
		switch req.Op {
		case "list":
			return ptyd.Response{OK: true, Terminals: []ptyd.Info{{ID: "released-shell", Alive: true, WS: f.old.WorkspaceID, CWD: f.old.CWD, EndedAgent: meta}}}
		case "create-await-viewer":
			creates <- req
			return ptyd.Response{OK: true, Terminal: &ptyd.Info{ID: "new", Alive: true}}
		default:
			return ptyd.Response{Error: "no live CLI operation allowed"}
		}
	})
	s := viewerR2Server(t, f, peer)
	rs := restore.New(restore.Options{PTY: func() *ptyd.Client { return peer }, WS: s.WS, Launch: s.LaunchAgent, WithManifest: s.WithManifest})
	s.AgentResumable = func(model.Manifest) bool { return true }
	s.ReopenAgent = rs.Reopen
	s.ReopenAgentWithContext = rs.ReopenWithContext
	r := httptest.NewRequest("POST", "/restart", strings.NewReader(`{"awaitViewer":true}`))
	r.SetPathValue("run", f.old.ID)
	w := httptest.NewRecorder()
	s.agentRestart(w, r)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	select {
	case req := <-creates:
		if req.Op != "create-await-viewer" {
			t.Fatal("restart intent lost")
		}
	case <-time.After(time.Second):
		t.Fatal("no protected create")
	}
}
