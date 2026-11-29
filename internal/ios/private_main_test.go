package ios

import (
	"os"
	"testing"

	"loom/internal/testisolate"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "ios-rsd-test-helper" {
		os.Exit(rsdScreenshotTestProcess(os.Args[2:]))
	}
	os.Exit(testisolate.Main(m.Run))
}
