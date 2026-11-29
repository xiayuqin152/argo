package hostres

import (
	"os"
	"testing"

	"loom/internal/testisolate"
)

// Tests exercise metrics persistence through statefile dependencies. Keep HOME and XDG private for the entire test process.
func TestMain(m *testing.M) { os.Exit(testisolate.Main(m.Run)) }
