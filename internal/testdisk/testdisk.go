// Package testdisk provides real full-disk test fixtures on Linux.
// Tiny skips platforms without Linux user and mount namespaces.
package testdisk

import (
	"os"
	"testing"
)

// Fill writes into dir until the file system refuses.
func Fill(t *testing.T, dir string) {
	t.Helper()
	f, err := os.CreateTemp(dir, "fill-*")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	block := make([]byte, 4096)
	for {
		if _, err := f.Write(block); err != nil {
			return
		}
	}
}
