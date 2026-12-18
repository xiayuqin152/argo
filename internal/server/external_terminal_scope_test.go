package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/browser"
	"loom/internal/control"
	"loom/internal/debate"
	"loom/internal/ptyd"
	"loom/internal/statefile"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

func nonTempTestRoot(t *testing.T) string {
	t.Helper()
	for _, base := range []string{"/dev/shm", "/var/tmp"} {
		if st, err := os.Stat(base); err != nil || !st.IsDir() {
			continue
		}
		dir, err := os.MkdirTemp(base, "argo-ext-scope-*")
		if err == nil {
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			if real, rerr := filepath.EvalSymlinks(dir); rerr == nil {
				return real
			}
			return dir
		}
	}
	t.Fatal("could not create a temporary directory outside /tmp")
	return ""
}

func TestExternalTerminalDownloadAndBrowserUpload(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	dir1 := filepath.Join(root, "ws1")
	dir2 := filepath.Join(root, "ws2")
	outside := filepath.Join(root, "outside")
	for _, d := range []string{dir1, dir2, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	wsStore := workspace.OpenAt(filepath.Join(root, "workspaces.json"))
	ws1, err := workspacetest.Create(wsStore, "ws1", []workspace.Root{{Path: dir1, Name: "ws1", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	ws1Tie, err := wsStore.Create("ws1-tie", ws1.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	ws2, err := workspacetest.Create(wsStore, "ws2", []workspace.Root{{Path: dir2, Name: "ws2", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}

	tmpDir, err := os.MkdirTemp("/tmp", "argo-ext-dl-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
	tmpFile := filepath.Join(tmpDir, "sample.txt")
	write(t, tmpFile, "hello-external")
	tmpSubDir := filepath.Join(tmpDir, "bundle")
	write(t, filepath.Join(tmpSubDir, "inside.txt"), "bundle-content")
	realTmpFile, _ := filepath.EvalSymlinks(tmpFile)
	realTmpSubDir, _ := filepath.EvalSymlinks(tmpSubDir)

	terms := map[string]ptyd.Info{
		"hc-w1":  {ID: "hc-w1", External: true, WS: "", CWD: dir1, CwdNow: dir1, Alive: true},
		"hc-out": {ID: "hc-out", External: true, WS: "", CWD: outside, CwdNow: outside, Alive: true},
	}
	granted := map[string]bool{
		realTmpFile:         true,
		realTmpSubDir:       true,
		realTmpSubDir + "/": true,
	}

	s := &Server{
		WS:    wsStore,
		Token: testToken,
		PTY: fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			switch req.Op {
			case "get":
				info, ok := terms[req.ID]
				if !ok {
					return ptyd.Response{Error: "terminal not found"}
				}
				return ptyd.Response{OK: true, Terminal: &info}
			case "file-grant":
				if _, ok := terms[req.ID]; !ok {
					return ptyd.Response{Error: "terminal not found"}
				}
				return ptyd.Response{OK: true, Allowed: granted[req.Path]}
			default:
				return ptyd.Response{OK: true}
			}
		}),
	}

	mux := http.NewServeMux()
	s.registerFileAndGitRoutes(mux)

	getStatus := func(endpoint, wsID, path, termID string) *httptest.ResponseRecorder {
		t.Helper()
		q := url.Values{"ws": {wsID}, "path": {path}, "terminal": {termID}}
		r := httptest.NewRequest(http.MethodGet, endpoint+"?"+q.Encode(), nil)
		r.Host = "127.0.0.1"
		bearer(r)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}

	// GET /api/download: ws1 and equal-depth tie ws1Tie succeed; ws2 and outside return 403.
	for _, tc := range []struct {
		name, wsID, termID string
		want               int
	}{
		{"w1-in-ws1", ws1.ID, "hc-w1", http.StatusOK},
		{"w1-in-ws1-tie", ws1Tie.ID, "hc-w1", http.StatusOK},
		{"w1-in-ws2", ws2.ID, "hc-w1", http.StatusForbidden},
		{"out-in-ws1", ws1.ID, "hc-out", http.StatusForbidden},
	} {
		t.Run("download/"+tc.name, func(t *testing.T) {
			w := getStatus("/api/download", tc.wsID, tmpFile, tc.termID)
			if w.Code != tc.want {
				t.Fatalf("GET /api/download = %d %s, want %d", w.Code, w.Body, tc.want)
			}
			if tc.want == http.StatusOK && w.Body.String() != "hello-external" {
				t.Fatalf("unexpected download body %q", w.Body.String())
			}
		})
	}

	// GET /api/download/dir/plan and /api/download/dir
	for _, ep := range []string{"/api/download/dir/plan", "/api/download/dir"} {
		for _, tc := range []struct {
			name, wsID, termID string
			want               int
		}{
			{"w1-in-ws1", ws1.ID, "hc-w1", http.StatusOK},
			{"w1-in-ws1-tie", ws1Tie.ID, "hc-w1", http.StatusOK},
			{"w1-in-ws2", ws2.ID, "hc-w1", http.StatusForbidden},
			{"out-in-ws1", ws1.ID, "hc-out", http.StatusForbidden},
		} {
			t.Run(ep+"/"+tc.name, func(t *testing.T) {
				w := getStatus(ep, tc.wsID, tmpSubDir, tc.termID)
				if w.Code != tc.want {
					t.Fatalf("GET %s = %d %s, want %d", ep, w.Code, w.Body, tc.want)
				}
			})
		}
	}

	// BrowserUpload
	ctx := context.Background()
	for _, tc := range []struct {
		name, wsID, termID string
		wantOK             bool
	}{
		{"w1-in-ws1", ws1.ID, "hc-w1", true},
		{"w1-in-ws1-tie", ws1Tie.ID, "hc-w1", true},
		{"w1-in-ws2", ws2.ID, "hc-w1", false},
		{"out-in-ws1", ws1.ID, "hc-out", false},
	} {
		t.Run("browser-upload/"+tc.name, func(t *testing.T) {
			files, err := s.BrowserUpload(ctx, browser.Caller{WS: tc.wsID, Terminal: tc.termID}, []string{tmpFile})
			if tc.wantOK {
				if err != nil || len(files) != 1 || files[0].Terminal != tc.termID {
					t.Fatalf("BrowserUpload = %+v, %v", files, err)
				}
				return
			}
			var fault *browser.Fault
			if !errors.As(err, &fault) || fault.Status != http.StatusForbidden {
				t.Fatalf("BrowserUpload err = %v, want 403 *browser.Fault", err)
			}
		})
	}
}

func TestExternalTerminalChatImageModeB(t *testing.T) {
	// Keep workspace roots strictly outside /tmp, $XDG_RUNTIME_DIR, and uploads so
	// artifact.Scope cannot authorize them through tempRoots() via scope.Recent.
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	nonTemp := nonTempTestRoot(t)
	dir1 := filepath.Join(nonTemp, "ws1")
	outside := filepath.Join(nonTemp, "outside")
	for _, d := range []string{dir1, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	wsStore := workspace.OpenAt(filepath.Join(t.TempDir(), "workspaces.json"))
	if _, err := workspacetest.Create(wsStore, "ws1", []workspace.Root{{Path: dir1, Name: "ws1", Kind: workspace.KindFolder}}); err != nil {
		t.Fatal(err)
	}

	imgBytes := chatImagePNG(t, 8, 7)
	imgInWS := filepath.Join(dir1, "diagram.png")
	imgOut := filepath.Join(outside, "secret.png")
	write(t, imgInWS, string(imgBytes))
	write(t, imgOut, string(imgBytes))

	transcript := filepath.Join(t.TempDir(), "session.jsonl")
	line := `{"type":"user","uuid":"u1","cwd":` + mustJSONString(t, dir1) + `,"message":{"role":"user","content":"@` + imgInWS + ` @` + imgOut + `"}}` + "\n"
	write(t, transcript, line)
	stableImageTranscript(t, transcript)

	terms := map[string]ptyd.Info{
		"hc-w1":  {ID: "hc-w1", External: true, WS: "", CWD: dir1, CwdNow: dir1, Alive: true, PID: os.Getpid()},
		"hc-out": {ID: "hc-out", External: true, WS: "", CWD: outside, CwdNow: outside, Alive: true, PID: os.Getpid()},
	}
	s := &Server{
		WS: wsStore,
		PTY: fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			if req.Op == "get" {
				if info, ok := terms[req.ID]; ok {
					return ptyd.Response{OK: true, Terminal: &info}
				}
				return ptyd.Response{Error: "terminal not found"}
			}
			return ptyd.Response{OK: true}
		}),
	}

	origin := terminalAgentIdentity{
		Engine:  "claude",
		Session: "ext-chat-sess",
		PID:     os.Getpid(),
		Start:   providers.ProcessStart(os.Getpid()),
		Started: time.Now().UTC(),
	}
	requestImage := func(termID, imgPath string) *httptest.ResponseRecorder {
		t.Helper()
		q := url.Values{"session": {origin.Session}, "offset": {"0"}, "path": {imgPath}}
		r := httptest.NewRequest(http.MethodGet, "/api/terminals/"+termID+"/chat/image?"+q.Encode(), nil)
		r.SetPathValue("id", termID)
		w := httptest.NewRecorder()
		s.serveChatImage(w, r, q, origin, transcript)
		return w
	}

	// External terminal in ws1 serves the referenced workspace PNG with 200 OK.
	if w := requestImage("hc-w1", imgInWS); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), imgBytes) {
		t.Fatalf("hc-w1 workspace image = %d (%d bytes) %s, want 200", w.Code, w.Body.Len(), w.Body)
	}
	// External terminal in ws1 cannot serve an outside-workspace PNG.
	if w := requestImage("hc-w1", imgOut); w.Code != http.StatusForbidden {
		t.Fatalf("hc-w1 outside image = %d %s, want 403", w.Code, w.Body)
	}
	// External terminal outside all workspaces gets 403 for both workspace and outside PNGs.
	if w := requestImage("hc-out", imgInWS); w.Code != http.StatusForbidden {
		t.Fatalf("hc-out workspace image = %d %s, want 403", w.Code, w.Body)
	}
	if w := requestImage("hc-out", imgOut); w.Code != http.StatusForbidden {
		t.Fatalf("hc-out outside image = %d %s, want 403", w.Code, w.Body)
	}
}

func mustJSONString(t *testing.T, v string) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestExternalTerminalDebateAuthorAndReviewerContext(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	dir1 := filepath.Join(e.home, "ext-debate-ws1")
	dir2 := filepath.Join(e.home, "ext-debate-ws2")
	outside := filepath.Join(e.home, "ext-debate-outside")
	for _, d := range []string{dir1, dir2, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ws1, err := workspacetest.Create(e.s.WS, "ws1", []workspace.Root{{Path: dir1, Name: "ws1", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	ws1Tie, err := e.s.WS.Create("ws1-tie", ws1.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	ws2, err := workspacetest.Create(e.s.WS, "ws2", []workspace.Root{{Path: dir2, Name: "ws2", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}

	// Start a real hand-typed fake Claude CLI so providers.ForegroundProcesses and
	// native transcript binding prove a genuine unmanaged session.
	realTerm, hf := e.handSide(ws1.ID, dir1)
	hf.turn("实现功能", "已完成")
	waitUnmanaged(t, e, realTerm.ID, func(u *terminalUnmanaged) bool {
		return u.Engine == "claude" && u.Session != nil && u.State == "done"
	})
	realInfo, err := e.s.PTY.Get(realTerm.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Present that live foreground CLI as adopted external herdr-core terminals
	// (External: true, WS: "", Context: "") and capture startReviewer's PTY create spec.
	extTerms := map[string]ptyd.Info{
		"hc-w1": {
			ID:       "hc-w1",
			External: true,
			WS:       "",
			Context:  "",
			CWD:      dir1,
			CwdNow:   dir1,
			Alive:    true,
			PID:      realInfo.PID,
			Cols:     120,
			Rows:     40,
		},
		"hc-out": {
			ID:       "hc-out",
			External: true,
			WS:       "",
			Context:  "",
			CWD:      outside,
			CwdNow:   outside,
			Alive:    true,
			PID:      realInfo.PID,
			Cols:     120,
			Rows:     40,
		},
	}

	origPTY := e.s.PTY
	t.Cleanup(func() { e.s.PTY = origPTY })

	var createMu sync.Mutex
	var capturedCreate ptyd.CreateSpec
	var createdCount int
	e.s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
		switch req.Op {
		case "get":
			if info, ok := extTerms[req.ID]; ok {
				return ptyd.Response{OK: true, Terminal: &info}
			}
			return ptyd.Response{Error: "terminal not found"}
		case "create":
			createMu.Lock()
			if req.Spec != nil {
				capturedCreate = *req.Spec
			}
			createdCount++
			createMu.Unlock()
			return ptyd.Response{OK: true, Terminal: &ptyd.Info{
				ID:      "reviewer-term",
				WS:      req.Spec.WS,
				Context: req.Spec.Context,
				CWD:     req.Spec.CWD,
				Alive:   true,
				Agent:   req.Spec.Agent,
			}}
		case "attach":
			return ptyd.Response{Error: "attach unsupported in fake pty"}
		default:
			return ptyd.Response{OK: true}
		}
	})

	authorSide, err := e.s.debateAuthor(ws1.ID, debateAuthorRef{Terminal: "hc-w1"}, 0)
	if err != nil {
		t.Fatalf("debateAuthor(ws1, hc-w1) failed: %v", err)
	}
	if authorSide.Terminal != "hc-w1" || authorSide.Engine != "claude" {
		t.Fatalf("unexpected authorSide: %+v", authorSide)
	}
	if _, err := e.s.debateAuthor(ws1Tie.ID, debateAuthorRef{Terminal: "hc-w1"}, 0); err != nil {
		t.Fatalf("debateAuthor(ws1Tie, hc-w1) failed: %v", err)
	}
	if _, err := e.s.debateAuthor(ws2.ID, debateAuthorRef{Terminal: "hc-w1"}, 0); err == nil || !errors.Is(err, errInvalid) {
		t.Fatalf("debateAuthor(ws2, hc-w1) = %v, want errInvalid", err)
	}
	if _, err := e.s.debateAuthor(ws1.ID, debateAuthorRef{Terminal: "hc-out"}, 0); err == nil || !errors.Is(err, errInvalid) {
		t.Fatalf("debateAuthor(ws1, hc-out) = %v, want errInvalid", err)
	}

	// Verify startReviewer resolves info.Context ("root:"+dir1) for the external author terminal.
	d := debate.Debate{
		WS:       ws1.ID,
		Author:   authorSide,
		Reviewer: debate.Side{Profile: "Fake CC"},
	}
	revSide, err := e.s.startReviewer(context.Background(), d)
	if err != nil {
		t.Fatalf("startReviewer failed: %v", err)
	}
	if revSide.Terminal != "reviewer-term" || revSide.Run == "" {
		t.Fatalf("unexpected reviewer side: %+v", revSide)
	}
	wantCtx := "root:" + dir1
	createMu.Lock()
	gotCtx, gotCount := capturedCreate.Context, createdCount
	createMu.Unlock()
	if gotCount != 1 || gotCtx != wantCtx {
		t.Fatalf("startReviewer PTY create count=%d context=%q, want 1 / %q", gotCount, gotCtx, wantCtx)
	}
}

func TestExternalTerminalCallerWorkspaceScreenshotReportsApprovalsAndTerminalWS(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	dir1 := filepath.Join(root, "ws1")
	dir2 := filepath.Join(root, "ws2")
	outside := filepath.Join(root, "outside")
	for _, d := range []string{dir1, dir2, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	wsFile := filepath.Join(root, "workspaces.json")
	wsStore := workspace.OpenAt(wsFile)
	ws1, err := workspacetest.Create(wsStore, "ws1", []workspace.Root{{Path: dir1, Name: "ws1", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	ws1Tie, err := wsStore.Create("ws1-tie", ws1.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	ws2, err := workspacetest.Create(wsStore, "ws2", []workspace.Root{{Path: dir2, Name: "ws2", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}

	for _, run := range []struct{ id, ws string }{
		{"run-ws1", ws1.ID},
		{"run-ws1-tie", ws1Tie.ID},
		{"run-ws2", ws2.ID},
	} {
		if err := store.Create(model.Manifest{Version: 1, ID: run.id, Created: time.Now(), WorkspaceID: run.ws}); err != nil {
			t.Fatal(err)
		}
	}

	ms := providers.ManualSession{
		Engine:       "claude",
		ID:           "ext-approval-sess",
		PID:          os.Getpid(),
		ProcessStart: providers.ProcessStart(os.Getpid()),
		Transcript:   filepath.Join(t.TempDir(), "ext.jsonl"),
	}
	write(t, ms.Transcript, `{"type":"user","sessionId":"ext-approval-sess"}`+"\n")
	origin := ms.Identity()

	origFG, origBind := chatForegroundProcesses, unmanagedBindManualSession
	t.Cleanup(func() {
		chatForegroundProcesses, unmanagedBindManualSession = origFG, origBind
	})
	chatForegroundProcesses = func(int) []providers.ForegroundProcess {
		return []providers.ForegroundProcess{{Name: "claude", PID: ms.PID, Start: ms.ProcessStart}}
	}
	unmanagedBindManualSession = func(*Server, context.Context, string, []providers.ForegroundProcess, string) (providers.ManualSession, bool, bool) {
		return ms, true, false
	}

	terms := map[string]ptyd.Info{
		"hc-w1":  {ID: "hc-w1", External: true, WS: "", CWD: dir1, CwdNow: dir1, Alive: true, PID: os.Getpid()},
		"hc-out": {ID: "hc-out", External: true, WS: "", CWD: outside, CwdNow: outside, Alive: true, PID: os.Getpid()},
	}
	s := &Server{
		ctx: context.Background(),
		WS:  wsStore,
		PTY: fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			if req.Op == "get" {
				if info, ok := terms[req.ID]; ok {
					return ptyd.Response{OK: true, Terminal: &info}
				}
				return ptyd.Response{Error: "terminal not found"}
			}
			return ptyd.Response{OK: true}
		}),
	}
	s.agents = newAgentHub(s)
	s.wakes = &terminalWakes{s: s, path: filepath.Join(t.TempDir(), "terminal-wakes.json")}

	ctx := context.Background()

	// 1. CallerWorkspace
	t.Run("CallerWorkspace", func(t *testing.T) {
		if got, err := s.CallerWorkspace(ctx, control.Caller{Terminal: "hc-w1"}, ""); err != nil || got != ws1.ID {
			t.Fatalf("explicit empty: got (%q, %v), want (%q, nil)", got, err, ws1.ID)
		}
		if got, err := s.CallerWorkspace(ctx, control.Caller{Terminal: "hc-w1"}, ws1.ID); err != nil || got != ws1.ID {
			t.Fatalf("explicit ws1: got (%q, %v), want (%q, nil)", got, err, ws1.ID)
		}
		if got, err := s.CallerWorkspace(ctx, control.Caller{Terminal: "hc-w1"}, ws1Tie.ID); err != nil || got != ws1Tie.ID {
			t.Fatalf("explicit ws1Tie: got (%q, %v), want (%q, nil)", got, err, ws1Tie.ID)
		}
		if got, err := s.CallerWorkspace(ctx, control.Caller{Run: "run-ws1-tie", Terminal: "hc-w1"}, ""); err != nil || got != ws1Tie.ID {
			t.Fatalf("run-bound ws1Tie: got (%q, %v), want (%q, nil)", got, err, ws1Tie.ID)
		}
		if got, err := s.CallerWorkspace(ctx, control.Caller{Terminal: "hc-w1"}, ws2.ID); err == nil {
			t.Fatalf("explicit mismatched ws2 succeeded with %q", got)
		}
		if got, err := s.CallerWorkspace(ctx, control.Caller{Terminal: "hc-out"}, ""); err == nil || !strings.Contains(err.Error(), "caller 没有 workspace 绑定") {
			t.Fatalf("outside empty: got (%q, %v)", got, err)
		}
		if got, err := s.CallerWorkspace(ctx, control.Caller{Terminal: "hc-out"}, ws1.ID); err == nil || !strings.Contains(err.Error(), "caller 没有 workspace 绑定") {
			t.Fatalf("outside explicit ws1: got (%q, %v)", got, err)
		}
	})

	// 2. resolveScreenshotSaveTarget
	t.Run("resolveScreenshotSaveTarget", func(t *testing.T) {
		shotIn1 := filepath.Join(dir1, "shot.png")
		shotIn2 := filepath.Join(dir2, "shot.png")
		if _, err := s.resolveScreenshotSaveTarget(ctx, browser.Caller{WS: ws1.ID, Terminal: "hc-w1"}, shotIn1); err != nil {
			t.Fatalf("ws1 + hc-w1: %v", err)
		}
		if _, err := s.resolveScreenshotSaveTarget(ctx, browser.Caller{WS: ws1Tie.ID, Terminal: "hc-w1"}, shotIn1); err != nil {
			t.Fatalf("ws1Tie + hc-w1: %v", err)
		}
		for _, tc := range []struct {
			name, wsID, termID, savePath string
		}{
			{"ws2-hc-w1", ws2.ID, "hc-w1", shotIn2},
			{"ws1-hc-out", ws1.ID, "hc-out", shotIn1},
		} {
			_, err := s.resolveScreenshotSaveTarget(ctx, browser.Caller{WS: tc.wsID, Terminal: tc.termID}, tc.savePath)
			var fault *browser.Fault
			if !errors.As(err, &fault) || fault.Status != http.StatusForbidden {
				t.Fatalf("%s: err = %v, want 403 *browser.Fault", tc.name, err)
			}
		}
	})

	// 3. reportCallerWorkspace and TerminalWorkspace (verifying read-only / zero migrations / zero warnings)
	t.Run("reportCallerWorkspace-and-TerminalWorkspace-readonly", func(t *testing.T) {
		rawBefore, err := os.ReadFile(wsFile)
		if err != nil {
			t.Fatal(err)
		}
		warningsBefore := statefile.Warnings()

		if got, err := s.reportCallerWorkspace("", "hc-w1", ""); err != nil || got != ws1.ID {
			t.Fatalf("reportCallerWorkspace(hc-w1) = (%q, %v), want (%q, nil)", got, err, ws1.ID)
		}
		if got, err := s.reportCallerWorkspace("run-ws1", "hc-w1", ""); err != nil || got != ws1.ID {
			t.Fatalf("reportCallerWorkspace(run-ws1, hc-w1) = (%q, %v), want (%q, nil)", got, err, ws1.ID)
		}
		if got, err := s.reportCallerWorkspace("run-ws1-tie", "hc-w1", ""); err != nil || got != ws1Tie.ID {
			t.Fatalf("reportCallerWorkspace(run-ws1-tie, hc-w1) = (%q, %v), want (%q, nil)", got, err, ws1Tie.ID)
		}
		if got, err := s.reportCallerWorkspace("run-ws2", "hc-w1", ""); err == nil {
			t.Fatalf("reportCallerWorkspace(run-ws2, hc-w1) succeeded with %q", got)
		}
		if got, err := s.reportCallerWorkspace("", "hc-out", ""); err == nil {
			t.Fatalf("reportCallerWorkspace(hc-out) succeeded with %q", got)
		}

		if got, err := s.TerminalWorkspace("hc-w1"); err != nil || got != ws1.ID {
			t.Fatalf("TerminalWorkspace(hc-w1) = (%q, %v), want (%q, nil)", got, err, ws1.ID)
		}
		if got, err := s.TerminalWorkspace("hc-out"); err != nil || got != "" {
			t.Fatalf("TerminalWorkspace(hc-out) = (%q, %v), want (\"\", nil)", got, err)
		}
		if _, err := s.TerminalWorkspace("missing"); !ptyd.NotFound(err) {
			t.Fatalf("TerminalWorkspace(missing) err = %v, want NotFound", err)
		}
		if _, err := (*Server)(nil).TerminalWorkspace("hc-w1"); err == nil {
			t.Fatal("nil Server TerminalWorkspace unexpectedly succeeded")
		}
		if _, err := (&Server{}).TerminalWorkspace("hc-w1"); err == nil {
			t.Fatal("nil PTY TerminalWorkspace unexpectedly succeeded")
		}

		rawAfter, err := os.ReadFile(wsFile)
		if err != nil {
			t.Fatal(err)
		}
		backups, _ := filepath.Glob(wsFile + ".pre-*")
		if !bytes.Equal(rawBefore, rawAfter) || len(backups) != 0 {
			t.Fatalf("read-only external terminal workspace resolution modified %s or created backups %v", wsFile, backups)
		}
		if !reflect.DeepEqual(warningsBefore, statefile.Warnings()) {
			t.Fatalf("read-only external terminal workspace resolution emitted statefile warnings: before=%v after=%v", warningsBefore, statefile.Warnings())
		}
	})

	// 4. approvalOriginCurrent (both canReadApproval and approvalFeedback)
	t.Run("approvalOriginCurrent", func(t *testing.T) {
		itemWS1 := &agentApproval{ID: "ap-ws1", Workspace: ws1.ID, Terminal: "hc-w1", Origin: origin, Status: approvalRejected, Summary: "ext approval ws1"}
		itemWS1Tie := &agentApproval{ID: "ap-tie", Workspace: ws1Tie.ID, Terminal: "hc-w1", Origin: origin, Status: approvalRejected, Summary: "ext approval tie"}
		itemWS2 := &agentApproval{ID: "ap-ws2", Workspace: ws2.ID, Terminal: "hc-w1", Origin: origin, Status: approvalRejected, Summary: "ext approval ws2"}
		itemOut := &agentApproval{ID: "ap-out", Workspace: ws1.ID, Terminal: "hc-out", Origin: origin, Status: approvalRejected, Summary: "ext approval out"}

		s.approvals = &agentApprovals{
			server: s,
			path:   filepath.Join(t.TempDir(), "agent-approvals.json"),
			now:    time.Now,
			items:  []*agentApproval{itemWS1, itemWS1Tie, itemWS2, itemOut},
		}
		s.approvals.rebuildIndexesLocked()

		if !s.canReadApproval(ctx, cliCaller{Agent: true, Workspace: ws1.ID, Terminal: "hc-w1"}, *itemWS1) {
			t.Fatal("canReadApproval rejected valid external terminal in ws1")
		}
		if !s.canReadApproval(ctx, cliCaller{Agent: true, Workspace: ws1Tie.ID, Terminal: "hc-w1"}, *itemWS1Tie) {
			t.Fatal("canReadApproval rejected valid external terminal in equal-depth ws1Tie")
		}
		if s.canReadApproval(ctx, cliCaller{Agent: true, Workspace: ws2.ID, Terminal: "hc-w1"}, *itemWS2) {
			t.Fatal("canReadApproval accepted external terminal in mismatched ws2")
		}
		if s.canReadApproval(ctx, cliCaller{Agent: true, Workspace: ws1.ID, Terminal: "hc-out"}, *itemOut) {
			t.Fatal("canReadApproval accepted external terminal outside all workspaces")
		}

		// approvalFeedback queues feedback for hc-w1 in ws1 and stops feedback for mismatched ws2 / hc-out.
		s.approvalFeedback(*itemWS1)
		if itemWS1.FeedbackError != "" {
			t.Fatalf("approvalFeedback rejected hc-w1 in ws1: %q", itemWS1.FeedbackError)
		}
		if wakes := s.wakes.listAt("hc-w1", deliveryDestination{}); len(wakes) != 1 {
			t.Fatalf("approvalFeedback queued %d wakes for hc-w1, want 1", len(wakes))
		}

		s.approvalFeedback(*itemWS2)
		if itemWS2.FeedbackError == "" {
			t.Fatal("approvalFeedback did not reject mismatched ws2")
		}
		s.approvalFeedback(*itemOut)
		if itemOut.FeedbackError == "" {
			t.Fatal("approvalFeedback did not reject outside terminal hc-out")
		}
	})
}
