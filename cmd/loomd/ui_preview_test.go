package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/control"
	"loom/internal/events/eventstest"
	"loom/internal/uibus"
	"loom/internal/workspace"
)

func TestUIPreviewCLI(t *testing.T) {
	if isolate(t) {
		return
	}
	base, err := os.MkdirTemp("/tmp", "loom-preview-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(base)
	t.Setenv("XDG_STATE_HOME", base)
	c := control.NewServer()
	defer c.Close()
	want := filepath.Join(base, "plot.png")
	c.Handle("ui.preview", func(_ context.Context, req control.Request) (any, error) {
		var p struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			t.Fatal(err)
		}
		if p.Path != want {
			t.Errorf("path %s", p.Path)
		}
		return map[string]string{"op": "preview", "path": p.Path}, nil
	})
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(socket); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	if code := uiMain([]string{"preview", want, "--json"}, &out, &stderr); code != 0 {
		t.Fatalf("%d %s", code, &stderr)
	}
	if !bytes.Contains(out.Bytes(), []byte(`"op":"preview"`)) {
		t.Fatalf("%s", &out)
	}
	if code := uiMain([]string{"preview"}, &out, &stderr); code != control.CodeUsage {
		t.Fatalf("usage code %d", code)
	}
}

func TestE2EImagePreview(t *testing.T) {
	t.Parallel()
	e := newE2E(t)
	e.startDaemon()
	token, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(token)
	root := filepath.Join(e.base, "home", "images")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	png, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII=")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "plot.png")
	if err := os.WriteFile(file, png, 0600); err != nil {
		t.Fatal(err)
	}
	var ws workspace.Workspace
	if code := e.project("Images", []string{root}, &ws); code != 200 {
		t.Fatalf("workspace %d", code)
	}
	imageURL := fmt.Sprintf("http://127.0.0.1:%d/api/image?", e.port()) + url.Values{"ws": {ws.ID}, "path": {file}}.Encode()
	req, _ := http.NewRequest("GET", imageURL, nil)
	req.Header.Set("Authorization", "Bearer "+e.token)
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil || res.StatusCode != 200 || res.Header.Get("Content-Type") != "image/png" || !bytes.Equal(body, png) {
		t.Fatalf("mounted image route: %d %v", res.StatusCode, err)
	}
	// The page is a window socket with its ui feed subscribed.
	host := fmt.Sprintf("127.0.0.1:%d", e.port())
	page := eventstest.Dial(t, host, eventstest.Header(host, e.token), client)
	page.Subscribe("ui", ws.ID, nil)
	if hello := page.NextData("ui", "hello", 15*time.Second); hello.WS != ws.ID {
		t.Fatalf("hello: %+v", hello)
	}
	cmd := exec.Command(e.bin, "ui", "preview", file, "--json")
	cmd.Env = e.env
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()
	data := page.NextData("ui", "ui", 15*time.Second).Data
	var ev uibus.Event
	if err := json.Unmarshal(data, &ev); err != nil || ev.Op != "preview" || ev.Path != file || ev.WS != ws.ID {
		t.Fatalf("preview event: %s %v", data, err)
	}
	if code := e.api(http.MethodPost, "/api/ui/ack", map[string]any{"id": ev.ID, "ok": true}, nil); code != 200 {
		t.Fatalf("ack %d", code)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("preview CLI: %v %s", err, &out)
	}
	if !bytes.Contains(out.Bytes(), []byte(`"op":"preview"`)) {
		t.Fatalf("CLI result: %s", &out)
	}
}

// A real daemon serves every window feed on GET /api/events, and the old
// per-feed endpoints are gone.
func TestE2EWindowSocketCarriesEveryFeed(t *testing.T) {
	t.Parallel()
	e := newE2E(t)
	e.startDaemon()
	token, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(token)
	root := filepath.Join(e.base, "home", "feeds")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	var ws workspace.Workspace
	if code := e.project("Feeds", []string{root}, &ws); code != 200 {
		t.Fatalf("workspace %d", code)
	}
	host := fmt.Sprintf("127.0.0.1:%d", e.port())
	page := eventstest.Dial(t, host, eventstest.Header(host, e.token), client)
	page.Subscribe("ui", ws.ID, nil)
	page.Subscribe("bridge", ws.ID, nil)
	page.Subscribe("watch", ws.ID, map[string]any{"roots": []string{root}})
	page.Subscribe("browser", ws.ID, nil)
	page.Subscribe("background", ws.ID, nil)
	got := map[string]string{}
	for deadline := time.Now().Add(20 * time.Second); len(got) < 5 && time.Now().Before(deadline); {
		f, err := page.TryNext(time.Until(deadline))
		if err != nil {
			break
		}
		if f.WS != ws.ID {
			t.Fatalf("frame for another workspace: %+v", f)
		}
		if f.Type == "error" {
			t.Fatalf("%s refused: %s %s", f.Src, f.Code, f.Error)
		}
		if _, seen := got[f.Src]; !seen {
			got[f.Src] = f.DataType()
		}
		if f.Src == "background" {
			got[f.Src] = "list"
		}
	}
	want := map[string]string{"ui": "hello", "bridge": "windows", "watch": "git", "browser": "tabs", "background": "list"}
	for src, typ := range want {
		if got[src] != typ {
			t.Fatalf("first frame of %s = %q, want %q (all: %v)", src, got[src], typ, got)
		}
	}
	// The per-feed endpoints are removed, not kept beside it.
	for _, path := range []string{"/api/watch", "/api/bridge", "/api/ui/events", "/api/browser/events", "/api/agents/background/events"} {
		req, _ := http.NewRequest("GET", fmt.Sprintf("http://%s%s?ws=%s", host, path, ws.ID), nil)
		req.Header.Set("Authorization", "Bearer "+e.token)
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusNotFound {
			t.Errorf("%s still answers: %d", path, res.StatusCode)
		}
	}
}

// BG3-01 through the real wiring: `loomd ui open` run inside a terminal of
// workspace B (ptyd sets LOOM_TERMINAL_ID), and `loomd ui preview` from a
// background task of B (LOOM_RUN_ID only, BG40-01), reach B's page although
// A, the first workspace with the same root, has a page too.
func TestE2EUIFollowsCallerTerminal(t *testing.T) {
	t.Parallel()
	e := newE2E(t)
	e.startDaemon()
	token, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(token)
	root := filepath.Join(e.base, "home", "repo")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "a.go")
	if err := os.WriteFile(file, []byte("package a\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var a, b workspace.Workspace
	if code := e.project("Repo", []string{root}, &a); code != 200 {
		t.Fatalf("workspace A %d", code)
	}
	if code := e.api(http.MethodPost, "/api/workspaces", map[string]any{"name": "B", "projectId": a.ProjectID}, &b); code != 200 {
		t.Fatalf("workspace B %d", code)
	}
	host := fmt.Sprintf("127.0.0.1:%d", e.port())
	dial := func(ws string) *eventstest.Client {
		c := eventstest.Dial(t, host, eventstest.Header(host, e.token), client)
		c.Subscribe("ui", ws, nil)
		c.NextData("ui", "hello", 15*time.Second)
		// The health snapshot follows hello (FT16-01); nothing changes it here.
		if f := c.Next(15 * time.Second); f.Src != "ui" || f.DataType() != "health" {
			t.Fatalf("health snapshot %+v %s", f, f.Data)
		}
		return c
	}
	pageA, pageB := dial(a.ID), dial(b.ID)
	var tm struct{ ID string }
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": b.ID, "cwd": root,
		"command": []string{"/bin/sh", "-c", "'" + e.bin + "' ui open a.go; sleep 30"}}, &tm); c != http.StatusOK {
		t.Fatalf("terminal: %d", c)
	}
	data := pageB.NextData("ui", "ui", 20*time.Second).Data
	var ev uibus.Event
	if err := json.Unmarshal(data, &ev); err != nil || ev.Op != "open" || ev.WS != b.ID || ev.Terminal != tm.ID || ev.Path != file {
		t.Fatalf("event on B: %s %v", data, err)
	}
	if code := e.api(http.MethodPost, "/api/ui/ack", map[string]any{"id": ev.ID, "ok": true}, nil); code != 200 {
		t.Fatalf("ack %d", code)
	}
	// BG40-01: a background task of B (LOOM_RUN_ID, no terminal) runs
	// `loomd ui preview`; the run's manifest binds it to B as well. The
	// control gate (BG9-01) accepts LOOM_RUN_ID only from inside the run's
	// process tree: its wrapper is this test process, the CLI's parent.
	png, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII=")
	image := filepath.Join(root, "out.png")
	if err := os.WriteFile(image, png, 0600); err != nil {
		t.Fatal(err)
	}
	m, _ := json.Marshal(model.Manifest{Version: 1, ID: "run-bg", WorkspaceID: b.ID})
	runDir := filepath.Join(e.state, "loom", "sessions", "run-bg")
	if err := os.MkdirAll(runDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "manifest.json"), m, 0600); err != nil {
		t.Fatal(err)
	}
	me := os.Getpid()
	rt, _ := json.Marshal(model.Runtime{PID: me, ProcessStart: providers.ProcessStart(me), Started: time.Now()})
	if err := os.WriteFile(filepath.Join(runDir, "runtime.json"), rt, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(e.bin, "ui", "preview", image)
	cmd.Env = append(slices.Clone(e.env), "LOOM_RUN_ID=run-bg")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()
	data = pageB.NextData("ui", "ui", 20*time.Second).Data
	if err := json.Unmarshal(data, &ev); err != nil || ev.Op != "preview" || ev.WS != b.ID || ev.Run != "run-bg" || ev.Path != image {
		t.Fatalf("preview event on B: %s %v", data, err)
	}
	if code := e.api(http.MethodPost, "/api/ui/ack", map[string]any{"id": ev.ID, "ok": true}, nil); code != 200 {
		t.Fatalf("ack %d", code)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("preview CLI: %v %s", err, &out)
	}
	if f, err := pageA.TryNext(300 * time.Millisecond); err == nil {
		t.Fatalf("page on A got %+v", f)
	}
}
