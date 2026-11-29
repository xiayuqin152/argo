package vscode

import (
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"reflect"
	"testing"
)

func TestRepeatedRootsPreserveStoredIdentity(t *testing.T) {
	testEnv(t)
	dirs := mkdirs(t, t.TempDir(), "a,b", "a", "b", "end ", "end")
	var all []Root
	for _, dir := range dirs {
		all = append(all, Root{Path: dir, Name: filepath.Base(dir)})
	}
	legacy := Root{Path: dirs[1] + "/./", Name: "Saved dotted identity"}
	all = append(all, legacy)
	ts := newTestServer(t, Options{Roots: rootsOf(map[string][]Root{"w": all})})
	for i, selected := range [][]string{{dirs[0]}, {dirs[2], dirs[0], dirs[1]}, {dirs[3], dirs[4]}, {dirs[1]}, {legacy.Path}} {
		context := "root:" + selected[0]
		status, body, _ := ts.get("/api/vscode/url?" + url.Values{"ws": {"w"}, "context": {context}, "roots": selected, "frame": {fmt.Sprintf("roots-%d", i)}}.Encode())
		var response struct {
			Scope   string
			Folders []string
		}
		if err := json.Unmarshal(body, &response); status != 200 || err != nil {
			t.Fatalf("url: %d %s %v", status, body, err)
		}
		doc, _ := readWorkspaceFile(t, response.Scope)
		var paths []string
		var want []string
		for _, path := range selected {
			want = append(want, filepath.Clean(path))
		}
		for _, folder := range doc.Folders {
			paths = append(paths, folder.Path)
		}
		if !reflect.DeepEqual(paths, want) || !reflect.DeepEqual(response.Folders, paths) {
			t.Fatalf("selected=%q, native folders=%q, announced folders=%q", selected, paths, response.Folders)
		}
		bindings := ts.m.reg.lookup(fileKey(response.Scope))
		if len(bindings) != 1 || bindings[0].Context != context {
			t.Fatalf("lost stored context identity: %+v", bindings)
		}
		if len(selected) == 1 && selected[0] == legacy.Path && doc.Folders[0].Name != legacy.Name {
			t.Fatalf("lost legacy metadata: %+v", doc.Folders)
		}
		if len(selected) == 1 && selected[0] == dirs[1] && doc.Folders[0].Name != "a" {
			t.Fatalf("clean alias overrode exact stored identity: %+v", doc.Folders)
		}
	}
}
