package checkpoints

import (
	"os"
	"path/filepath"
	"testing"
)

func TestA2Gen(t *testing.T) {
	out := os.Getenv("A2GEN_OUT")
	if out == "" {
		t.Skip("A2GEN_OUT unset")
	}
	f := newFixture(t, Options{})
	keep := 7
	if _, err := f.svc.UpdateSettings(nil, &keep); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Create(f.ws.ID, TriggerManual, "改之前", ""); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(f.base, "state", "loom", "checkpoints")
	// The workspace id is random; the sample uses a fixed one.
	for rel, name := range map[string]string{"settings.json": "settings.json", filepath.Join("workspaces", f.ws.ID+".json"): filepath.Join("workspaces", "0123456789abcdef.json")} {
		b, err := os.ReadFile(filepath.Join(src, rel))
		if err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(out, "state", "checkpoints", name)
		os.MkdirAll(filepath.Dir(dst), 0700)
		if err := os.WriteFile(dst, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
}
