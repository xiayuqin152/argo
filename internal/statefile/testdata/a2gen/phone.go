package phone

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
	l := Layout{State: filepath.Join(out, "state", "phone")}
	if err := l.SaveSettings(Settings{AgentTools: false}); err != nil {
		t.Fatal(err)
	}
}
