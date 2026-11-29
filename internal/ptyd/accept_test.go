package ptyd

import (
	"net"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type emfileListener struct {
	net.Listener
	left atomic.Int32
}

func (l *emfileListener) Accept() (net.Conn, error) {
	if l.left.Add(-1) >= 0 {
		return nil, syscall.EMFILE
	}
	return l.Listener.Accept()
}

// 审计 #2：accept 出错时 Serve 不能返回（返回会让 ptyd 进程退出、终端全丢）。
func TestServeSurvivesAcceptErrors(t *testing.T) {
	t.Parallel()
	socket := filepath.Join(shortTemp(t), "state", SocketName)
	s := NewServer()
	if err := s.Listen(socket); err != nil {
		t.Fatal(err)
	}
	wrapped := &emfileListener{Listener: s.listener}
	wrapped.left.Store(5)
	s.listener = wrapped
	served := make(chan error, 1)
	go func() { served <- s.Serve() }()
	defer s.Close()
	c := &Client{Socket: socket}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := c.Ping(); err == nil {
			break
		}
		select {
		case err := <-served:
			t.Fatalf("Serve returned after accept errors: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("ptyd never answered after EMFILE")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
