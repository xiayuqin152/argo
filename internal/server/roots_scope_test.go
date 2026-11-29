package server

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"loom/internal/events"
)

func TestRepeatedRootsKeepCompleteDirectoryNames(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	var roots []string
	for _, name := range []string{"a,b", "a", "b", "end ", "end"} {
		root := filepath.Join(e.home, name)
		if err := os.Mkdir(root, 0700); err != nil {
			t.Fatal(err)
		}
		roots = append(roots, root)
	}
	id := e.workspace(roots...)
	for _, selected := range [][]string{{roots[0]}, {roots[2], roots[0], roots[1], roots[2]}, {roots[3], roots[4]}} {
		query := url.Values{"ws": {id}, "roots": selected}.Encode()
		var rows []struct{ Root string }
		e.api(http.MethodGet, "/api/index/status?"+query, nil, &rows)
		var got []string
		for _, row := range rows {
			got = append(got, row.Root)
		}
		want := selected
		if len(selected) == 4 {
			want = selected[:3]
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("roots=%q selected %q, want %q", selected, got, want)
		}
		conn := e.feed(t, "watch", id, map[string]any{"roots": selected})
		var first map[string]any
		readJSON(t, conn, &first)
		if first["type"] != "git" || first["root"] != want[0] {
			t.Fatalf("watch roots=%q: first event %v, want git for %s", selected, first, want[0])
		}
		conn.Close(1000, "done")
	}
	for _, selected := range [][]string{{""}, {roots[0], ""}, {roots[0], "/foreign"}, {roots[0] + "/sub"}, {roots[1] + "," + roots[2] + ","}, {"relative"}} {
		query := url.Values{"ws": {id}, "roots": selected}.Encode()
		for _, endpoint := range []string{"/api/git/status", "/api/index/status"} {
			if res := e.do(http.MethodGet, endpoint+"?"+query, nil, bearer); res.Code != http.StatusForbidden {
				t.Fatalf("%s roots=%q: %d %s", endpoint, selected, res.Code, res.Body)
			}
		}
		window := e.window(t)
		window.Subscribe("watch", id, map[string]any{"roots": selected})
		if f := window.NextError("watch", 5*time.Second); f.Code != events.CodeForbidden {
			t.Fatalf("watch roots=%q: %+v", selected, f)
		}
	}
}
