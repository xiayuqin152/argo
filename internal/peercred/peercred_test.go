//go:build linux || darwin

package peercred

import (
	"errors"
	"net"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

func TestCheckReadsKernelCredential(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	a := os.NewFile(uintptr(fds[0]), "peer-a")
	b := os.NewFile(uintptr(fds[1]), "peer-b")
	defer a.Close()
	defer b.Close()
	ca, err := net.FileConn(a)
	if err != nil {
		t.Fatal(err)
	}
	defer ca.Close()
	if _, err := net.FileConn(b); err != nil {
		t.Fatal(err)
	}
	conn, ok := ca.(*net.UnixConn)
	if !ok {
		t.Fatalf("FileConn returned %T", ca)
	}
	uid := os.Getuid()
	if err := Check(conn, uid); err != nil {
		t.Fatalf("own socket refused: %v", err)
	}
	if err := Check(conn, uid+1); !errors.Is(err, ErrForeign) {
		t.Fatalf("foreign uid: %v", err)
	}
	if err := Check(nil, uid); !errors.Is(err, ErrForeign) {
		t.Fatalf("nil connection: %v", err)
	}
}

func TestSameUID(t *testing.T) {
	uid := os.Getuid()
	if !SameUID(uint32(uid), uid) {
		t.Fatal("same uid refused")
	}
	if SameUID(uint32(uid+1), uid) || SameUID(0, uid) && uid != 0 {
		t.Fatal("foreign uid allowed")
	}
	if SameUID(uint32(uid), -1) {
		t.Fatal("negative expected uid allowed")
	}
}
