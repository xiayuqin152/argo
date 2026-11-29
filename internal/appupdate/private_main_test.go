package appupdate

import (
	"os"
	"testing"

	"loom/internal/testisolate"
)

// Publish writes under XDG_STATE_HOME; keep the package default HOME/XDG
// private so a test that forgets t.Setenv cannot touch the developer's state.
func TestMain(m *testing.M) {
	os.Exit(testisolate.Main(func() int { return m.Run() }))
}
