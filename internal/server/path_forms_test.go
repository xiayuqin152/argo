package server

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

// Path spellings that differ only in presentation must all be resolved by the
// same scope: spaces, Chinese and emoji names, trailing slashes, symlinks and
// encoded traversal.
func TestPathFormsUseOneScope(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := filepath.Join(e.home, "工作区 with space 🚀")
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatal(err)
	}
	ws := e.workspace(root)
	files := map[string]string{
		"普通 文件.txt":   "plain",
		"emoji 🚀.txt": "emoji",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "普通 文件.txt"), filepath.Join(root, "link.txt")); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		path   string
		status int
	}{
		{"chinese space", filepath.Join(root, "普通 文件.txt"), 200},
		{"emoji", filepath.Join(root, "emoji 🚀.txt"), 200},
		{"trailing slash", filepath.Join(root, "emoji 🚀.txt") + string(os.PathSeparator), 200},
		{"symlink inside", filepath.Join(root, "link.txt"), 200},
		{"directory", root + string(os.PathSeparator), 403},
		{"encoded traversal", filepath.Join(root, "..", "home") + "/../../etc/passwd", 403},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := "/api/download?" + url.Values{"ws": {ws}, "path": {tc.path}}.Encode()
			if w := e.do(http.MethodGet, u, nil, bearer); w.Code != tc.status {
				t.Fatalf("%s: %d %s", tc.path, w.Code, w.Body)
			}
		})
	}
}
