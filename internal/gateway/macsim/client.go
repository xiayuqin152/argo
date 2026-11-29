package macsim

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"

	"loom/internal/gateway"
)

// Endpoint is a gateway and the certificate fingerprint pinned for it.
type Endpoint struct {
	Addr        string
	Fingerprint string
}

// Creds is a paired device.
type Creds struct {
	Device string
	Token  string
}

// OpenError says where opening a stream failed, in the Mac's own terms:
// Phase is tcp, tls, header or reply; Code is the gateway's refusal code.
type OpenError struct {
	Phase string
	Code  string
	Err   error
}

func (e *OpenError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("%s: refused (%s): %v", e.Phase, e.Code, e.Err)
	}
	return fmt.Sprintf("%s: %v", e.Phase, e.Err)
}

func (e *OpenError) Unwrap() error { return e.Err }

// Fatal is what the Mac treats as "pair again": reconnecting cannot fix it.
func (e *OpenError) Fatal() bool { return e.Code == gateway.CodeAuth || e.Phase == "pin" }

// OpenTiming is where the time of one open went.
type OpenTiming struct {
	TCP, TLS, Reply, Total time.Duration
}

// Stream is one authenticated gateway stream: its TLS connection, with the
// bytes that followed the reply line still readable.
type Stream struct {
	*tls.Conn
	R      *bufio.Reader
	Reply  map[string]any
	Timing OpenTiming
}

func (s *Stream) Read(p []byte) (int, error) { return s.R.Read(p) }

// Alive reports whether an idle stream is still usable: the gateway says
// nothing on a stream nobody wrote to, so a read that returns anything but a
// timeout means it was closed (idle limit, restart, revoke) or reset.
func (s *Stream) Alive() bool {
	if s.R.Buffered() > 0 {
		return false
	}
	s.Conn.SetReadDeadline(time.Now().Add(time.Millisecond))
	_, err := s.R.Peek(1)
	s.Conn.SetReadDeadline(time.Time{})
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// OpenTimeout is the Mac's bound on opening one stream (StreamOpener).
const OpenTimeout = 10 * time.Second

func tlsConfig(fp string, cache tls.ClientSessionCache, pinFailed *bool) *tls.Config {
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		MaxVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, // self-signed; pinned below like the Mac does
		ClientSessionCache: cache,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || gateway.Fingerprint(cs.PeerCertificates[0].Raw) != fp {
				*pinFailed = true
				return errors.New("certificate fingerprint changed")
			}
			return nil
		},
	}
}

// Open dials the gateway, sends the header and reads the reply line, all
// within timeout: what StreamOpener.open does. header carries op fields; v,
// device and token are filled in.
func Open(ctx context.Context, ep Endpoint, cr Creds, header map[string]any, timeout time.Duration,
	cache tls.ClientSessionCache, dial func(ctx context.Context, addr string) (net.Conn, error)) (*Stream, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	var tm OpenTiming
	if dial == nil {
		dial = func(ctx context.Context, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", addr)
		}
	}
	raw, err := dial(ctx, ep.Addr)
	if err != nil {
		return nil, &OpenError{Phase: "tcp", Err: err}
	}
	tm.TCP = time.Since(start)
	var pinFailed bool
	conn := tls.Client(raw, tlsConfig(ep.Fingerprint, cache, &pinFailed))
	if err := conn.HandshakeContext(ctx); err != nil {
		raw.Close()
		phase := "tls"
		if pinFailed {
			phase = "pin"
		}
		return nil, &OpenError{Phase: phase, Err: err}
	}
	tm.TLS = time.Since(start) - tm.TCP
	h := map[string]any{"v": gateway.Protocol, "device": cr.Device, "token": cr.Token}
	for k, v := range header {
		h[k] = v
	}
	line, _ := json.Marshal(h)
	conn.SetDeadline(start.Add(timeout))
	if _, err := conn.Write(append(line, '\n')); err != nil {
		conn.Close()
		return nil, &OpenError{Phase: "header", Err: err}
	}
	r := bufio.NewReaderSize(conn, 16<<10)
	reply, err := r.ReadBytes('\n')
	if err != nil {
		conn.Close()
		return nil, &OpenError{Phase: "reply", Err: err}
	}
	var m map[string]any
	if err := json.Unmarshal(reply, &m); err != nil {
		conn.Close()
		return nil, &OpenError{Phase: "reply", Err: err}
	}
	tm.Total = time.Since(start)
	tm.Reply = tm.Total - tm.TCP - tm.TLS
	conn.SetDeadline(time.Time{})
	if ok, _ := m["ok"].(bool); !ok {
		conn.Close()
		code, _ := m["code"].(string)
		msg, _ := m["error"].(string)
		return nil, &OpenError{Phase: "reply", Code: code, Err: errors.New(msg)}
	}
	return &Stream{Conn: conn, R: r, Reply: m, Timing: tm}, nil
}

// Pair uses a pairing code from `loomd pair` and returns the device it got.
func Pair(ctx context.Context, code gateway.Code, name string) (Creds, error) {
	ep := Endpoint{Addr: net.JoinHostPort(code.Host, fmt.Sprint(code.Port)), Fingerprint: code.Fingerprint}
	s, err := Open(ctx, ep, Creds{}, map[string]any{"op": "pair", "secret": code.Secret, "name": name}, 15*time.Second, nil, nil)
	if err != nil {
		return Creds{}, err
	}
	defer s.Close()
	dev, _ := s.Reply["device"].(string)
	tok, _ := s.Reply["token"].(string)
	if dev == "" || tok == "" {
		return Creds{}, errors.New("pair reply without device credentials")
	}
	return Creds{Device: dev, Token: tok}, nil
}
