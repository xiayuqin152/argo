package install

import (
	"io"
	"os"
	"testing"

	"loom/internal/testisolate"
)

func TestMain(m *testing.M) {
	// A copy of this test binary stands in for an installed loomd: the hook
	// integration test appends the observer plugin's command to this file.
	if dest := os.Getenv("LOOM_TEST_HOOK_DEST"); dest != "" && len(os.Args) > 1 && os.Args[1] == "hook" {
		body, err := io.ReadAll(os.Stdin)
		if err != nil {
			os.Exit(2)
		}
		f, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			os.Exit(2)
		}
		if _, err := f.Write(append(body, '\n')); err != nil {
			f.Close()
			os.Exit(2)
		}
		if err := f.Close(); err != nil {
			os.Exit(2)
		}
		os.Exit(0)
	}
	// Concurrent-install helpers deliberately share the parent's private store.
	if os.Getenv("LOOM_INSTALL_TEST_CHILD") == "1" {
		os.Exit(testisolate.Helper(m.Run))
	}

	os.Exit(testisolate.Main(m.Run))
}
