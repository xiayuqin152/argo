package gateway

import (
	"net"
	"strings"
	"testing"
	"time"
)

// The Mac sees only a connection that closes in its TLS handshake when the
// per-address pre-auth limit is hit; the gateway has to say why, once.
func TestRefusingATooBusyAddressIsLoggedOncePerWindow(t *testing.T) {
	e := newEnv(t, nil)
	var held []net.Conn
	defer func() {
		for _, h := range held {
			h.Close()
		}
	}()
	for i := 0; i < MaxHandshakesPerIP; i++ {
		conn, err := net.Dial("tcp", e.addr)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, conn)
	}
	time.Sleep(200 * time.Millisecond)
	for i := 0; i < 5; i++ {
		extra, err := net.Dial("tcp", e.addr)
		if err != nil {
			t.Fatal(err)
		}
		extra.SetReadDeadline(time.Now().Add(2 * time.Second))
		extra.Read(make([]byte, 1))
		extra.Close()
	}
	got := strings.Count(e.log.String(), "too many unauthenticated connections")
	if got != 1 {
		t.Fatalf("expected one log line for five refusals within ten seconds, got %d:\n%s", got, e.log.String())
	}
}
