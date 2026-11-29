package worktreeguard

import (
	"os"
	"testing"

	"loom/internal/testisolate"
)

func TestMain(m *testing.M) {
	os.Exit(testisolate.Main(m.Run))
}
