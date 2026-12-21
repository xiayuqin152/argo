//go:build !linux

package testdisk

import "testing"

// Tiny requires Linux user and mount namespaces for a real tmpfs fixture.
func Tiny(t *testing.T, size string) string {
	t.Helper()
	t.Skip("testdisk.Tiny requires Linux user and mount namespaces")
	return ""
}

// RemountReadOnly requires Linux mount namespaces.
func RemountReadOnly(t *testing.T, dir string) {
	t.Helper()
	t.Skip("testdisk.RemountReadOnly requires Linux user and mount namespaces")
}
