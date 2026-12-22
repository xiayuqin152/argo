package artifact

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"loom/internal/control"
	"loom/internal/ptyd"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

func fakeExternalPTY(t *testing.T, handle func(ptyd.Request) ptyd.Response) *ptyd.Client {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "artifact-ext-pty-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "pty.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				if _, _, err := ptyd.ReadFrame(c); err != nil {
					return
				}
				if err := ptyd.WriteJSON(c, &ptyd.Response{OK: true, Version: ptyd.Version}); err != nil {
					return
				}
				_, data, err := ptyd.ReadFrame(c)
				if err != nil {
					return
				}
				var req ptyd.Request
				if json.Unmarshal(data, &req) != nil {
					return
				}
				_ = ptyd.WriteJSON(c, handle(req))
			}(conn)
		}
	}()
	return &ptyd.Client{Socket: sock}
}

func TestExternalTerminalScopeAndPreview(t *testing.T) {
	base, err := os.MkdirTemp("/tmp", "artifact-ext-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	base, err = filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))

	sharedRoot := filepath.Join(base, "shared")
	extraB := filepath.Join(base, "extra-b")
	deepRoot := filepath.Join(sharedRoot, "sub")
	otherRoot := filepath.Join(base, "other")
	outDir := filepath.Join(base, "outside")
	for _, d := range []string{sharedRoot, extraB, deepRoot, otherRoot, outDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	sharedImg := put(t, filepath.Join(sharedRoot, "pic.png"), pngBytes(1, 1))
	sharedDoc := put(t, filepath.Join(sharedRoot, "doc.md"), []byte("# shared"))
	extraBImg := put(t, filepath.Join(extraB, "only-b.png"), pngBytes(1, 1))
	deepImg := put(t, filepath.Join(deepRoot, "deep.png"), pngBytes(1, 1))
	otherImg := put(t, filepath.Join(otherRoot, "secret.png"), pngBytes(1, 1))
	tmpGranted := put(t, filepath.Join(base, "printed.png"), pngBytes(1, 1))

	st := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
	wsA, err := workspacetest.Create(st, "wsA", []workspace.Root{{Path: sharedRoot, Name: "shared", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	wsB, err := workspacetest.Create(st, "wsB", []workspace.Root{
		{Path: sharedRoot, Name: "shared", Kind: workspace.KindFolder},
		{Path: extraB, Name: "extraB", Kind: workspace.KindFolder},
	})
	if err != nil {
		t.Fatal(err)
	}
	wsDeep, err := workspacetest.Create(st, "wsDeep", []workspace.Root{{Path: deepRoot, Name: "sub", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	wsOther, err := workspacetest.Create(st, "wsOther", []workspace.Root{{Path: otherRoot, Name: "other", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}

	terms := map[string]ptyd.Info{
		"hc-shared": {ID: "hc-shared", External: true, WS: "", CWD: sharedRoot, CwdNow: sharedRoot, Alive: true},
		"hc-deep":   {ID: "hc-deep", External: true, WS: "", CWD: deepRoot, CwdNow: deepRoot, Alive: true},
		"hc-out":    {ID: "hc-out", External: true, WS: "", CWD: outDir, CwdNow: outDir, Alive: true},
		"plain-out": {ID: "plain-out", External: false, WS: "", CWD: sharedRoot, CwdNow: sharedRoot, Alive: true},
	}
	wsByTerm := map[string][]string{
		"hc-shared": {wsA.ID, wsB.ID},
		"hc-deep":   {wsDeep.ID},
	}
	client := fakeExternalPTY(t, func(req ptyd.Request) ptyd.Response {
		switch req.Op {
		case "get":
			if info, ok := terms[req.ID]; ok {
				return ptyd.Response{OK: true, Terminal: &info}
			}
			return ptyd.Response{Error: "terminal not found"}
		case "file-grant":
			if _, ok := terms[req.ID]; !ok {
				return ptyd.Response{Error: "terminal not found"}
			}
			return ptyd.Response{OK: true, Allowed: req.Path == tmpGranted}
		default:
			return ptyd.Response{OK: true}
		}
	})

	type sentPreview struct {
		ws    string
		cands []string
		path  string
	}
	var got []sentPreview
	svc := &Service{
		Store: st,
		PTY:   func() *ptyd.Client { return client },
		ResolveTerminal: func(info ptyd.Info, preferredWS string) ptyd.Info {
			if !info.External || info.WS != "" {
				return info
			}
			cands := wsByTerm[info.ID]
			if len(cands) == 0 {
				return info
			}
			if slices.Contains(cands, preferredWS) {
				info.WS = preferredWS
			} else {
				info.WS = cands[0]
			}
			return info
		},
		TerminalWorkspaces: func(info ptyd.Info) []string {
			if !info.External || info.WS != "" {
				if info.WS != "" {
					return []string{info.WS}
				}
				return nil
			}
			return slices.Clone(wsByTerm[info.ID])
		},
		Preview: func(_ context.Context, _ control.Request, ws string, cands []string, path string) (any, error) {
			got = append(got, sentPreview{ws: ws, cands: slices.Clone(cands), path: path})
			return map[string]string{"op": "preview", "path": path}, nil
		},
	}

	mux := http.NewServeMux()
	svc.Register(mux)
	fetch := func(method, route, wsID, path, termID string) int {
		t.Helper()
		q := url.Values{"ws": {wsID}, "path": {path}, "terminal": {termID}}
		r := httptest.NewRequest(method, route+"?"+q.Encode(), nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w.Code
	}

	// 1. /api/image and /api/artifact resolve external terminals for workspace
	//    roots, equal-depth ties, and recent-output temp files, while keeping
	//    foreign, shallower-parent, and outside terminals returning 403.
	for _, tc := range []struct {
		name, method, route, wsID, path, termID string
		want                                    int
	}{
		{"shared-img-wsA", http.MethodGet, "/api/image", wsA.ID, sharedImg, "hc-shared", http.StatusOK},
		{"shared-img-wsA-head", http.MethodHead, "/api/image", wsA.ID, sharedImg, "hc-shared", http.StatusOK},
		{"shared-img-wsB-tie", http.MethodGet, "/api/image", wsB.ID, sharedImg, "hc-shared", http.StatusOK},
		{"shared-doc-wsA", http.MethodGet, "/api/artifact", wsA.ID, sharedDoc, "hc-shared", http.StatusOK},
		{"shared-tmp-wsA", http.MethodGet, "/api/image", wsA.ID, tmpGranted, "hc-shared", http.StatusOK},
		{"shared-tmp-wsB-tie", http.MethodGet, "/api/artifact", wsB.ID, tmpGranted, "hc-shared", http.StatusOK},
		{"shared-foreign-wsOther", http.MethodGet, "/api/image", wsOther.ID, otherImg, "hc-shared", http.StatusForbidden},
		{"shared-tmp-foreign-wsOther", http.MethodGet, "/api/image", wsOther.ID, tmpGranted, "hc-shared", http.StatusForbidden},
		{"deep-in-wsDeep", http.MethodGet, "/api/image", wsDeep.ID, deepImg, "hc-deep", http.StatusOK},
		{"deep-rejected-in-parent-wsA", http.MethodGet, "/api/image", wsA.ID, deepImg, "hc-deep", http.StatusForbidden},
		{"out-rejected-in-wsA", http.MethodGet, "/api/image", wsA.ID, sharedImg, "hc-out", http.StatusForbidden},
		{"out-tmp-rejected-in-wsA", http.MethodGet, "/api/image", wsA.ID, tmpGranted, "hc-out", http.StatusForbidden},
		{"plain-unbound-rejected", http.MethodGet, "/api/image", wsA.ID, sharedImg, "plain-out", http.StatusForbidden},
	} {
		if code := fetch(tc.method, tc.route, tc.wsID, tc.path, tc.termID); code != tc.want {
			t.Errorf("%s: HTTP %d, want %d", tc.name, code, tc.want)
		}
	}

	// 2. ui.preview with external terminals.
	runPreview := func(req control.Request, path string) error {
		t.Helper()
		params, _ := json.Marshal(map[string]string{"path": path})
		req.Params = params
		_, err := svc.preview(context.Background(), req)
		return err
	}

	// Single workspace external terminal (hc-deep): workspace file & granted temp work, foreign fails.
	got, svc.items = nil, nil
	if err := runPreview(control.Request{Terminal: "hc-deep"}, deepImg); err != nil {
		t.Fatalf("hc-deep preview deepImg: %v", err)
	}
	if len(got) != 1 || got[0].ws != wsDeep.ID || len(got[0].cands) != 0 {
		t.Fatalf("hc-deep preview sent = %+v, want ws=%s", got, wsDeep.ID)
	}
	got, svc.items = nil, nil
	if err := runPreview(control.Request{Terminal: "hc-deep"}, tmpGranted); err != nil {
		t.Fatalf("hc-deep preview tmpGranted: %v", err)
	}
	if len(got) != 1 || got[0].ws != wsDeep.ID {
		t.Fatalf("hc-deep tmp preview sent = %+v, want ws=%s", got, wsDeep.ID)
	}
	got, svc.items = nil, nil
	if err := runPreview(control.Request{Terminal: "hc-deep"}, sharedImg); err != ErrForbidden || len(got) != 0 || len(svc.items) != 0 {
		t.Fatalf("hc-deep parent-workspace preview: err=%v sent=%+v items=%+v, want ErrForbidden", err, got, svc.items)
	}

	// Shared equal-depth workspaces (hc-shared -> [wsA, wsB]):
	// - shared file -> both candidates
	got, svc.items = nil, nil
	if err := runPreview(control.Request{Terminal: "hc-shared"}, sharedImg); err != nil {
		t.Fatalf("hc-shared preview sharedImg: %v", err)
	}
	if len(got) != 1 || got[0].ws != "" || !slices.Equal(got[0].cands, []string{wsA.ID, wsB.ID}) {
		t.Fatalf("hc-shared sharedImg sent = %+v, want cands=[%s %s]", got, wsA.ID, wsB.ID)
	}
	// - file only inside wsB's extra root -> narrows strictly to wsB
	got, svc.items = nil, nil
	if err := runPreview(control.Request{Terminal: "hc-shared"}, extraBImg); err != nil {
		t.Fatalf("hc-shared preview extraBImg: %v", err)
	}
	if len(got) != 1 || got[0].ws != wsB.ID || len(got[0].cands) != 0 || len(svc.items) != 1 || svc.items[0].WS != wsB.ID {
		t.Fatalf("hc-shared extraBImg: sent=%+v items=%+v, want wsB only", got, svc.items)
	}
	// - recent-output /tmp file -> both candidates
	got, svc.items = nil, nil
	if err := runPreview(control.Request{Terminal: "hc-shared"}, tmpGranted); err != nil {
		t.Fatalf("hc-shared preview tmpGranted: %v", err)
	}
	if len(got) != 1 || got[0].ws != "" || !slices.Equal(got[0].cands, []string{wsA.ID, wsB.ID}) {
		t.Fatalf("hc-shared tmpGranted sent = %+v, want cands=[%s %s]", got, wsA.ID, wsB.ID)
	}
	// - foreign wsOther file -> ErrForbidden
	got, svc.items = nil, nil
	if err := runPreview(control.Request{Terminal: "hc-shared"}, otherImg); err != ErrForbidden || len(got) != 0 || len(svc.items) != 0 {
		t.Fatalf("hc-shared otherImg: err=%v sent=%+v items=%+v, want ErrForbidden", err, got, svc.items)
	}

	// External terminal outside all workspaces, non-external unbound terminal, and forged Run all fail closed.
	for _, tc := range []struct {
		name string
		req  control.Request
		path string
	}{
		{"hc-out", control.Request{Terminal: "hc-out"}, sharedImg},
		{"plain-out", control.Request{Terminal: "plain-out"}, sharedImg},
		{"forged-run", control.Request{Terminal: "hc-deep", Run: "run-forged"}, deepImg},
	} {
		got, svc.items = nil, nil
		if err := runPreview(tc.req, tc.path); err != ErrForbidden || len(got) != 0 || len(svc.items) != 0 {
			t.Fatalf("%s: err=%v sent=%+v items=%+v, want ErrForbidden", tc.name, err, got, svc.items)
		}
	}
}
