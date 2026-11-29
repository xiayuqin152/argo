package clienv

import (
	"os"
	"testing"

	"loom/internal/testisolate"
)

// Scan and Apply read and write settings under the home directory. Keep HOME
// and XDG private for the entire test process.
func TestMain(m *testing.M) { os.Exit(testisolate.Main(m.Run)) }
