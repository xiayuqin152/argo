//go:build !linux

package testdisk

import "testing"

// Tiny requires Linux user and mount namespaces for a real tmpfs fixture.
func Tiny(t *testing.T, size string) string {
	t.Helper()
	t.Skip("testdisk.Tiny requires Linux user and mount namespaces")
	return ""
}
