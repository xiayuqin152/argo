package gateway

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime/pprof"
	"testing"
	"time"
)

func TestPipeContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a, client := net.Pipe()
	b, upstream := net.Pipe()
	defer client.Close()
	defer upstream.Close()
	done := make(chan struct{})
	go func() {
		Pipe(ctx, a, b)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		client.Close()
		upstream.Close()
		<-done
		t.Fatal("cancelled pipe kept reading its connections")
	}
	for _, conn := range []net.Conn{client, upstream} {
		if _, err := conn.Read(make([]byte, 1)); err != io.EOF {
			t.Errorf("peer after cancellation: %v, want EOF", err)
		}
	}
}

func TestPipeCopyErrorClosesUpstream(t *testing.T) {
	pair := func() (net.Conn, net.Conn) {
		listener := listen(t)
		client, err := net.Dial("tcp", listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { client.Close() })
		server, err := listener.Accept()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { server.Close() })
		return client, server
	}
	a, client := pair()
	b, upstream := pair()
	done := make(chan struct{})
	go func() {
		Pipe(context.Background(), a, b)
		close(done)
	}()
	a.Close() // a failed reader must cancel b's still-open response
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		client.Close()
		upstream.Close()
		<-done
		t.Fatal("copy error kept reading its upstream")
	}
	upstream.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := upstream.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("upstream after copy error: %v, want EOF", err)
	}
}

func TestGatewayHalfCloseKeepsUpstreamResponse(t *testing.T) {
	upstream := listen(t)
	done := make(chan error, 1)
	go func() {
		conn, err := upstream.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		request, err := io.ReadAll(conn)
		if err == nil && string(request) != "request" {
			err = fmt.Errorf("request after EOF: %q", request)
		}
		if err == nil {
			_, err = io.WriteString(conn, "response-after-eof")
		}
		done <- err
	}()
	t.Cleanup(func() {
		upstream.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Error("private upstream:", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("private half-close upstream did not exit")
		}
	})
	e := newEnv(t, nil)
	c := e.pair()
	o := c.mustOpen(map[string]any{"op": "connect", "host": "127.0.0.1", "port": upstream.Addr().(*net.TCPAddr).Port})
	o.conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(o, "request"); err != nil {
		t.Fatal(err)
	}
	if err := o.conn.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	response, err := io.ReadAll(o)
	if err != nil || string(response) != "response-after-eof" {
		t.Fatalf("response after request EOF: %q %v", response, err)
	}
}

// An upgraded HTTP connection may keep its response open after the request
// half-closes. Gateway shutdown must cancel that connection rather than wait
// for its upstream to finish voluntarily.
func TestGatewayCloseCancelsOpenTunnels(t *testing.T) {
	for _, mode := range []string{"http", "warm", "connect"} {
		t.Run(mode, func(t *testing.T) {
			upstream, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer upstream.Close()
			release := make(chan struct{})
			upstreamDone := make(chan error, 1)
			requestEnded := make(chan struct{})
			go func() {
				conn, err := upstream.Accept()
				if err != nil {
					upstreamDone <- err
					return
				}
				defer conn.Close()
				reader := bufio.NewReader(conn)
				if _, err := http.ReadRequest(reader); err != nil {
					upstreamDone <- err
					return
				}
				if _, err := io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n"); err != nil {
					upstreamDone <- err
					return
				}
				_, err = io.Copy(io.Discard, reader)
				close(requestEnded)
				// Keep the other direction alive even after the request's EOF.
				<-release
				upstreamDone <- err
			}()

			e := newEnv(t, func(o *Options) { o.API = upstream.Addr().String() })
			c := e.pair()
			header := map[string]any{"op": "http", "warm": mode == "warm"}
			if mode == "connect" {
				header = map[string]any{"op": "connect", "host": "127.0.0.1", "port": upstream.Addr().(*net.TCPAddr).Port}
			}
			o := c.mustOpen(header)
			var closing chan error
			defer func() {
				close(release)
				o.conn.Close()
				select {
				case err := <-upstreamDone:
					if err != nil {
						t.Error("private upstream:", err)
					}
				case <-time.After(5 * time.Second):
					t.Error("private upstream did not exit")
				}
				if closing != nil {
					select {
					case <-closing:
					case <-time.After(5 * time.Second):
						t.Error("gateway did not exit after the private upstream closed")
					}
				}
			}()
			if _, err := fmt.Fprint(o, "GET /socket HTTP/1.1\r\nHost: localhost\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n"); err != nil {
				t.Fatal(err)
			}
			if response, err := http.ReadResponse(o.r, nil); err != nil || response.StatusCode != http.StatusSwitchingProtocols {
				t.Fatalf("upgrade response: %v %v", response, err)
			}
			closing = make(chan error, 1)
			go func() { closing <- e.g.Close() }()
			select {
			case <-requestEnded:
			case <-time.After(5 * time.Second):
				t.Fatal("gateway did not close its upstream request")
			}
			select {
			case err := <-closing:
				closing = nil
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				var stacks bytes.Buffer
				pprof.Lookup("goroutine").WriteTo(&stacks, 2)
				t.Fatalf("gateway shutdown is waiting for the open upstream response:\n%s", &stacks)
			}
		})
	}
}
