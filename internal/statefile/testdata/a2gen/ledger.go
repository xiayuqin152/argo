package ledger

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestA2Gen(t *testing.T) {
	out := os.Getenv("A2GEN_OUT")
	if out == "" {
		t.Skip("A2GEN_OUT unset")
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(out, "xdg-state"))
	at := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	if err := save(Ledger{Run: "20261104-100000-a1b2c3d4", Next: 3, Updated: at, Items: []Item{
		{ID: "1", Summary: "登录页报错", Status: StatusOpen, Created: at, Updated: at},
		{ID: "2", Summary: "补测试", Status: StatusDone, Evidence: "go test ./...", Created: at, Updated: at},
	}}); err != nil {
		t.Fatal(err)
	}
}
