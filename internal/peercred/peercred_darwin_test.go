//go:build darwin

package peercred

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestCheckXucredVersion(t *testing.T) {
	if err := checkXucred(&unix.Xucred{Version: xucredVersion, Uid: uint32(0)}); err != nil {
		t.Fatalf("current version refused: %v", err)
	}
	if err := checkXucred(&unix.Xucred{Version: xucredVersion + 1}); err == nil {
		t.Fatal("unknown xucred version accepted")
	}
	if err := checkXucred(nil); err == nil {
		t.Fatal("nil xucred accepted")
	}
}
