package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/ptyd"
)

// TM-14: one request answers every path token of a hovered terminal line, in
// order; a missing or refused path is null, never an error for the batch.
func TestStatsAnswersEveryPathInOrder(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := filepath.Join(e.home, "proj")
	other := filepath.Join(e.home, "other")
	write(t, filepath.Join(root, "a.go"), "package a\n")
	write(t, filepath.Join(root, "glob*name?[1].go"), "package g\n") // shell wildcards are plain characters
	write(t, filepath.Join(root, "中文.md"), "x")
	write(t, filepath.Join(other, "secret.go"), "package s\n")
	os.MkdirAll(filepath.Join(root, "dir"), 0o755)
	if err := os.Symlink(filepath.Join(root, "a.go"), filepath.Join(root, "link-in.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(other, "secret.go"), filepath.Join(root, "link-out.go")); err != nil {
		t.Fatal(err)
	}
	id := e.workspace(root)
	paths := []string{
		filepath.Join(root, "a.go"),
		filepath.Join(root, "missing.go"),
		filepath.Join(root, "glob*name?[1].go"),
		filepath.Join(root, "中文.md"),
		filepath.Join(root, "dir"),
		filepath.Join(root, "link-in.go"),
		filepath.Join(root, "link-out.go"),
		filepath.Join(other, "secret.go"),
		root + "/../other/secret.go",
		"relative.go",
		"",
	}
	qs := url.Values{"ws": {id}, "path": paths}
	w := e.do(http.MethodGet, "/api/stats?"+qs.Encode(), nil, bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("stats: %d %s", w.Code, w.Body)
	}
	var got struct {
		Items []*struct {
			Path string `json:"path"`
			Dir  bool   `json:"dir"`
		} `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := []string{"a.go", "", "glob*name?[1].go", "中文.md", "dir/", "link-in.go", "", "", "", "", ""}
	if len(got.Items) != len(want) {
		t.Fatalf("items %d, want %d: %s", len(got.Items), len(want), w.Body)
	}
	for i, it := range got.Items {
		name := ""
		if it != nil {
			name = strings.TrimPrefix(it.Path, root+"/")
			if it.Dir {
				name += "/"
			}
		}
		if name != want[i] {
			t.Errorf("item %d (%q) = %q, want %q", i, paths[i], name, want[i])
		}
	}
	// The single-path endpoint agrees on what is inside.
	if w := e.do(http.MethodGet, "/api/stat?ws="+id+"&path="+url.QueryEscape(filepath.Join(root, "glob*name?[1].go")), nil, bearer); w.Code != http.StatusOK {
		t.Fatalf("stat glob name: %d %s", w.Code, w.Body)
	}
}

func TestStatsRefusesABadRequest(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := filepath.Join(e.home, "proj")
	write(t, filepath.Join(root, "a.go"), "package a\n")
	id := e.workspace(root)
	many := url.Values{"ws": {id}}
	for i := 0; i <= maxStatPaths; i++ {
		many.Add("path", filepath.Join(root, "a.go"))
	}
	for name, target := range map[string]string{
		"no paths":   "/api/stats?ws=" + id,
		"too many":   "/api/stats?" + many.Encode(),
		"unknown ws": "/api/stats?ws=nope&path=" + url.QueryEscape(filepath.Join(root, "a.go")),
	} {
		if w := e.do(http.MethodGet, target, nil, bearer); w.Code < 400 {
			t.Errorf("%s: %d %s, want an error", name, w.Code, w.Body)
		}
	}
	if w := e.do(http.MethodGet, "/api/stats?ws="+id+"&path="+url.QueryEscape(filepath.Join(root, "a.go")), nil); w.Code != http.StatusUnauthorized {
		t.Errorf("no token: %d, want 401", w.Code)
	}
}

func TestStatsWithTerminalScope(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := filepath.Join(e.home, "proj")
	otherRoot := filepath.Join(e.home, "other-proj")
	worktree := filepath.Join(e.home, "worktrees", "task-wt")
	outside := filepath.Join(e.home, "outside")
	inFile := filepath.Join(root, "in.go")
	inDir := filepath.Join(root, "in-dir")
	wtFile := filepath.Join(worktree, "wt.go")
	wtDir := filepath.Join(worktree, "wt-dir")
	wtLink := filepath.Join(worktree, "wt-link.go")
	wtEscape := filepath.Join(worktree, "wt-escape.go")
	wtMissing := filepath.Join(worktree, "missing.go")
	wtUnreadable := filepath.Join(worktree, "unreadable.go")
	secretFile := filepath.Join(outside, "secret.go")
	wtTraversal := worktree + "/../../outside/secret.go"
	if filepath.Clean(wtTraversal) != secretFile {
		t.Fatalf("wtTraversal clean = %q, want %q", filepath.Clean(wtTraversal), secretFile)
	}
	write(t, inFile, "package in\n")
	if err := os.MkdirAll(inDir, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(otherRoot, "other.go"), "package other\n")
	write(t, wtFile, "package wt\n")
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, wtUnreadable, "package unreadable\n")
	if err := os.Chmod(wtUnreadable, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(wtUnreadable, 0o600) })
	write(t, secretFile, "package secret\n")
	if err := os.Symlink(wtFile, wtLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretFile, wtEscape); err != nil {
		t.Fatal(err)
	}
	tempDir, err := os.MkdirTemp("/tmp", "argo-stats-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(tempDir) })
	if realTempDir, err := filepath.EvalSymlinks(tempDir); err == nil {
		tempDir = realTempDir
	}
	tempFile := filepath.Join(tempDir, "report.txt")
	write(t, tempFile, "ok\n")
	tempLinked := filepath.Join(tempDir, "linked.txt")
	write(t, tempLinked, "linked\n")
	if err := os.Link(tempLinked, filepath.Join(tempDir, "linked-alias.txt")); err != nil {
		t.Fatal(err)
	}
	tempUnreadable := filepath.Join(tempDir, "unreadable.txt")
	write(t, tempUnreadable, "unreadable\n")
	if err := os.Chmod(tempUnreadable, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(tempUnreadable, 0o600) })

	ws := e.workspace(root)
	otherWS := e.workspace(otherRoot)

	createTerm := func(wsID, cwd string, agent bool, printed ...string) ptyd.Info {
		t.Helper()
		cmd := append([]string{"/bin/sh", "-c", `for p in "$@"; do printf '%s\n' "$p"; done; sleep 30`, "sh"}, printed...)
		spec := ptyd.CreateSpec{
			WS:      wsID,
			CWD:     cwd,
			Command: cmd,
		}
		if agent {
			spec.Agent = json.RawMessage(`{"run":"stats-test-run","engine":"claude"}`)
		}
		info, err := e.s.PTY.Create(spec)
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	agentTerm := createTerm(ws, worktree, true, tempFile, tempLinked, tempUnreadable)
	deadline := time.Now().Add(3 * time.Second)
	for _, wantPath := range []string{tempFile, tempLinked, tempUnreadable} {
		for {
			ok, err := e.s.PTY.FileInRecentOutput(agentTerm.ID, wantPath)
			if err != nil {
				t.Fatal(err)
			}
			if ok {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("PTY did not record recent output path %q", wantPath)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	shellTerm := createTerm(ws, worktree, false, "plain")
	otherTerm := createTerm(otherWS, worktree, true, tempFile)

	type statRespItem struct {
		Path  string `json:"path"`
		Dir   bool   `json:"dir"`
		Size  int64  `json:"size"`
		Stamp string `json:"stamp"`
	}
	probe := func(terminal string, paths []string) []*statRespItem {
		t.Helper()
		qs := url.Values{"ws": {ws}, "path": paths}
		if terminal != "" {
			qs.Set("terminal", terminal)
		}
		w := e.do(http.MethodGet, "/api/stats?"+qs.Encode(), nil, bearer)
		if w.Code != http.StatusOK {
			t.Fatalf("stats terminal=%q: %d %s", terminal, w.Code, w.Body)
		}
		var got struct {
			Items []*statRespItem `json:"items"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if len(got.Items) != len(paths) {
			t.Fatalf("items len = %d, want %d", len(got.Items), len(paths))
		}
		return got.Items
	}

	wtReal, err := filepath.EvalSymlinks(wtFile)
	if err != nil {
		t.Fatal(err)
	}
	tempReal, err := filepath.EvalSymlinks(tempFile)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Valid Agent terminal in ws widens misses to worktree regular files
	// and recent-output temp files, while keeping worktree dirs and outside paths null.
	paths := []string{
		inFile,      // 0: in-workspace file
		inDir,       // 1: in-workspace directory (preserved)
		wtFile,      // 2: out-of-workspace worktree regular file -> hit
		wtDir,       // 3: out-of-workspace worktree directory -> null
		wtLink,      // 4: symlink inside worktree to worktree file -> hit
		wtEscape,    // 5: symlink escaping worktree -> null
		wtMissing,   // 6: missing file in worktree -> null
		secretFile,  // 7: outside scope -> null
		"/etc/hosts", // 8: arbitrary system path -> null
		tempFile,    // 9: recent-output temp file -> hit
		tempLinked,  // 10: multi-link hardlink under /tmp (Nlink > 1) -> null
		wtTraversal, // 11: worktree .. traversal -> null
	}
	got := probe(agentTerm.ID, paths)
	if got[0] == nil || got[0].Dir || got[0].Stamp == "" {
		t.Fatalf("in-workspace file = %+v", got[0])
	}
	if got[1] == nil || !got[1].Dir {
		t.Fatalf("in-workspace dir = %+v", got[1])
	}
	if got[2] == nil || got[2].Dir || got[2].Path != wtReal || got[2].Stamp == "" {
		t.Fatalf("worktree file = %+v, want path=%q", got[2], wtReal)
	}
	if got[3] != nil {
		t.Fatalf("worktree dir should be null, got %+v", got[3])
	}
	if got[4] == nil || got[4].Dir || got[4].Path != wtReal {
		t.Fatalf("worktree internal symlink = %+v, want path=%q", got[4], wtReal)
	}
	for _, idx := range []int{5, 6, 7, 8, 10, 11} {
		if got[idx] != nil {
			t.Errorf("path[%d] (%q) should be null, got %+v", idx, paths[idx], got[idx])
		}
	}
	if got[9] == nil || got[9].Dir || got[9].Path != tempReal || got[9].Stamp == "" {
		t.Fatalf("recent temp file = %+v, want path=%q", got[9], tempReal)
	}

	// Unreadable (0000) out-of-workspace files (worktree and recent temp) are
	// null when non-root because statInScope opens with O_RDONLY|O_NOFOLLOW.
	if os.Geteuid() != 0 {
		unreadable := probe(agentTerm.ID, []string{wtUnreadable, tempUnreadable})
		if unreadable[0] != nil {
			t.Errorf("unreadable worktree file should be null, got %+v", unreadable[0])
		}
		if unreadable[1] != nil {
			t.Errorf("unreadable recent temp file should be null, got %+v", unreadable[1])
		}
	}

	// 2. Without terminal, unknown terminal, cross-workspace terminal, and plain
	// shell terminal all keep HTTP 200 and return null for out-of-workspace worktree files.
	for name, termID := range map[string]string{
		"no terminal":     "",
		"unknown":         "no-such-terminal",
		"cross-workspace": otherTerm.ID,
		"plain shell":     shellTerm.ID,
	} {
		items := probe(termID, []string{inFile, inDir, wtFile, tempFile})
		if items[0] == nil || items[1] == nil || !items[1].Dir {
			t.Errorf("%s: workspace paths failed: %+v", name, items[:2])
		}
		if items[2] != nil || items[3] != nil {
			t.Errorf("%s: out-of-workspace paths should be null, got wt=%+v temp=%+v", name, items[2], items[3])
		}
	}
}
