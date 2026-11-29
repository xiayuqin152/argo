// Package acceptloop is the one Accept loop of loomd's listeners. A listener
// that is still open must never stop serving because one Accept failed: an
// fd shortage (EMFILE/ENFILE), an aborted handshake or any other temporary
// error is retried after a backoff. Only a closed listener ends the loop.
package acceptloop

import (
	"errors"
	"log"
	"net"
	"time"
)

const (
	minBackoff = 5 * time.Millisecond
	maxBackoff = time.Second
)

// Next accepts one connection. It returns an error only when ln is closed
// (errors.Is(err, net.ErrClosed)); every other failure is logged under name
// and retried with an exponential backoff.
func Next(ln net.Listener, name string) (net.Conn, error) {
	delay := time.Duration(0)
	for {
		c, err := ln.Accept()
		if err == nil {
			return c, nil
		}
		if errors.Is(err, net.ErrClosed) {
			return nil, err
		}
		if delay == 0 {
			delay = minBackoff
		} else if delay *= 2; delay > maxBackoff {
			delay = maxBackoff
		}
		log.Printf("%s: accept: %v; retrying in %v", name, err, delay)
		time.Sleep(delay)
	}
}
