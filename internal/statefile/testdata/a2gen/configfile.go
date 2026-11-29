package configfile

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestA2Gen(t *testing.T) {
	out := os.Getenv("A2GEN_OUT")
	if out == "" {
		t.Skip("A2GEN_OUT unset")
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(out, "xdg-config"))
	if err := Update(func(m map[string]json.RawMessage) error {
		m["gateway"] = json.RawMessage(`{"listen":"0.0.0.0:7443"}`)
		m["network"] = json.RawMessage(`{"mode":"direct"}`)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
