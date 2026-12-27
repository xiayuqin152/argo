package ptyd

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestIdleServerExitsWhenSocketUnlinkedAndPreservesReplacementSocket(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "ptyd-v1.sock")
	srv := NewServer()
	srv.socketWatchInterval = 25 * time.Millisecond
	if err := srv.Listen(sock); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve() }()

	if err := os.Remove(sock); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sock, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("Serve returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		srv.Close()
		<-serveDone
		t.Fatal("idle ptyd did not exit after socket was unlinked/replaced")
	}

	if b, err := os.ReadFile(sock); err != nil || string(b) != "replacement" {
		t.Fatalf("replacement file at socket path was removed or altered: %q %v", b, err)
	}
}
