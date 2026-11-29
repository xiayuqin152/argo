package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
