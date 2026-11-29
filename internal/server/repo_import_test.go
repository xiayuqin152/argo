package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/argocli"
	"loom/internal/workspace"
)

func TestRepositoryImportAPI(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	base := t.TempDir()
	bare := filepath.Join(base, "remote.git")
	if out, err := exec.Command("git", "init", "--bare", "-q", bare).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	parent := filepath.Join(base, "targets")
	os.Mkdir(parent, 0700)
	opts := map[string]string{"url": "file://" + bare, "parent": parent}
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		if r := e.do(method, "/api/repositories/clone", nil, bearer); r.Code != http.StatusMethodNotAllowed && r.Code != http.StatusNotFound {
			t.Fatalf("clone method boundary: %d", r.Code)
		}
	}
	if r := e.do(http.MethodPost, "/api/repositories/scan", opts, bearer); r.Code != http.StatusMethodNotAllowed && r.Code != http.StatusNotFound {
		t.Fatalf("scan must be GET: %d", r.Code)
	}
	if r := e.do(http.MethodPost, "/api/repositories/clone", opts); r.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated clone: %d", r.Code)
	}
	var clone struct {
		Path string `json:"path"`
	}
	e.api(http.MethodPost, "/api/repositories/clone", opts, &clone)
	if clone.Path != filepath.Join(parent, "remote") {
		t.Fatalf("clone: %+v", clone)
	}
	if r := e.do(http.MethodPost, "/api/repositories/clone", opts, bearer); r.Code != http.StatusConflict {
		t.Fatalf("existing clone: %d %s", r.Code, r.Body)
	}
	// Scan cannot add roots, workspaces, trust decisions or run project setup.
	var before []workspace.Project
	e.api(http.MethodGet, "/api/projects", nil, &before)
	os.WriteFile(filepath.Join(clone.Path, ".mcp.json"), []byte(`{"mcpServers":{"fixture":{"command":"never-run"}}}`), 0600)
	var scan workspace.RepoScanResult
	scanURL := "/api/repositories/scan?path=" + url.QueryEscape(parent)
	e.api(http.MethodGet, scanURL, nil, &scan)
	if len(scan.Repositories) != 1 || scan.Repositories[0].Path != clone.Path {
		t.Fatalf("scan: %+v", scan)
	}
	var after []workspace.Project
	e.api(http.MethodGet, "/api/projects", nil, &after)
	if len(before) != len(after) {
		t.Fatal("scan registered projects")
	}
	for _, query := range []string{"&depth=11", "&limit=1001", "&timeoutMs=30001", "&depth=zero", "&limit=-1"} {
		if r := e.do(http.MethodGet, scanURL+query, nil, bearer); r.Code != http.StatusBadRequest {
			t.Fatalf("scan query %s: %d", query, r.Code)
		}
	}
	// The UI gets incremental repository events and a final result.
	stream := e.do(http.MethodGet, scanURL, nil, bearer, func(r *http.Request) { r.Header.Set("Accept", "application/x-ndjson") })
	if stream.Code != http.StatusOK || !strings.Contains(stream.Body.String(), `"type":"repository"`) || !strings.Contains(stream.Body.String(), `"type":"result"`) {
		t.Fatalf("stream: %d %s", stream.Code, stream.Body)
	}
	var imported struct {
		Created []workspace.CreatedProject `json:"created"`
	}
	e.api(http.MethodPost, "/api/projects/import", map[string]any{"name": "imported", "paths": []string{clone.Path}}, &imported)
	if len(imported.Created) != 1 || imported.Created[0].Project.Roots[0].Path != clone.Path {
		t.Fatalf("import: %+v", imported)
	}
	if items := scanProjectConfig([]string{clone.Path}); len(items) != 1 || items[0].Kind != "mcp" {
		t.Fatalf("imported repo bypassed trust inventory: %+v", items)
	}
	// The shared JSON transport exposes read/registration APIs. Clone requires
	// a user caller; no default context may dispatch it, including encoded paths.
	if _, err := e.s.cliRequest(context.Background(), e.s.apiMux, argocli.Request{Method: "GET", Path: scanURL}, cliCaller{}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/api/repositories/clone", "/api/repositories/%63lone"} {
		body, _ := json.Marshal(opts)
		if _, err := e.s.cliRequest(context.Background(), e.s.apiMux, argocli.Request{Method: "POST", Path: p, Body: body}, cliCaller{Run: "clone-agent", Agent: true}); err == nil || !strings.Contains(err.Error(), "write-global") {
			t.Fatalf("Agent clone admitted: %s %v", p, err)
		}
	}
}

func TestRepositoryCloneStreamCancellation(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	base := t.TempDir()
	bin := filepath.Join(base, "bin")
	os.Mkdir(bin, 0700)
	os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nfor dest do :; done\nprintf partial > \"$dest/partial\"\nprintf 'Receiving objects: 1%% (1/100)\\r' >&2\nsleep 30\n"), 0700)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	body, _ := json.Marshal(map[string]string{"url": "file:///local-fixture/repo.git", "parent": base})
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, e.srv.URL+"/api/repositories/clone", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+testToken)
	r.Header.Set("Accept", "application/x-ndjson")
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	lines := bufio.NewScanner(response.Body)
	for lines.Scan() {
		if strings.Contains(lines.Text(), "1%") {
			cancel()
			break
		}
	}
	if ctx.Err() == nil {
		t.Fatal("no live git progress received")
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(base, "repo")); os.IsNotExist(err) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("cancelled HTTP clone retained partial checkout")
}
