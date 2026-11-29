package procsig

import (
	"os"
	"testing"

	"loom/internal/testisolate"
)

func TestMain(m *testing.M) {
	if os.Getenv("PROCSIG_TEST_HELPER") == "1" {
		os.Exit(m.Run())
	}
	os.Exit(testisolate.Main(m.Run))
}
