package acceptloop

import (
	"errors"
	"net"
	"sync/atomic"
	"syscall"
	"testing"
)

// flaky fails the first n Accepts with err, then delegates.
type flaky struct {
	net.Listener
	n   atomic.Int32
	err error
}

func (f *flaky) Accept() (net.Conn, error) {
	if f.n.Add(-1) >= 0 {
		return nil, f.err
	}
	return f.Listener.Accept()
}

func TestNextSurvivesTemporaryErrors(t *testing.T) {
	for _, e := range []error{syscall.EMFILE, syscall.ENFILE, syscall.ECONNABORTED, errors.New("other")} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		f := &flaky{Listener: ln, err: e}
		f.n.Store(3)
		go func() {
			c, err := net.Dial("tcp", ln.Addr().String())
			if err == nil {
				defer c.Close()
			}
		}()
		c, err := Next(f, "test")
		if err != nil {
			t.Fatalf("%v: Next returned %v", e, err)
		}
		c.Close()
		ln.Close()
	}
}

func TestNextReturnsWhenClosed(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	ln.Close()
	if _, err := Next(ln, "test"); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("err = %v", err)
	}
}
