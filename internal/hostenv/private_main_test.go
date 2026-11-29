package hostenv

import (
	"os"
	"testing"

	"loom/internal/testisolate"
)

// Tests exercise host directory discovery and environment scrubbing. Keep HOME and XDG private for the entire test process.
func TestMain(m *testing.M) { os.Exit(testisolate.Main(m.Run)) }
