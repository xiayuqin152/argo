package iosscreenshottools

import (
	"os"
	"testing"

	"loom/internal/testisolate"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "ios-tool-test-helper" {
		os.Exit(toolTestHelper(os.Args[2:]))
	}
	os.Exit(testisolate.Main(m.Run))
}
