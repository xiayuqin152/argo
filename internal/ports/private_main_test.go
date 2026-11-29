package ports

import (
	"os"
	"testing"

	"loom/internal/testisolate"
)

// The integration test starts a ptyd with access to default paths. Keep HOME and XDG private for the entire test process.
func TestMain(m *testing.M) { os.Exit(testisolate.Main(m.Run)) }
