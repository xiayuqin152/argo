package vscode

import (
	"loom/internal/workspace/workspacetest"
	"net/http"
	"path/filepath"
	"testing"

	"loom/internal/review"
	"loom/internal/workspace"
)

// The integration build's reviewE2E (see review_e2e_test.go): a real
// internal/review service over a throwaway workspace store.
func init() {
	reviewE2E = func(t *testing.T, roots []Root, _ string) (string, http.Handler, func(id, cli, body string) error) {
		var rs []workspace.Root
		for _, r := range roots {
			rs = append(rs, workspace.Root{Path: r.Path, Name: r.Name, Kind: "repo"})
		}
		st := workspace.OpenAt(filepath.Join(t.TempDir(), "workspaces.json"))
		ws, err := workspacetest.Create(st, "e2e", rs)
		if err != nil {
			t.Fatal(err)
		}
		svc, err := review.New(st, "")
		if err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		svc.Register(mux)
		reply := func(id, cli, body string) error { _, err := svc.Notes.Reply(id, "agent:e2e", cli, body); return err }
		return ws.ID, mux, reply
	}
}
