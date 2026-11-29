package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func TestA2Gen(t *testing.T) {
	out := os.Getenv("A2GEN_OUT")
	if out == "" {
		t.Skip("A2GEN_OUT unset")
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(out, "xdg-state"))
	id := "20261104-100000-a1b2c3d4"
	m := model.Manifest{Version: 1, ID: id, Created: time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC), CWD: "/work/repo-a",
		Profile: model.Profile{Name: "claude", Engine: "claude", Command: "claude"}, RootSessionID: "0f0e0d0c-0000-4000-8000-000000000001", WorkspaceID: "ws-1", Title: "修登录页"}
	if err := Create(m); err != nil {
		t.Fatal(err)
	}
	if err := Write(id, "binding.json", map[string]string{"session_id": "0f0e0d0c-0000-4000-8000-000000000002"}); err != nil {
		t.Fatal(err)
	}
}
