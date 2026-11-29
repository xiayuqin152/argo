package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/paths"
)

// exportSweepEnv has the live workspaces "w*" and "wa" (a glob that would
// match the other one) and returns the exports root.
func exportSweepEnv(t *testing.T) (*env, string) {
	t.Helper()
	e := newEnv(t)
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom/workspaces.json"), fmt.Sprintf(
		`{"version":4,"projects":[{"id":"p1","name":"p","path":%q,"roots":[{"path":%q,"name":"home","kind":"folder"}]}],"workspaces":[{"id":"w*","projectId":"p1","name":"p"},{"id":"wa","projectId":"p1","name":"q"}]}`, e.home, e.home))
	root, err := paths.SessionExportsRoot()
	if err != nil {
		t.Fatal(err)
	}
	return e, root
}

// exportFile writes dir/name, aged by age.
func exportFile(t *testing.T, dir, name string, age time.Duration) {
	t.Helper()
	path := filepath.Join(dir, name)
	write(t, path, "会话")
	at := time.Now().Add(-age)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// BG485-01: deleting a workspace removes its exports directory, by literal
// id. A removal that fails does not fail the deletion; it is logged and
// the start-up sweep removes the directory later.
func TestDeleteWorkspaceRemovesItsExports(t *testing.T) {
	e, root := exportSweepEnv(t)
	for _, ws := range []string{"w*", "wa"} {
		exportFile(t, filepath.Join(root, ws), "会话.md", 0)
	}
	e.api(http.MethodDelete, "/api/workspaces/"+url.PathEscape("w*"), nil, nil)
	if got := strings.Join(names(t, root), " "); got != "wa" {
		t.Fatalf("exports after deleting w*: %q", got)
	}

	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	orig := removeExportsDir
	t.Cleanup(func() { removeExportsDir = orig })
	var removed []string
	removeExportsDir = func(dir string) error {
		removed = append(removed, dir)
		return errors.New("permission denied")
	}
	e.api(http.MethodDelete, "/api/workspaces/wa", nil, nil) // 200 although the removal failed
	if _, err := e.s.WS.Get("wa"); err == nil {
		t.Fatal("workspace kept after a failed exports removal")
	}
	if len(removed) != 1 || removed[0] != filepath.Join(root, "wa") {
		t.Fatalf("removed %q", removed)
	}
	if !strings.Contains(logged.String(), "permission denied") {
		t.Fatalf("failure not logged: %q", logged.String())
	}
	removeExportsDir = orig
	if err := e.s.SweepExports(); err != nil {
		t.Fatal(err)
	}
	if got := names(t, root); len(got) != 0 {
		t.Fatalf("start-up sweep left %q", got)
	}
}

// The start-up sweep removes the directories of workspaces that no longer
// exist and, in a live workspace's, only the files older than exportKeep.
// Symlinks are removed or left, never followed; a failed removal is
// retried by the next sweep; without the workspace list nothing goes.
func TestExportSweepAtStart(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	e, root := exportSweepEnv(t)
	exportFile(t, filepath.Join(root, "w*"), "old.md", exportKeep+time.Hour)
	exportFile(t, filepath.Join(root, "w*"), "new.md", exportKeep-time.Hour)
	exportFile(t, filepath.Join(root, "w?"), "new.md", 0) // gone workspace: removed whatever its age
	linked := filepath.Join(e.home, "linked")             // live "wa" is a symlink to it
	exportFile(t, linked, "old.md", exportKeep+time.Hour)
	if err := os.Symlink(linked, filepath.Join(root, "wa")); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(e.home, "target") // gone "gone" is a symlink to it
	exportFile(t, target, "old.md", exportKeep+time.Hour)
	if err := os.Symlink(target, filepath.Join(root, "gone")); err != nil {
		t.Fatal(err)
	}

	list := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom/workspaces.json")
	if err := os.Chmod(list, 0); err != nil {
		t.Fatal(err)
	}
	if err := e.s.SweepExports(); err == nil {
		t.Fatal("sweep without a workspace list reported success")
	}
	os.Chmod(list, 0600)
	if got := strings.Join(names(t, root), " "); got != "gone w* w? wa" {
		t.Fatalf("removed without a workspace list: %q", got)
	}

	orig := removeExportsDir
	t.Cleanup(func() { removeExportsDir = orig })
	removeExportsDir = func(dir string) error {
		if filepath.Dir(dir) != root {
			t.Errorf("removal outside the exports root: %s", dir)
		}
		return errors.New("busy")
	}
	if err := e.s.SweepExports(); err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("failed removal: %v", err)
	}
	removeExportsDir = orig
	if err := e.s.SweepExports(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(names(t, root), " "); got != "w* wa" {
		t.Fatalf("after the sweep: %q", got)
	}
	if got := strings.Join(names(t, filepath.Join(root, "w*")), " "); got != "new.md" {
		t.Fatalf("live workspace kept %q", got)
	}
	for _, dir := range []string{linked, target} {
		if got := strings.Join(names(t, dir), " "); got != "old.md" {
			t.Fatalf("symlink followed into %s: %q", dir, got)
		}
	}
}

// A workspace restored while the sweep runs, after it read the list, keeps
// its directory.
func TestExportSweepKeepsAWorkspaceRestoredMeanwhile(t *testing.T) {
	e, root := exportSweepEnv(t)
	for _, ws := range []string{"a", "b"} {
		exportFile(t, filepath.Join(root, ws), "会话.md", 0)
	}
	list := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom/workspaces.json")
	orig := removeExportsDir
	t.Cleanup(func() { removeExportsDir = orig })
	removeExportsDir = func(dir string) error {
		if filepath.Base(dir) == "a" { // "b" comes back now
			b, _ := os.ReadFile(list)
			var saved map[string]any
			if err := json.Unmarshal(b, &saved); err != nil {
				t.Fatal(err)
			}
			saved["workspaces"].([]any)[1].(map[string]any)["id"] = "b"
			updated, err := json.Marshal(saved)
			if err != nil {
				t.Fatal(err)
			}
			write(t, list, string(updated))
		}
		return orig(dir)
	}
	if err := e.s.SweepExports(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(names(t, root), " "); got != "b" {
		t.Fatalf("after the sweep: %q", got)
	}
}
