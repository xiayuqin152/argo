package configfile

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"loom/internal/statefile/statefiletest"
)

// A2's config.json has no version: it upgrades to 1, every feature key
// reads back unchanged and the version field is not one of them.
func TestA2ConfigUpgradesAndReadsBack(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path, err := Path()
	if err != nil {
		t.Fatal(err)
	}
	raw := statefiletest.Install(t, "config/config.json", path)
	cfg, exists, err := Read()
	if err != nil || !exists || len(cfg) != 2 || compact(cfg["gateway"]) != `{"listen":"0.0.0.0:7443"}` || compact(cfg["network"]) != `{"mode":"direct"}` {
		t.Fatalf("read back %v %v %v", cfg, exists, err)
	}
	if !bytes.Equal(statefiletest.Read(t, path), raw) {
		t.Fatal("a read rewrote config.json")
	}
	if err := Update(func(m map[string]json.RawMessage) error { m["x"] = json.RawMessage(`1`); return nil }); err != nil {
		t.Fatal(err)
	}
	if cfg, _, _ := Read(); len(cfg) != 3 {
		t.Fatalf("after update %v", cfg)
	}
	// The first write lands version 1 and keeps the A2 bytes.
	if !strings.Contains(string(statefiletest.Read(t, path)), `"version": 1`) {
		t.Fatalf("not upgraded by the write: %s", statefiletest.Read(t, path))
	}
	if b := statefiletest.Siblings(t, path, ".pre-v1-"); len(b) != 1 || !bytes.Equal(statefiletest.Read(t, b[0]), raw) {
		t.Fatalf("backup %v", b)
	}
}

func compact(b []byte) string {
	var out bytes.Buffer
	json.Compact(&out, b) //nolint:errcheck
	return out.String()
}
