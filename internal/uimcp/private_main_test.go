package uimcp

import (
	"os"
	"testing"

	"loom/internal/testisolate"
)

// The package exposes default-path settings writes. Keep HOME and XDG private for the entire test process.
func TestMain(m *testing.M) { os.Exit(testisolate.Main(m.Run)) }
