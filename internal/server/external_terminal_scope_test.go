package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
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
	"loom/internal/argocli"
	"loom/internal/artifact"
	"loom/internal/browser"
	"loom/internal/control"
	"loom/internal/debate"
	"loom/internal/events"
	"loom/internal/ptyd"
	"loom/internal/statefile"
	"loom/internal/uibus"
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
		if got, err := s.TerminalWorkspaceFor("hc-w1", ws1Tie.ID); err != nil || got != ws1Tie.ID {
			t.Fatalf("TerminalWorkspaceFor(hc-w1, ws1Tie) = (%q, %v), want (%q, nil)", got, err, ws1Tie.ID)
		}
		if got, err := s.TerminalWorkspaceFor("hc-w1", ws2.ID); err != nil || got != ws1.ID {
			t.Fatalf("TerminalWorkspaceFor(hc-w1, ws2) = (%q, %v), want (%q, nil)", got, err, ws1.ID)
		}
		if got, err := s.TerminalWorkspace("hc-out"); err != nil || got != "" {
			t.Fatalf("TerminalWorkspace(hc-out) = (%q, %v), want (\"\", nil)", got, err)
		}
		if got, err := s.TerminalWorkspaceFor("hc-out", ws1Tie.ID); err != nil || got != "" {
			t.Fatalf("TerminalWorkspaceFor(hc-out, ws1Tie) = (%q, %v), want (\"\", nil)", got, err)
		}
		if _, err := s.TerminalWorkspace("missing"); !ptyd.NotFound(err) {
			t.Fatalf("TerminalWorkspace(missing) err = %v, want NotFound", err)
		}
		if _, err := s.TerminalWorkspaceFor("missing", ws1Tie.ID); !ptyd.NotFound(err) {
			t.Fatalf("TerminalWorkspaceFor(missing, ws1Tie) err = %v, want NotFound", err)
		}
		if _, err := (*Server)(nil).TerminalWorkspace("hc-w1"); err == nil {
			t.Fatal("nil Server TerminalWorkspace unexpectedly succeeded")
		}
		if _, err := (*Server)(nil).TerminalWorkspaceFor("hc-w1", ws1Tie.ID); err == nil {
			t.Fatal("nil Server TerminalWorkspaceFor unexpectedly succeeded")
		}
		if _, err := (&Server{}).TerminalWorkspace("hc-w1"); err == nil {
			t.Fatal("nil PTY TerminalWorkspace unexpectedly succeeded")
		}
		if _, err := (&Server{}).TerminalWorkspaceFor("hc-w1", ws1Tie.ID); err == nil {
			t.Fatal("nil PTY TerminalWorkspaceFor unexpectedly succeeded")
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

type fakePageSink struct {
	ch chan uibus.Event
}

func (f fakePageSink) Send(payload []byte) bool {
	var ev uibus.Event
	if json.Unmarshal(payload, &ev) == nil && ev.Op != "" {
		f.ch <- ev
	}
	return true
}

func (fakePageSink) End(string, string) {}

// TestExternalTerminalSharedProjectSearchCLIApiAndUIBus verifies that shared-
// Project non-first workspaces break equal-depth external herdr-core terminal
// ties consistently across searchWorkspaces, cliTargetWorkspace/dispatchCLIRequest,
// and uibus terminal actions + diagnostics without weakening cross-project or
// deeper-root isolation.
func TestExternalTerminalSharedProjectSearchCLIApiAndUIBus(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	dirShared := filepath.Join(root, "repo")
	dirDeep := filepath.Join(dirShared, "sub")
	dirOther := filepath.Join(root, "other")
	dirOut := filepath.Join(root, "outside")
	for _, d := range []string{dirShared, dirDeep, dirOther, dirOut} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	wsStore := workspace.OpenAt(filepath.Join(root, "workspaces.json"))
	ws1, err := workspacetest.Create(wsStore, "ws1", []workspace.Root{{Path: dirShared, Name: "repo", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	ws2, err := wsStore.Create("ws2", ws1.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	wsDeep, err := workspacetest.Create(wsStore, "ws-deep", []workspace.Root{{Path: dirDeep, Name: "sub", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	wsOther, err := workspacetest.Create(wsStore, "ws-other", []workspace.Root{{Path: dirOther, Name: "other", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}

	for _, run := range []struct{ id, ws, cwd string }{
		{"run-ws1", ws1.ID, dirShared},
		{"run-ws2", ws2.ID, dirShared},
		{"run-other", wsOther.ID, dirOther},
	} {
		if err := store.Create(model.Manifest{
			Version: 1, ID: run.id, Created: time.Now(), WorkspaceID: run.ws, CWD: run.cwd,
			Profile: model.Profile{Name: "CC", Engine: "claude"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	terms := map[string]ptyd.Info{
		"hc-shared": {ID: "hc-shared", External: true, WS: "", CWD: dirShared, CwdNow: dirShared, Alive: true, Title: "shared"},
		"hc-deep":   {ID: "hc-deep", External: true, WS: "", CWD: dirDeep, CwdNow: dirDeep, Alive: true, Title: "deep"},
		"hc-other":  {ID: "hc-other", External: true, WS: "", CWD: dirOther, CwdNow: dirOther, Alive: true, Title: "other"},
		"hc-out":    {ID: "hc-out", External: true, WS: "", CWD: dirOut, CwdNow: dirOut, Alive: true, Title: "out"},
		"t-ws2":     {ID: "t-ws2", External: false, WS: ws2.ID, CWD: dirShared, CwdNow: dirShared, Alive: true, Title: "plain-ws2"},
		"t-other":   {ID: "t-other", External: false, WS: wsOther.ID, CWD: dirOther, CwdNow: dirOther, Alive: true, Title: "plain-other"},
	}
	termOrder := []string{"hc-shared", "hc-deep", "hc-other", "hc-out", "t-ws2", "t-other"}

	s := &Server{
		WS:    wsStore,
		Token: testToken,
		PTY: fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			switch req.Op {
			case "list":
				list := make([]ptyd.Info, 0, len(termOrder))
				for _, id := range termOrder {
					list = append(list, terms[id])
				}
				return ptyd.Response{OK: true, Terminals: list}
			case "get":
				info, ok := terms[req.ID]
				if !ok {
					return ptyd.Response{Error: "terminal not found"}
				}
				return ptyd.Response{OK: true, Terminal: &info}
			case "search":
				include := make(map[string]bool, len(req.IncludeIDs))
				for _, id := range req.IncludeIDs {
					include[id] = true
				}
				var hits []ptyd.SearchTerminal
				for _, id := range termOrder {
					info := terms[id]
					if req.ID != "" && info.ID != req.ID {
						continue
					}
					owned := info.WS == req.WS
					inferred := info.External && info.WS == "" && include[info.ID]
					if !owned && !inferred {
						continue
					}
					hits = append(hits, ptyd.SearchTerminal{
						ID: info.ID, WS: info.WS, Title: info.Title, Alive: info.Alive,
						Matches: []ptyd.SearchMatch{{Line: 1, Text: "needle in " + info.ID}},
					})
				}
				return ptyd.Response{OK: true, Search: hits, TerminalsMatched: len(hits)}
			case "write", "rename":
				if _, ok := terms[req.ID]; !ok {
					return ptyd.Response{Error: "terminal not found"}
				}
				return ptyd.Response{OK: true}
			default:
				return ptyd.Response{OK: true}
			}
		}),
	}

	// 1. searchWorkspaces & GET /api/terminals/search
	t.Run("searchWorkspaces", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/terminals/search", s.searchTerminals)

		search := func(query string) ptyd.SearchResult {
			t.Helper()
			r := httptest.NewRequest(http.MethodGet, "/api/terminals/search?"+query, nil)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("GET /api/terminals/search?%s = %d %s", query, w.Code, w.Body)
			}
			var res ptyd.SearchResult
			if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
				t.Fatal(err)
			}
			return res
		}

		// Non-first workspace ws2 finds hc-shared (and its own t-ws2), never hc-deep/hc-other/hc-out.
		gotWS2 := search("ws=" + ws2.ID + "&q=needle")
		foundByID := map[string]string{}
		for _, term := range gotWS2.Terminals {
			foundByID[term.ID] = term.WS
		}
		if foundByID["hc-shared"] != ws2.ID {
			t.Fatalf("ws2 search missed hc-shared: %+v", gotWS2.Terminals)
		}
		for _, forbidden := range []string{"hc-deep", "hc-other", "hc-out"} {
			if _, leaked := foundByID[forbidden]; leaked {
				t.Fatalf("ws2 search leaked %s: %+v", forbidden, gotWS2.Terminals)
			}
		}

		// Single-terminal expand search on hc-shared from ws2 finds hc-shared.
		gotSingle := search("ws=" + ws2.ID + "&id=hc-shared&q=needle")
		if len(gotSingle.Terminals) != 1 || gotSingle.Terminals[0].ID != "hc-shared" || gotSingle.Terminals[0].WS != ws2.ID {
			t.Fatalf("ws2 single-terminal search = %+v, want [hc-shared in ws2]", gotSingle.Terminals)
		}

		// scope=all started from ws2 attributes hc-shared once to ws2 (never duplicated to ws1).
		gotAll := search("ws=" + ws2.ID + "&scope=all&q=needle")
		sharedCount := 0
		allWS := map[string]string{}
		for _, term := range gotAll.Terminals {
			if term.ID == "hc-shared" {
				sharedCount++
			}
			allWS[term.ID] = term.WS
		}
		if sharedCount != 1 || allWS["hc-shared"] != ws2.ID || allWS["hc-deep"] != wsDeep.ID || allWS["hc-other"] != wsOther.ID {
			t.Fatalf("scope=all from ws2 = %+v (sharedCount=%d)", gotAll.Terminals, sharedCount)
		}
		if _, leaked := allWS["hc-out"]; leaked {
			t.Fatalf("scope=all leaked hc-out: %+v", gotAll.Terminals)
		}

		// Unrelated project wsOther never gets hc-shared.
		gotOther := search("ws=" + wsOther.ID + "&q=needle")
		for _, term := range gotOther.Terminals {
			if term.ID == "hc-shared" {
				t.Fatalf("wsOther search leaked hc-shared: %+v", gotOther.Terminals)
			}
		}

		// Subset ids omitting ws1 still resolves hc-shared to ws2.
		gotSubset, err := s.searchWorkspaces(context.Background(), []string{wsOther.ID, ws2.ID}, ptyd.SearchOptions{Query: "needle"})
		if err != nil {
			t.Fatal(err)
		}
		subsetWS := map[string]string{}
		for _, term := range gotSubset.Terminals {
			subsetWS[term.ID] = term.WS
		}
		if subsetWS["hc-shared"] != ws2.ID || subsetWS["hc-other"] != wsOther.ID {
			t.Fatalf("subset searchWorkspaces = %+v, want hc-shared->ws2 and hc-other->wsOther", gotSubset.Terminals)
		}
	})

	// 2. cliTargetWorkspace & dispatchCLIRequest WriteOwnWS routes
	t.Run("cliTargetWorkspace-and-dispatchCLIRequest", func(t *testing.T) {
		okHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		})
		dispatch := func(caller cliCaller, method, path, pattern string, body any) argocli.Response {
			t.Helper()
			var raw json.RawMessage
			if body != nil {
				b, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				raw = b
			}
			r := httptest.NewRequest(method, "http://127.0.0.1"+path, bytes.NewReader(raw))
			r.Header.Set("Authorization", "Bearer "+testToken)
			r.Header.Set("Content-Type", "application/json")
			resp, err := s.dispatchCLIRequest(r, argocli.Request{Method: method, Path: path, Body: raw}, okHandler, argocli.Route{Pattern: pattern, Capability: argocli.WriteOwnWS}, caller)
			if err != nil {
				t.Fatalf("dispatchCLIRequest(%s %s): %v", method, path, err)
			}
			return resp
		}

		agentWS2 := cliCaller{Agent: true, Run: "run-ws2", Workspace: ws2.ID}
		agentOther := cliCaller{Agent: true, Run: "run-other", Workspace: wsOther.ID}

		// All four WriteOwnWS terminal routes succeed for ws2 Agent against hc-shared.
		for _, tc := range []struct {
			method, path, pattern string
			body                  any
		}{
			{http.MethodPost, "/api/terminals/hc-shared/input", "POST /api/terminals/{id}/input", map[string]string{"data": "hi\n"}},
			{http.MethodPut, "/api/terminals/hc-shared", "PUT /api/terminals/{id}", map[string]string{"title": "renamed"}},
			{http.MethodPost, "/api/terminals/hc-shared/interrupt", "POST /api/terminals/{id}/interrupt", map[string]any{}},
			{http.MethodPost, "/api/terminals/hc-shared/compact", "POST /api/terminals/{id}/compact", map[string]any{}},
		} {
			resp := dispatch(agentWS2, tc.method, tc.path, tc.pattern, tc.body)
			if resp.Status != http.StatusOK {
				t.Fatalf("ws2 Agent %s %s = %d %s, want 200", tc.method, tc.path, resp.Status, resp.Body)
			}
		}

		// Conflicting explicit ?ws=ws1 or body.ws=ws1 is rejected even for ws2 Agent.
		if resp := dispatch(agentWS2, http.MethodPost, "/api/terminals/hc-shared/input?ws="+ws1.ID, "POST /api/terminals/{id}/input", map[string]string{"data": "hi\n"}); resp.Status != http.StatusForbidden {
			t.Fatalf("conflicting query ws accepted: %d %s", resp.Status, resp.Body)
		}
		if resp := dispatch(agentWS2, http.MethodPost, "/api/terminals/hc-shared/input", "POST /api/terminals/{id}/input", map[string]string{"ws": ws1.ID, "data": "hi\n"}); resp.Status != http.StatusForbidden {
			t.Fatalf("conflicting body ws accepted: %d %s", resp.Status, resp.Body)
		}

		// Cross-project Agent (wsOther) targeting hc-shared is rejected with 403.
		if resp := dispatch(agentOther, http.MethodPost, "/api/terminals/hc-shared/input", "POST /api/terminals/{id}/input", map[string]string{"data": "hi\n"}); resp.Status != http.StatusForbidden {
			t.Fatalf("wsOther Agent targeting hc-shared accepted: %d %s", resp.Status, resp.Body)
		}

		// Deeper-root external terminal hc-deep is rejected for ws2 Agent.
		if resp := dispatch(agentWS2, http.MethodPost, "/api/terminals/hc-deep/input", "POST /api/terminals/{id}/input", map[string]string{"data": "hi\n"}); resp.Status != http.StatusForbidden {
			t.Fatalf("ws2 Agent targeting hc-deep accepted: %d %s", resp.Status, resp.Body)
		}

		// Outside external terminal hc-out is rejected for ws2 Agent.
		if resp := dispatch(agentWS2, http.MethodPost, "/api/terminals/hc-out/input", "POST /api/terminals/{id}/input", map[string]string{"data": "hi\n"}); resp.Status != http.StatusForbidden {
			t.Fatalf("ws2 Agent targeting hc-out accepted: %d %s", resp.Status, resp.Body)
		}

		// Direct cliTargetWorkspace with empty preferredWS accepts unambiguous explicit ?ws=ws2
		// for hc-shared and rejects cross-project ?ws=wsOther.
		rOK := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/terminals/hc-shared/input?ws="+ws2.ID, nil)
		rOK.SetPathValue("id", "hc-shared")
		if got, err := s.cliTargetWorkspace(rOK, nil, ""); err != nil || got != ws2.ID {
			t.Fatalf("cliTargetWorkspace(hc-shared, ?ws=ws2) = (%q, %v), want (%q, nil)", got, err, ws2.ID)
		}
		rBad := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/terminals/hc-shared/input?ws="+wsOther.ID, nil)
		rBad.SetPathValue("id", "hc-shared")
		if got, err := s.cliTargetWorkspace(rBad, nil, ""); err == nil {
			t.Fatalf("cliTargetWorkspace(hc-shared, ?ws=wsOther) unexpectedly succeeded with %q", got)
		}
	})

	// 3. uibus terminal actions + diagnostics wired to Server.TerminalWorkspaceFor
	t.Run("uibus-terminal-ops-and-diagnostics", func(t *testing.T) {
		bus := uibus.New(wsStore)
		bus.Timeout = 2 * time.Second
		bus.TerminalWS = s.TerminalWorkspace
		bus.TerminalWSFor = s.TerminalWorkspaceFor
		busMux := http.NewServeMux()
		bus.Register(busMux)

		evCh := make(chan uibus.Event, 16)
		sub, err := bus.Open(events.Request{WS: ws2.ID}, fakePageSink{ch: evCh})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sub.Close)
		// Mark page present so diagnostics routes to it.
		if in, ok := sub.(interface{ Inbound(json.RawMessage) }); ok {
			in.Inbound(json.RawMessage(`{"type":"present"}`))
		}

		postAck := func(ack uibus.Ack) {
			b, _ := json.Marshal(ack)
			req := httptest.NewRequest(http.MethodPost, "/api/ui/ack", bytes.NewReader(b))
			req.Header.Set("Content-Type", "application/json")
			busMux.ServeHTTP(httptest.NewRecorder(), req)
		}

		// Background ack responder for ws2 page events.
		done := make(chan struct{})
		t.Cleanup(func() { close(done) })
		ackEvs := make(chan uibus.Event, 16)
		go func() {
			for {
				select {
				case <-done:
					return
				case ev := <-evCh:
					ackEvs <- ev
					if ev.Op == "terminal.diagnostics" {
						payload, _ := json.Marshal(map[string]any{
							"schemaVersion": 1, "source": "page-localStorage+xterm-public-api", "hostID": "self",
							"ws": ev.WS, "id": ev.TargetTerminal, "moduleVersion": "0123456789abcdef01234567",
							"savedScrollback": 10000, "savedReason": "", "settingsScrollback": 10000,
							"scrollback": 5000, "rows": 24, "normal": map[string]int{"baseY": 0, "length": 24},
							"activeBuffer": "normal", "opened": true, "released": false, "unavailableReason": "",
						})
						postAck(uibus.Ack{ID: ev.ID, OK: true, Result: payload})
					} else {
						postAck(uibus.Ack{ID: ev.ID, OK: true})
					}
				}
			}
		}()

		ctrl := control.NewServer()
		bus.RegisterControl(ctrl)
		sock, err := control.SocketPath()
		if err != nil {
			t.Fatal(err)
		}
		if err := ctrl.Listen(sock); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ctrl.Close() })

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		// Focus, set-title, and split from ws2 (plain terminal and managed run) route to ws2.
		t.Setenv("LOOM_RUN_ID", "")
		t.Setenv("LOOM_TERMINAL_ID", "t-ws2")
		for _, tc := range []struct {
			method string
			params uibus.TerminalEditParams
		}{
			{"ui.terminal.focus", uibus.TerminalEditParams{ID: "hc-shared"}},
			{"ui.terminal.set-title", uibus.TerminalEditParams{ID: "hc-shared", Title: "ws2-title"}},
			{"ui.terminal.split", uibus.TerminalEditParams{ID: "hc-shared", Direction: "right"}},
		} {
			var res uibus.Result
			if err := control.Call(ctx, tc.method, tc.params, &res); err != nil {
				t.Fatalf("ws2 plain terminal %s(hc-shared): %v", tc.method, err)
			}
			ev := <-ackEvs
			if ev.WS != ws2.ID || ev.TargetTerminal != "hc-shared" {
				t.Fatalf("%s event = %+v, want WS=%s TargetTerminal=hc-shared", tc.method, ev, ws2.ID)
			}
		}

		// Approved SplitTerminal replay from ws2 run routes to ws2.
		if _, err := bus.SplitTerminal(ctx, control.Caller{Run: "run-ws2"}, ws2.ID, "hc-shared", "down"); err != nil {
			t.Fatalf("bus.SplitTerminal(run-ws2, hc-shared): %v", err)
		}
		if ev := <-ackEvs; ev.WS != ws2.ID || ev.TargetTerminal != "hc-shared" || ev.Direction != "down" {
			t.Fatalf("SplitTerminal event = %+v, want WS=%s TargetTerminal=hc-shared Direction=down", ev, ws2.ID)
		}

		// ui.terminal.diagnostics from ws2 plain terminal and from ws2 run inside hc-shared itself.
		for _, caller := range []struct{ name, run, term string }{
			{"ws2-plain-terminal", "", "t-ws2"},
			{"ws2-run-in-hc-shared", "run-ws2", "hc-shared"},
		} {
			t.Setenv("LOOM_RUN_ID", caller.run)
			t.Setenv("LOOM_TERMINAL_ID", caller.term)
			var diag uibus.TerminalDiagnostics
			if err := control.Call(ctx, "ui.terminal.diagnostics", map[string]string{"id": "hc-shared"}, &diag); err != nil {
				t.Fatalf("%s diagnostics(hc-shared): %v", caller.name, err)
			}
			if diag.Status != "known" || diag.WS != ws2.ID || diag.ID != "hc-shared" {
				t.Fatalf("%s diagnostics = %+v, want known in ws2", caller.name, diag)
			}
			if ev := <-ackEvs; ev.WS != ws2.ID || ev.TargetTerminal != "hc-shared" {
				t.Fatalf("%s diagnostics event = %+v", caller.name, ev)
			}
		}

		// Cross-project wsOther caller is rejected on focus, set-title, split, and diagnostics.
		t.Setenv("LOOM_RUN_ID", "run-other")
		t.Setenv("LOOM_TERMINAL_ID", "t-other")
		for _, method := range []string{"ui.terminal.focus", "ui.terminal.set-title", "ui.terminal.split"} {
			var res uibus.Result
			if err := control.Call(ctx, method, uibus.TerminalEditParams{ID: "hc-shared", Direction: "right", Title: "nope"}, &res); err == nil {
				t.Fatalf("wsOther %s(hc-shared) unexpectedly succeeded", method)
			}
		}
		var diag uibus.TerminalDiagnostics
		if err := control.Call(ctx, "ui.terminal.diagnostics", map[string]string{"id": "hc-shared"}, &diag); err == nil {
			t.Fatalf("wsOther diagnostics(hc-shared) unexpectedly succeeded: %+v", diag)
		}

		// Deeper-root hc-deep is rejected for ws2 caller on focus and diagnostics.
		t.Setenv("LOOM_RUN_ID", "run-ws2")
		t.Setenv("LOOM_TERMINAL_ID", "t-ws2")
		var res uibus.Result
		if err := control.Call(ctx, "ui.terminal.focus", uibus.TerminalEditParams{ID: "hc-deep"}, &res); err == nil {
			t.Fatal("ws2 focus(hc-deep) unexpectedly succeeded")
		}
		if err := control.Call(ctx, "ui.terminal.diagnostics", map[string]string{"id": "hc-deep"}, &diag); err == nil {
			t.Fatalf("ws2 diagnostics(hc-deep) unexpectedly succeeded: %+v", diag)
		}
	})

	// 4. GET /api/terminals/{id}?ws=... and POST /api/terminals splitDirection preserve non-first workspace
	t.Run("getTerminal-and-split-preserve-non-first-workspace", func(t *testing.T) {
		bus := uibus.New(wsStore)
		bus.Timeout = 2 * time.Second
		bus.TerminalWS = s.TerminalWorkspace
		bus.TerminalWSFor = s.TerminalWorkspaceFor
		s.TerminalSplit = bus.SplitTerminal
		t.Cleanup(func() { s.TerminalSplit = nil })

		busMux := http.NewServeMux()
		bus.Register(busMux)
		postAck := func(ack uibus.Ack) {
			b, _ := json.Marshal(ack)
			req := httptest.NewRequest(http.MethodPost, "/api/ui/ack", bytes.NewReader(b))
			req.Header.Set("Content-Type", "application/json")
			busMux.ServeHTTP(httptest.NewRecorder(), req)
		}

		ws1Ch := make(chan uibus.Event, 16)
		ws2Ch := make(chan uibus.Event, 16)
		sub1, err := bus.Open(events.Request{WS: ws1.ID}, fakePageSink{ch: ws1Ch})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sub1.Close)
		sub2, err := bus.Open(events.Request{WS: ws2.ID}, fakePageSink{ch: ws2Ch})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sub2.Close)

		done := make(chan struct{})
		t.Cleanup(func() { close(done) })
		ackEvs := make(chan uibus.Event, 16)
		for _, ch := range []chan uibus.Event{ws1Ch, ws2Ch} {
			go func(eventsCh chan uibus.Event) {
				for {
					select {
					case <-done:
						return
					case ev := <-eventsCh:
						ackEvs <- ev
						postAck(uibus.Ack{ID: ev.ID, OK: true})
					}
				}
			}(ch)
		}

		apiMux := http.NewServeMux()
		apiMux.HandleFunc("GET /api/terminals/{id}", s.getTerminal)
		apiMux.HandleFunc("POST /api/terminals", s.createTerminal)
		s.apiMux = apiMux

		getTermWS := func(path string) string {
			t.Helper()
			r := httptest.NewRequest(http.MethodGet, path, nil)
			w := httptest.NewRecorder()
			apiMux.ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("GET %s = %d %s", path, w.Code, w.Body)
			}
			var got struct{ WS string }
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			return got.WS
		}

		if got := getTermWS("/api/terminals/hc-shared"); got != ws1.ID {
			t.Fatalf("GET /api/terminals/hc-shared ws = %q, want %q", got, ws1.ID)
		}
		if got := getTermWS("/api/terminals/hc-shared?ws=" + ws2.ID); got != ws2.ID {
			t.Fatalf("GET /api/terminals/hc-shared?ws=%s ws = %q, want %q", ws2.ID, got, ws2.ID)
		}
		// Unrelated workspace hint must not spoof ownership.
		if got := getTermWS("/api/terminals/hc-shared?ws=" + wsOther.ID); got != ws1.ID {
			t.Fatalf("GET /api/terminals/hc-shared?ws=%s ws = %q, want %q", wsOther.ID, got, ws1.ID)
		}
		// Deeper root always wins over shallow workspace hint.
		if got := getTermWS("/api/terminals/hc-deep?ws=" + ws2.ID); got != wsDeep.ID {
			t.Fatalf("GET /api/terminals/hc-deep?ws=%s ws = %q, want %q", ws2.ID, got, wsDeep.ID)
		}

		// Direct HTTP POST /api/terminals with splitDirection preserves ws2 instead of misrouting to ws1.
		splitBody, _ := json.Marshal(terminalRequest{WS: ws2.ID, SourceTerminal: "hc-shared", SplitDirection: "right"})
		req := httptest.NewRequest(http.MethodPost, "/api/terminals", bytes.NewReader(splitBody))
		rec := httptest.NewRecorder()
		apiMux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/terminals split = %d %s", rec.Code, rec.Body)
		}
		if ev := <-ackEvs; ev.Op != "terminal.split" || ev.WS != ws2.ID || ev.TargetTerminal != "hc-shared" || ev.Direction != "right" {
			t.Fatalf("direct HTTP split event = %+v, want WS=%s TargetTerminal=hc-shared Direction=right", ev, ws2.ID)
		}

		// Plain user inside shared external terminal hc-shared targeting ws2 preserves ws2.
		ctxExternalUser := context.WithValue(context.Background(), cliCallerKey{}, cliCaller{Terminal: "hc-shared"})
		if _, err := s.createTerminalForCaller(ctxExternalUser, terminalRequest{WS: ws2.ID, SourceTerminal: "hc-shared", SplitDirection: "down"}); err != nil {
			t.Fatalf("createTerminalForCaller(external user in hc-shared -> ws2): %v", err)
		}
		if ev := <-ackEvs; ev.Op != "terminal.split" || ev.WS != ws2.ID || ev.TargetTerminal != "hc-shared" || ev.Direction != "down" {
			t.Fatalf("external user split event = %+v, want WS=%s TargetTerminal=hc-shared Direction=down", ev, ws2.ID)
		}

		// Approved replay of an external hosted Agent (Run="", Terminal="", Workspace=ws2) preserves ws2.
		resp, err := s.executeApproval(context.Background(), agentApproval{
			Method:     http.MethodPost,
			Path:       "/api/terminals",
			Body:       splitBody,
			Pattern:    "POST /api/terminals",
			Capability: argocli.WriteOwnWS,
			Workspace:  ws2.ID,
		})
		if err != nil || resp.Status != http.StatusOK {
			t.Fatalf("executeApproval(external hosted Agent in ws2): status=%d body=%s err=%v", resp.Status, resp.Body, err)
		}
		if ev := <-ackEvs; ev.Op != "terminal.split" || ev.WS != ws2.ID || ev.TargetTerminal != "hc-shared" || ev.Direction != "right" {
			t.Fatalf("approved external Agent split event = %+v, want WS=%s TargetTerminal=hc-shared Direction=right", ev, ws2.ID)
		}

		// Cross-project and deeper-root splits remain rejected.
		for _, bad := range []terminalRequest{
			{WS: wsOther.ID, SourceTerminal: "hc-shared", SplitDirection: "right"},
			{WS: ws2.ID, SourceTerminal: "hc-deep", SplitDirection: "right"},
		} {
			if _, err := s.createTerminalForCaller(context.Background(), bad); err == nil {
				t.Fatalf("createTerminalForCaller(%+v) unexpectedly succeeded", bad)
			}
		}
	})
}

func TestDeleteExternalTerminalCleansBrowserTabsAcrossWorkspaces(t *testing.T) {
	if isolate(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	dir1 := filepath.Join(home, "repo1")
	dir2 := filepath.Join(home, "repo2")
	outside := filepath.Join(home, "outside")
	for _, d := range []string{dir1, dir2, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	wsStore := workspace.OpenAt(filepath.Join(t.TempDir(), "workspaces.json"))
	r1, err := workspace.MakeRoot(dir1)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := workspace.MakeRoot(dir2)
	if err != nil {
		t.Fatal(err)
	}
	ws1, err := workspacetest.Create(wsStore, "ws1", []workspace.Root{r1})
	if err != nil {
		t.Fatal(err)
	}
	ws1Tie, err := workspacetest.Create(wsStore, "ws1-tie", []workspace.Root{r1})
	if err != nil {
		t.Fatal(err)
	}
	ws2, err := workspacetest.Create(wsStore, "ws2", []workspace.Root{r2})
	if err != nil {
		t.Fatal(err)
	}

	browserDir := t.TempDir()
	seed := map[string]any{
		"version":  1,
		"next":     20,
		"revision": 1,
		"tabs": []browser.Tab{
			// Shared Project non-first workspace (ws1Tie) tab owned by hc-shared.
			{ID: "t1", WS: ws1Tie.ID, Group: "b1", URL: "https://shared.example/", Owner: "terminal:hc-shared", Created: "2026-01-01T00:00:01Z"},
			// Two-workspace cd case: hc-moved opened tabs in both ws1 and ws2 before cd to dir2.
			{ID: "t2", WS: ws1.ID, Group: "b2", URL: "https://moved-w1.example/", Owner: "terminal:hc-moved", Created: "2026-01-01T00:00:02Z"},
			{ID: "t3", WS: ws2.ID, Group: "b3", URL: "https://moved-w2.example/", Owner: "terminal:hc-moved", Created: "2026-01-01T00:00:03Z"},
			// Outside-origin case: hc-outside started in outside, opened tab in ws1, returned to outside.
			{ID: "t4", WS: ws1.ID, Group: "b4", URL: "https://outside.example/", Owner: "terminal:hc-outside", Created: "2026-01-01T00:00:04Z"},
			// Unrelated terminal and Argo-owned terminal tabs (ws2 tab of t-owned checks single-WS scoping).
			{ID: "t5", WS: ws1Tie.ID, Group: "b5", URL: "https://keep.example/", Owner: "terminal:hc-keep", Created: "2026-01-01T00:00:05Z"},
			{ID: "t6", WS: ws1.ID, Group: "b6", URL: "https://owned-w1.example/", Owner: "terminal:t-owned", Created: "2026-01-01T00:00:06Z"},
			{ID: "t7", WS: ws2.ID, Group: "b7", URL: "https://owned-w2.example/", Owner: "terminal:t-owned", Created: "2026-01-01T00:00:07Z"},
		},
		"groups": []browser.Group{
			{ID: "b1", WS: ws1Tie.ID, Session: ws1Tie.ID + "/terminal/hc-shared", Terminal: "hc-shared", Current: "t1"},
			{ID: "b2", WS: ws1.ID, Session: ws1.ID + "/terminal/hc-moved", Terminal: "hc-moved", Current: "t2"},
			{ID: "b3", WS: ws2.ID, Session: ws2.ID + "/terminal/hc-moved", Terminal: "hc-moved", Current: "t3"},
			{ID: "b4", WS: ws1.ID, Session: ws1.ID + "/terminal/hc-outside", Terminal: "hc-outside", Current: "t4"},
			{ID: "b5", WS: ws1Tie.ID, Session: ws1Tie.ID + "/terminal/hc-keep", Terminal: "hc-keep", Current: "t5"},
			{ID: "b6", WS: ws1.ID, Session: ws1.ID + "/terminal/t-owned", Terminal: "t-owned", Current: "t6"},
			{ID: "b7", WS: ws2.ID, Session: ws2.ID + "/terminal/t-owned", Terminal: "t-owned", Current: "t7"},
		},
		"current": map[string]string{
			ws1Tie.ID + "/terminal/hc-shared": "t1",
			ws1.ID + "/terminal/hc-moved":     "t2",
			ws2.ID + "/terminal/hc-moved":     "t3",
			ws1.ID + "/terminal/hc-outside":   "t4",
			ws1Tie.ID + "/terminal/hc-keep":   "t5",
			ws1.ID + "/terminal/t-owned":      "t6",
			ws2.ID + "/terminal/t-owned":      "t7",
		},
		"active":  map[string]string{},
		"origins": map[string]bool{},
	}
	rawSeed, err := json.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(browserDir, "tabs.json"), rawSeed, 0o600); err != nil {
		t.Fatal(err)
	}
	hub, err := browser.New(browser.Options{Layout: browser.Layout{State: browserDir}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hub.Close)

	var termsMu sync.Mutex
	terms := map[string]ptyd.Info{
		"hc-shared":  {ID: "hc-shared", External: true, WS: "", CWD: dir1, CwdNow: dir1, Alive: true, PID: os.Getpid()},
		"hc-moved":   {ID: "hc-moved", External: true, WS: "", CWD: dir1, CwdNow: dir2, Alive: true, PID: os.Getpid()},
		"hc-outside": {ID: "hc-outside", External: true, WS: "", CWD: outside, CwdNow: outside, Alive: true, PID: os.Getpid()},
		"t-owned":    {ID: "t-owned", External: false, WS: ws1.ID, CWD: dir1, CwdNow: dir1, Alive: true, PID: os.Getpid()},
	}
	var closedCalls []string
	s := &Server{
		ctx: context.Background(),
		WS:  wsStore,
		PTY: fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			termsMu.Lock()
			defer termsMu.Unlock()
			switch req.Op {
			case "get":
				if info, ok := terms[req.ID]; ok {
					return ptyd.Response{OK: true, Terminal: &info}
				}
				return ptyd.Response{Error: "terminal not found"}
			case "kill":
				delete(terms, req.ID)
				return ptyd.Response{OK: true}
			default:
				return ptyd.Response{OK: true}
			}
		}),
		OnTerminalClosed: func(ws, id string) {
			closedCalls = append(closedCalls, ws+"|"+id)
			hub.TerminalClosed(ws, id)
		},
	}
	s.agents = newAgentHub(s)

	del := func(id string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodDelete, "/api/terminals/"+id, nil)
		req.SetPathValue("id", id)
		rec := httptest.NewRecorder()
		s.deleteTerminal(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("DELETE /api/terminals/%s = %d %s", id, rec.Code, rec.Body.String())
		}
	}

	del("hc-shared")
	del("hc-moved")
	del("hc-outside")
	del("t-owned")

	wantCalls := []string{"|hc-shared", "|hc-moved", "|hc-outside", ws1.ID + "|t-owned"}
	if !reflect.DeepEqual(closedCalls, wantCalls) {
		t.Fatalf("OnTerminalClosed calls = %v, want %v", closedCalls, wantCalls)
	}

	savedBytes, err := os.ReadFile(filepath.Join(browserDir, "tabs.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Tabs    []browser.Tab     `json:"tabs"`
		Groups  []browser.Group   `json:"groups"`
		Current map[string]string `json:"current"`
	}
	if err := json.Unmarshal(savedBytes, &saved); err != nil {
		t.Fatal(err)
	}
	tabIDs := map[string]bool{}
	for _, tab := range saved.Tabs {
		tabIDs[tab.ID] = true
	}
	for _, leaked := range []string{"t1", "t2", "t3", "t4", "t6"} {
		if tabIDs[leaked] {
			t.Fatalf("tab %s leaked in tabs.json after terminal delete: %+v", leaked, saved.Tabs)
		}
	}
	if !tabIDs["t5"] {
		t.Fatalf("unrelated hc-keep tab t5 was removed: %+v", saved.Tabs)
	}
	if !tabIDs["t7"] {
		t.Fatalf("owned terminal's other-workspace tab t7 should remain untouched: %+v", saved.Tabs)
	}
	for _, leakedKey := range []string{
		ws1Tie.ID + "/terminal/hc-shared",
		ws1.ID + "/terminal/hc-moved",
		ws2.ID + "/terminal/hc-moved",
		ws1.ID + "/terminal/hc-outside",
		ws1.ID + "/terminal/t-owned",
	} {
		if _, ok := saved.Current[leakedKey]; ok {
			t.Fatalf("Current[%q] leaked in tabs.json", leakedKey)
		}
	}
	if _, ok := saved.Current[ws1Tie.ID+"/terminal/hc-keep"]; !ok {
		t.Fatalf("unrelated hc-keep Current missing: %+v", saved.Current)
	}
	if _, ok := saved.Current[ws2.ID+"/terminal/t-owned"]; !ok {
		t.Fatalf("t-owned ws2 Current missing: %+v", saved.Current)
	}
	if len(saved.Groups) != 2 {
		t.Fatalf("remaining groups = %+v, want only b5 and b7", saved.Groups)
	}
}

func TestExternalTerminalSharedProjectEventsFanOut(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	dirShared := filepath.Join(root, "repo")
	dirDeep := filepath.Join(dirShared, "sub")
	dirOther := filepath.Join(root, "other")
	dirOut := filepath.Join(root, "outside")
	for _, d := range []string{dirShared, dirDeep, dirOther, dirOut} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	wsStore := workspace.OpenAt(filepath.Join(root, "workspaces.json"))
	ws1, err := workspacetest.Create(wsStore, "ws1", []workspace.Root{{Path: dirShared, Name: "repo", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	ws2, err := wsStore.Create("ws2", ws1.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	wsDeep, err := workspacetest.Create(wsStore, "ws-deep", []workspace.Root{{Path: dirDeep, Name: "sub", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	wsOther, err := workspacetest.Create(wsStore, "ws-other", []workspace.Root{{Path: dirOther, Name: "other", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}

	ms := providers.ManualSession{
		Engine:       "claude",
		ID:           "ext-events-sess",
		PID:          os.Getpid(),
		ProcessStart: providers.ProcessStart(os.Getpid()),
		Transcript:   filepath.Join(t.TempDir(), "ext-events.jsonl"),
	}
	write(t, ms.Transcript, `{"type":"user","sessionId":"ext-events-sess"}`+"\n")
	origin := ms.Identity()

	origFG, origBind := chatForegroundProcesses, unmanagedBindManualSession
	origLive, origInput, origWait := chatLiveUnmanagedIdentity, terminalInputUnmanaged, modelSwitchWait
	t.Cleanup(func() {
		chatForegroundProcesses, unmanagedBindManualSession = origFG, origBind
		chatLiveUnmanagedIdentity, terminalInputUnmanaged, modelSwitchWait = origLive, origInput, origWait
	})
	chatForegroundProcesses = func(int) []providers.ForegroundProcess {
		return []providers.ForegroundProcess{{Name: "claude", PID: ms.PID, Start: ms.ProcessStart}}
	}
	unmanagedBindManualSession = func(*Server, context.Context, string, []providers.ForegroundProcess, string) (providers.ManualSession, bool, bool) {
		return ms, true, false
	}
	chatLiveUnmanagedIdentity = func(*Server, ptyd.Info) (string, string, string, terminalAgentIdentity, string) {
		return "claude", "claude", "Claude", origin, ms.Transcript
	}
	terminalInputUnmanaged = func(*Server, context.Context, ptyd.Info) (*terminalUnmanaged, *unmanagedNative) {
		return &terminalUnmanaged{Engine: "claude", identity: origin}, &unmanagedNative{Session: ms}
	}
	modelSwitchWait = 2 * time.Second
	stubScreen(t, idleScreen, nil)

	var termsMu sync.Mutex
	terms := map[string]ptyd.Info{
		"hc-shared": {ID: "hc-shared", External: true, WS: "", CWD: dirShared, CwdNow: dirShared, Alive: true, PID: os.Getpid(), Title: "init-shared"},
		"hc-deep":   {ID: "hc-deep", External: true, WS: "", CWD: dirDeep, CwdNow: dirDeep, Alive: true, PID: os.Getpid(), Title: "init-deep"},
		"hc-out":    {ID: "hc-out", External: true, WS: "", CWD: dirOut, CwdNow: dirOut, Alive: true, PID: os.Getpid(), Title: "init-out"},
	}

	srvCtx, srvCancel := context.WithCancel(context.Background())
	t.Cleanup(srvCancel)
	s := &Server{
		ctx:      srvCtx,
		WS:       wsStore,
		Token:    testToken,
		timing:   Timing{PollEvery: time.Hour},
		attempts: newAttemptCache(),
		PTY: fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			termsMu.Lock()
			defer termsMu.Unlock()
			switch req.Op {
			case "get":
				if info, ok := terms[req.ID]; ok {
					return ptyd.Response{OK: true, Terminal: &info}
				}
				return ptyd.Response{Error: "terminal not found"}
			case "rename":
				info, ok := terms[req.ID]
				if !ok {
					return ptyd.Response{Error: "terminal not found"}
				}
				info.Title = req.Title
				info.Pinned = req.Title != ""
				terms[req.ID] = info
				return ptyd.Response{OK: true}
			case "screen":
				return ptyd.Response{OK: true, Screen: &idleScreen}
			case "input":
				if string(req.Data) == "\r" {
					f, err := os.OpenFile(ms.Transcript, os.O_APPEND|os.O_WRONLY, 0o600)
					if err == nil {
						_, _ = f.WriteString(`{"type":"system","subtype":"local_command","content":"<local-command-stdout>Set model to claude-sonnet-4-6 for this session only</local-command-stdout>","timestamp":"` + time.Now().UTC().Add(time.Second).Format(time.RFC3339Nano) + `"}` + "\n")
						_ = f.Close()
					}
				}
				return ptyd.Response{OK: true}
			case "attach":
				return ptyd.Response{Error: "attach unsupported in fake pty"}
			default:
				return ptyd.Response{OK: true}
			}
		}),
	}
	s.ends = newEndRecorder(s)
	s.agents = newAgentHub(s)
	s.wakes = &terminalWakes{s: s, path: filepath.Join(t.TempDir(), "terminal-wakes.json")}
	t.Cleanup(func() {
		srvCancel()
		s.bg.Wait()
	})

	subWS1, stopWS1 := s.agents.subscribeFor(ws1.ID, agentFeedEvents)
	defer stopWS1()
	subWS2, stopWS2 := s.agents.subscribeFor(ws2.ID, agentFeedEvents)
	defer stopWS2()
	subDeep, stopDeep := s.agents.subscribeFor(wsDeep.ID, agentFeedEvents)
	defer stopDeep()
	subOther, stopOther := s.agents.subscribeFor(wsOther.ID, agentFeedEvents)
	defer stopOther()
	subAll, stopAll := s.agents.subscribeFor("", agentFeedEvents)
	defer stopAll()

	drain := func() {
		for _, sub := range []*agentSub{subWS1, subWS2, subDeep, subOther, subAll} {
			for {
				select {
				case <-sub.C:
				default:
					goto next
				}
			}
		next:
		}
	}
	expectEvent := func(t *testing.T, sub *agentSub, desc string, match func(agentEvent) bool) {
		t.Helper()
		select {
		case ev := <-sub.C:
			if !match(ev) {
				t.Fatalf("%s: unexpected event %+v", desc, ev)
			}
		case <-time.After(time.Second):
			t.Fatalf("%s: timed out waiting for event", desc)
		}
	}
	expectNone := func(t *testing.T, sub *agentSub, desc string) {
		t.Helper()
		select {
		case ev := <-sub.C:
			t.Fatalf("%s: unexpected leaked event %+v", desc, ev)
		default:
		}
	}

	// 1. terminalWakes.changed
	t.Run("terminalWakes.changed", func(t *testing.T) {
		drain()
		s.wakes.changed("hc-shared")
		expectEvent(t, subWS1, "wakes ws1", func(ev agentEvent) bool { return ev.WS == ws1.ID && ev.Terminal == "hc-shared" && ev.Wakes })
		expectEvent(t, subWS2, "wakes ws2", func(ev agentEvent) bool { return ev.WS == ws2.ID && ev.Terminal == "hc-shared" && ev.Wakes })
		expectNone(t, subDeep, "wakes wsDeep")
		expectNone(t, subOther, "wakes wsOther")

		drain()
		s.wakes.changed("hc-deep")
		expectEvent(t, subDeep, "wakes deep", func(ev agentEvent) bool { return ev.WS == wsDeep.ID && ev.Terminal == "hc-deep" && ev.Wakes })
		expectNone(t, subWS1, "wakes deep->ws1")
		expectNone(t, subWS2, "wakes deep->ws2")

		drain()
		s.wakes.changed("hc-out")
		expectEvent(t, subAll, "wakes out", func(ev agentEvent) bool { return ev.External })
		expectNone(t, subWS1, "wakes out->ws1")
		expectNone(t, subWS2, "wakes out->ws2")
	})

	// 2. renameTerminal
	t.Run("renameTerminal", func(t *testing.T) {
		mux := http.NewServeMux()
		s.registerTerminalRoutes(mux)

		drain()
		r := httptest.NewRequest(http.MethodPut, "/api/terminals/hc-shared", strings.NewReader(`{"title":"Shared Title"}`))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("PUT /api/terminals/hc-shared = %d %s", w.Code, w.Body)
		}
		expectEvent(t, subWS1, "rename ws1", func(ev agentEvent) bool {
			return ev.WS == ws1.ID && ev.Terminal == "hc-shared" && ev.Title == "Shared Title" && ev.Pinned != nil && *ev.Pinned
		})
		expectEvent(t, subWS2, "rename ws2", func(ev agentEvent) bool {
			return ev.WS == ws2.ID && ev.Terminal == "hc-shared" && ev.Title == "Shared Title" && ev.Pinned != nil && *ev.Pinned
		})
		expectNone(t, subDeep, "rename wsDeep")
		expectNone(t, subOther, "rename wsOther")

		drain()
		rOut := httptest.NewRequest(http.MethodPut, "/api/terminals/hc-out", strings.NewReader(`{"title":"Out Title"}`))
		rOut.Header.Set("Content-Type", "application/json")
		wOut := httptest.NewRecorder()
		mux.ServeHTTP(wOut, rOut)
		if wOut.Code != http.StatusOK {
			t.Fatalf("PUT /api/terminals/hc-out = %d %s", wOut.Code, wOut.Body)
		}
		expectEvent(t, subAll, "rename out", func(ev agentEvent) bool {
			return ev.WS == "" && ev.Terminal == "hc-out" && ev.Title == "Out Title"
		})
		expectNone(t, subWS1, "rename out->ws1")
		expectNone(t, subWS2, "rename out->ws2")
	})

	// 3. applyHerdrAppTitleEvent
	t.Run("applyHerdrAppTitleEvent", func(t *testing.T) {
		termsMu.Lock()
		sh := terms["hc-shared"]
		sh.Title, sh.Pinned = "App Shared", true
		terms["hc-shared"] = sh
		out := terms["hc-out"]
		out.Title, out.Pinned = "App Out", true
		terms["hc-out"] = out
		termsMu.Unlock()

		drain()
		s.applyHerdrAppTitleEvent(ptyd.Event{
			Type: "title", ID: "hc-shared", Title: "App Shared", Source: "herdr-app", Agent: json.RawMessage("{}"),
		})
		expectEvent(t, subWS1, "app-title ws1", func(ev agentEvent) bool {
			return ev.WS == ws1.ID && ev.Terminal == "hc-shared" && ev.Title == "App Shared"
		})
		expectEvent(t, subWS2, "app-title ws2", func(ev agentEvent) bool {
			return ev.WS == ws2.ID && ev.Terminal == "hc-shared" && ev.Title == "App Shared"
		})
		expectNone(t, subDeep, "app-title wsDeep")
		expectNone(t, subOther, "app-title wsOther")

		drain()
		s.applyHerdrAppTitleEvent(ptyd.Event{
			Type: "title", ID: "hc-out", Title: "App Out", Source: "herdr-app", Agent: json.RawMessage("{}"),
		})
		expectEvent(t, subAll, "app-title out", func(ev agentEvent) bool {
			return ev.WS == "" && ev.Terminal == "hc-out" && ev.Title == "App Out"
		})
		expectNone(t, subWS1, "app-title out->ws1")
		expectNone(t, subWS2, "app-title out->ws2")
	})

	// 4. terminalSeen
	t.Run("terminalSeen", func(t *testing.T) {
		mux := http.NewServeMux()
		s.registerTerminalRoutes(mux)
		for _, id := range []string{"hc-shared", "hc-out"} {
			o := s.terminalObservations.entry(id)
			o.mu.Lock()
			o.pid = os.Getpid()
			o.checked = time.Now()
			o.procs = []providers.ForegroundProcess{{PID: ms.PID, Start: ms.ProcessStart, Name: "claude", Argv: []string{"claude"}}}
			o.mu.Unlock()
		}

		drain()
		r := httptest.NewRequest(http.MethodPost, "/api/terminals/hc-shared/seen", strings.NewReader(`{"waitingIDs":["q1"]}`))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("POST /api/terminals/hc-shared/seen = %d %s", w.Code, w.Body)
		}
		expectEvent(t, subWS1, "seen ws1", func(ev agentEvent) bool { return ev.WS == ws1.ID && ev.Terminal == "hc-shared" && ev.TerminalState })
		expectEvent(t, subWS2, "seen ws2", func(ev agentEvent) bool { return ev.WS == ws2.ID && ev.Terminal == "hc-shared" && ev.TerminalState })
		expectNone(t, subDeep, "seen wsDeep")
		expectNone(t, subOther, "seen wsOther")

		drain()
		rOut := httptest.NewRequest(http.MethodPost, "/api/terminals/hc-out/seen", strings.NewReader(`{"waitingIDs":["q1"]}`))
		rOut.Header.Set("Content-Type", "application/json")
		wOut := httptest.NewRecorder()
		mux.ServeHTTP(wOut, rOut)
		if wOut.Code != http.StatusOK {
			t.Fatalf("POST /api/terminals/hc-out/seen = %d %s", wOut.Code, wOut.Body)
		}
		expectEvent(t, subAll, "seen out", func(ev agentEvent) bool { return ev.External })
		expectNone(t, subWS1, "seen out->ws1")
		expectNone(t, subWS2, "seen out->ws2")
	})

	// 5. terminalModel
	t.Run("terminalModel", func(t *testing.T) {
		mux := http.NewServeMux()
		s.registerTerminalRoutes(mux)

		drain()
		payload, _ := json.Marshal(map[string]any{"model": "claude-sonnet-4-6", "target": origin})
		r := httptest.NewRequest(http.MethodPost, "/api/terminals/hc-shared/model", bytes.NewReader(payload))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("POST /api/terminals/hc-shared/model = %d %s", w.Code, w.Body)
		}
		var sw modelSwitch
		if err := json.Unmarshal(w.Body.Bytes(), &sw); err != nil || !sw.Switched {
			t.Fatalf("model switch response = %s %v", w.Body, err)
		}
		expectEvent(t, subWS1, "model ws1", func(ev agentEvent) bool { return ev.WS == ws1.ID && ev.Terminal == "hc-shared" && ev.TerminalState })
		expectEvent(t, subWS2, "model ws2", func(ev agentEvent) bool { return ev.WS == ws2.ID && ev.Terminal == "hc-shared" && ev.TerminalState })
		expectNone(t, subDeep, "model wsDeep")
		expectNone(t, subOther, "model wsOther")
	})

	// 6. unmanagedTracker.observeWith (state change, CWD fallback, workspace transition, exit, and outside fallback)
	t.Run("unmanagedTracker.observeWith", func(t *testing.T) {
		drain()
		var tr unmanagedTracker
		t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		sharedInfo := ptyd.Info{ID: "hc-shared", External: true, WS: "", CWD: dirShared, CwdNow: dirShared, Alive: true, PID: os.Getpid()}
		outInfo := ptyd.Info{ID: "hc-out", External: true, WS: "", CWD: dirOut, CwdNow: dirOut, Alive: true, PID: os.Getpid()}

		// Seed initial state.
		tr.observeWith(context.Background(), s.agents, []ptyd.Info{sharedInfo, outInfo}, t0, map[string]*terminalUnmanaged{
			"hc-shared": {Engine: "claude", State: "working"},
			"hc-out":    {Engine: "claude", State: "working"},
		}, nil)
		expectNone(t, subWS1, "seed ws1")
		expectNone(t, subWS2, "seed ws2")

		// Transition hc-shared working -> done: BOTH ws1 and ws2 receive TerminalState.
		tr.observeWith(context.Background(), s.agents, []ptyd.Info{sharedInfo, outInfo}, t0.Add(2*time.Second), map[string]*terminalUnmanaged{
			"hc-shared": {Engine: "claude", State: "done"},
			"hc-out":    {Engine: "claude", State: "working"},
		}, nil)
		expectEvent(t, subWS1, "tracker state ws1", func(ev agentEvent) bool { return ev.WS == ws1.ID && ev.Terminal == "hc-shared" && ev.TerminalState })
		expectEvent(t, subWS2, "tracker state ws2", func(ev agentEvent) bool { return ev.WS == ws2.ID && ev.Terminal == "hc-shared" && ev.TerminalState })
		expectNone(t, subDeep, "tracker state wsDeep")
		expectNone(t, subOther, "tracker state wsOther")

		// CwdNow outside all workspaces falls back to CWD (dirShared) and still fans out to BOTH ws1 and ws2.
		drain()
		fallbackInfo := sharedInfo
		fallbackInfo.CwdNow = dirOut
		tr.observeWith(context.Background(), s.agents, []ptyd.Info{fallbackInfo, outInfo}, t0.Add(4*time.Second), map[string]*terminalUnmanaged{
			"hc-shared": {Engine: "claude", State: "working"},
			"hc-out":    {Engine: "claude", State: "working"},
		}, nil)
		expectEvent(t, subWS1, "tracker fallback ws1", func(ev agentEvent) bool { return ev.WS == ws1.ID && ev.Terminal == "hc-shared" && ev.TerminalState })
		expectEvent(t, subWS2, "tracker fallback ws2", func(ev agentEvent) bool { return ev.WS == ws2.ID && ev.Terminal == "hc-shared" && ev.TerminalState })
		expectNone(t, subDeep, "tracker fallback wsDeep")

		// Moving hc-shared into dirDeep notifies departed ws1 & ws2 AND arrived wsDeep.
		drain()
		movedInfo := sharedInfo
		movedInfo.CwdNow = dirDeep
		tr.observeWith(context.Background(), s.agents, []ptyd.Info{movedInfo, outInfo}, t0.Add(6*time.Second), map[string]*terminalUnmanaged{
			"hc-shared": {Engine: "claude", State: "working"},
			"hc-out":    {Engine: "claude", State: "working"},
		}, nil)
		expectEvent(t, subWS1, "tracker depart ws1", func(ev agentEvent) bool { return ev.WS == ws1.ID && ev.Terminal == "hc-shared" && ev.TerminalState })
		expectEvent(t, subWS2, "tracker depart ws2", func(ev agentEvent) bool { return ev.WS == ws2.ID && ev.Terminal == "hc-shared" && ev.TerminalState })
		expectEvent(t, subDeep, "tracker arrive wsDeep", func(ev agentEvent) bool { return ev.WS == wsDeep.ID && ev.Terminal == "hc-shared" && ev.TerminalState })
		expectNone(t, subOther, "tracker move wsOther")

		// Outside terminal hc-out state change preserves External: true fallback.
		drain()
		tr.observeWith(context.Background(), s.agents, []ptyd.Info{movedInfo, outInfo}, t0.Add(8*time.Second), map[string]*terminalUnmanaged{
			"hc-shared": {Engine: "claude", State: "working"},
			"hc-out":    {Engine: "claude", State: "done"},
		}, nil)
		expectEvent(t, subAll, "tracker out", func(ev agentEvent) bool { return ev.External })
		expectNone(t, subWS1, "tracker out->ws1")
		expectNone(t, subWS2, "tracker out->ws2")

		// Terminal exit notifies its last matching workspace(s).
		drain()
		tr.observeWith(context.Background(), s.agents, []ptyd.Info{outInfo}, t0.Add(10*time.Second), map[string]*terminalUnmanaged{
			"hc-out": {Engine: "claude", State: "done"},
		}, nil)
		expectEvent(t, subDeep, "tracker exit wsDeep", func(ev agentEvent) bool { return ev.WS == wsDeep.ID && ev.Terminal == "hc-shared" && ev.TerminalState })
		expectNone(t, subWS1, "tracker exit ws1")
		expectNone(t, subWS2, "tracker exit ws2")
	})
}

func TestExternalTerminalArtifactRoutesAndPreview(t *testing.T) {
	if isolate(t) {
		return
	}
	base, err := os.MkdirTemp("/tmp", "argo-ext-art-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	base, err = filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TERMINAL_ID", "")
	t.Setenv("LOOM_TASK_ID", "")

	origScope := scopeMembers
	t.Cleanup(func() { scopeMembers = origScope })
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }

	dir1 := filepath.Join(base, "ws1")
	dirSub := filepath.Join(dir1, "sub")
	dir2 := filepath.Join(base, "ws2")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{dir1, dirSub, dir2, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	writePNG := func(path string) string {
		t.Helper()
		if err := os.WriteFile(path, pngBuf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	imgWS1 := writePNG(filepath.Join(dir1, "pic.png"))
	docWS1 := filepath.Join(dir1, "doc.md")
	write(t, docWS1, "# ws1\n")
	imgSub := writePNG(filepath.Join(dirSub, "sub.png"))
	imgWS2 := writePNG(filepath.Join(dir2, "secret.png"))
	tmpGranted := writePNG(filepath.Join(base, "printed.png"))

	wsStore := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
	ws1, err := workspacetest.Create(wsStore, "ws1", []workspace.Root{{Path: dir1, Name: "ws1", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	ws1Tie, err := wsStore.Create("ws1-tie", ws1.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	wsSub, err := workspacetest.Create(wsStore, "wsSub", []workspace.Root{{Path: dirSub, Name: "sub", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	ws2, err := workspacetest.Create(wsStore, "ws2", []workspace.Root{{Path: dir2, Name: "ws2", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	activePeerTerm := "hc-w1"
	terms := map[string]ptyd.Info{
		"hc-w1":  {ID: "hc-w1", External: true, WS: "", CWD: dir1, CwdNow: dir1, Alive: true},
		"hc-sub": {ID: "hc-sub", External: true, WS: "", CWD: dirSub, CwdNow: dirSub, Alive: true},
		"hc-out": {ID: "hc-out", External: true, WS: "", CWD: outside, CwdNow: outside, Alive: true},
	}
	s := &Server{
		WS:    wsStore,
		Token: testToken,
		PTY: fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			mu.Lock()
			defer mu.Unlock()
			switch req.Op {
			case "get":
				info, ok := terms[req.ID]
				if !ok {
					return ptyd.Response{Error: "terminal not found"}
				}
				if req.ID == activePeerTerm {
					info.PID = os.Getpid()
				}
				return ptyd.Response{OK: true, Terminal: &info}
			case "list":
				out := make([]ptyd.Info, 0, len(terms))
				for id, info := range terms {
					if id == activePeerTerm {
						info.PID = os.Getpid()
					}
					out = append(out, info)
				}
				return ptyd.Response{OK: true, Terminals: out}
			case "file-grant":
				if _, ok := terms[req.ID]; !ok {
					return ptyd.Response{Error: "terminal not found"}
				}
				return ptyd.Response{OK: true, Allowed: req.Path == tmpGranted}
			default:
				return ptyd.Response{OK: true}
			}
		}),
	}

	bus := uibus.New(wsStore)
	bus.TerminalWS = s.TerminalWorkspace
	bus.TerminalWSFor = s.TerminalWorkspaceFor
	type previewHit struct {
		ws    string
		cands []string
		path  string
	}
	var hits []previewHit
	art := &artifact.Service{
		Store:              wsStore,
		PTY:                func() *ptyd.Client { return s.PTY },
		ResolveTerminal:    s.ResolveExternalTerminal,
		TerminalWorkspaces: s.TerminalWorkspaces,
		Target:             bus.Target,
		Preview: func(_ context.Context, _ control.Request, ws string, cands []string, path string) (any, error) {
			hits = append(hits, previewHit{ws: ws, cands: append([]string(nil), cands...), path: path})
			return map[string]string{"op": "preview", "path": path}, nil
		},
	}

	mux := http.NewServeMux()
	art.Register(mux)
	getCode := func(method, route, wsID, path, termID string) int {
		t.Helper()
		q := url.Values{"ws": {wsID}, "path": {path}, "terminal": {termID}}
		r := httptest.NewRequest(method, route+"?"+q.Encode(), nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w.Code
	}

	// 1. /api/image and /api/artifact (GET + HEAD) with Server.ResolveExternalTerminal.
	for _, tc := range []struct {
		name, method, route, wsID, path, termID string
		want                                    int
	}{
		{"img-ws1", http.MethodGet, "/api/image", ws1.ID, imgWS1, "hc-w1", http.StatusOK},
		{"img-ws1-head", http.MethodHead, "/api/image", ws1.ID, imgWS1, "hc-w1", http.StatusOK},
		{"img-ws1-tie", http.MethodGet, "/api/image", ws1Tie.ID, imgWS1, "hc-w1", http.StatusOK},
		{"art-ws1", http.MethodGet, "/api/artifact", ws1.ID, docWS1, "hc-w1", http.StatusOK},
		{"tmp-ws1", http.MethodGet, "/api/image", ws1.ID, tmpGranted, "hc-w1", http.StatusOK},
		{"tmp-ws1-tie", http.MethodGet, "/api/artifact", ws1Tie.ID, tmpGranted, "hc-w1", http.StatusOK},
		{"img-ws1-in-ws2", http.MethodGet, "/api/image", ws2.ID, imgWS2, "hc-w1", http.StatusForbidden},
		{"tmp-ws1-in-ws2", http.MethodGet, "/api/image", ws2.ID, tmpGranted, "hc-w1", http.StatusForbidden},
		{"sub-in-wsSub", http.MethodGet, "/api/image", wsSub.ID, imgSub, "hc-sub", http.StatusOK},
		{"sub-in-parent-ws1", http.MethodGet, "/api/image", ws1.ID, imgSub, "hc-sub", http.StatusForbidden},
		{"out-in-ws1", http.MethodGet, "/api/image", ws1.ID, imgWS1, "hc-out", http.StatusForbidden},
	} {
		if code := getCode(tc.method, tc.route, tc.wsID, tc.path, tc.termID); code != tc.want {
			t.Errorf("%s: HTTP %d, want %d", tc.name, code, tc.want)
		}
	}

	// 2. ui.preview over real control.Server + ControlGate recovering req.Terminal="hc-*".
	ctrl := control.NewServer()
	ctrl.SetGate(s.ControlGate)
	art.RegisterControl(ctrl)
	sock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Listen(sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })

	callPreview := func(path string) error {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return control.Call(ctx, "ui.preview", map[string]string{"path": path}, nil)
	}

	// hc-w1 (equal-depth tie ws1/ws1Tie): workspace file & granted temp succeed; ws2 fails.
	hits = nil
	if err := callPreview(imgWS1); err != nil {
		t.Fatalf("ui.preview(hc-w1, imgWS1) failed: %v", err)
	}
	if len(hits) != 1 || hits[0].ws != "" || !reflect.DeepEqual(hits[0].cands, []string{ws1.ID, ws1Tie.ID}) {
		t.Fatalf("ui.preview(hc-w1, imgWS1) hits = %+v, want cands=[%s %s]", hits, ws1.ID, ws1Tie.ID)
	}
	hits = nil
	if err := callPreview(tmpGranted); err != nil {
		t.Fatalf("ui.preview(hc-w1, tmpGranted) failed: %v", err)
	}
	if len(hits) != 1 || hits[0].ws != "" || !reflect.DeepEqual(hits[0].cands, []string{ws1.ID, ws1Tie.ID}) {
		t.Fatalf("ui.preview(hc-w1, tmpGranted) hits = %+v, want cands=[%s %s]", hits, ws1.ID, ws1Tie.ID)
	}
	hits = nil
	if err := callPreview(imgWS2); err == nil || len(hits) != 0 {
		t.Fatalf("ui.preview(hc-w1, imgWS2): err=%v hits=%+v, want error", err, hits)
	}

	// hc-sub (deeper root wsSub): sub.png succeeds in wsSub; parent ws1 pic.png fails.
	mu.Lock()
	activePeerTerm = "hc-sub"
	mu.Unlock()
	hits = nil
	if err := callPreview(imgSub); err != nil {
		t.Fatalf("ui.preview(hc-sub, imgSub) failed: %v", err)
	}
	if len(hits) != 1 || hits[0].ws != wsSub.ID || len(hits[0].cands) != 0 {
		t.Fatalf("ui.preview(hc-sub, imgSub) hits = %+v, want ws=%s", hits, wsSub.ID)
	}
	hits = nil
	if err := callPreview(imgWS1); err == nil || len(hits) != 0 {
		t.Fatalf("ui.preview(hc-sub, imgWS1): err=%v hits=%+v, want error", err, hits)
	}

	// hc-out (outside all workspaces): fails closed.
	mu.Lock()
	activePeerTerm = "hc-out"
	mu.Unlock()
	hits = nil
	if err := callPreview(imgWS1); err == nil || len(hits) != 0 {
		t.Fatalf("ui.preview(hc-out, imgWS1): err=%v hits=%+v, want error", err, hits)
	}
}
