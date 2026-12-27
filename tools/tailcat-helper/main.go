// argo-tailcat is only a single-port transport. Secrets travel over private
// pipes, never argv or diagnostic logs. See docs/tailcat.md for the CLI tradeoff.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/tailscale/tailcat"
	"tailscale.com/wgengine/filter"
)

type config struct {
	Mode         string `json:"mode"`
	Address      string `json:"address,omitempty"`
	Port         int    `json:"port"`
	KeyFile      string `json:"keyFile,omitempty"`
	IPv6Loopback bool   `json:"ipv6Loopback,omitempty"`
}

func (c config) gatewayAddress() string {
	host := "127.0.0.1"
	if c.IPv6Loopback {
		host = "::1"
	}
	return net.JoinHostPort(host, strconv.Itoa(c.Port))
}

// Only these stage identifiers cross the diagnostic boundary. Upstream errors
// may contain connection addresses, so they never leave this process.
type stageError struct {
	stage string
	cause error
}

func (e *stageError) Error() string { return e.stage }
func stage(name string, err error) error {
	if err == nil {
		return nil
	}
	return &stageError{name, err}
}

type event struct {
	Port    int    `json:"port,omitempty"`
	Address string `json:"address,omitempty"`
	Path    string `json:"path,omitempty"`
	Error   string `json:"error,omitempty"`
}

func main() {
	log.SetOutput(io.Discard)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Stdin, os.Stdout); err != nil {
		code := "internal"
		var e *stageError
		if errors.As(err, &e) {
			code = e.stage
		}
		json.NewEncoder(os.Stdout).Encode(event{Error: code})
		os.Exit(1)
	}
}
func run(ctx context.Context, input io.Reader, output io.Writer) error {
	var cfg config
	dec := json.NewDecoder(io.LimitReader(input, 65536))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return stage("config", err)
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		return stage("config", errors.New("invalid port"))
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// EOF tears down only this child if its owner exits, including a crash.
	go func() { io.Copy(io.Discard, input); cancel() }()
	enc := json.NewEncoder(output)
	switch cfg.Mode {
	case "serve":
		if !filepath.IsAbs(cfg.KeyFile) {
			return stage("identity", errors.New("key path required"))
		}
		identity, err := loadKey(cfg.KeyFile)
		if err != nil {
			return stage("identity", err)
		}
		s := &tailcat.Server{Key: identity.Private, PresharedKey: identity.Public.PresharedKey, Logf: func(string, ...any) {}, ServedTCPPorts: []filter.PortRange{{First: uint16(cfg.Port), Last: uint16(cfg.Port)}}, ServedUDPPorts: []filter.PortRange{}}
		if len(identity.Public.Region) > 0 {
			s.Region = identity.Public.Region[0]
		} else {
			s.RegionID = identity.Public.RegionID
		}
		gatewayAddress := cfg.gatewayAddress()
		var flows connections
		s.OnTCP = func(port uint16) func(net.Conn) {
			if int(port) != cfg.Port {
				return nil
			}
			return func(c net.Conn) {
				if !flows.add(c) {
					c.Close()
					return
				}
				defer flows.remove(c)
				dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				up, err := (&net.Dialer{}).DialContext(dialCtx, "tcp", gatewayAddress)
				if err != nil {
					c.Close()
					return
				}
				flows.pipe(ctx, c, up)
			}
		}
		if err := s.Start(); err != nil {
			return stage("relay", err)
		}
		defer s.Close()
		defer flows.close()
		ci, err := tailcat.ParseAddr(s.TailcatAddr())
		if err != nil {
			return err
		}
		identity.Public = ci
		data, err := json.Marshal(identity)
		if err != nil {
			return stage("identity", err)
		}
		f, err := os.CreateTemp(filepath.Dir(cfg.KeyFile), ".identity-")
		if err != nil {
			return stage("identity", err)
		}
		defer os.Remove(f.Name())
		if _, err = f.Write(data); err != nil {
			f.Close()
			return stage("identity", err)
		}
		if err = f.Close(); err != nil {
			return stage("identity", err)
		}
		if err = os.Rename(f.Name(), cfg.KeyFile); err != nil {
			return stage("identity", err)
		}
		if err := enc.Encode(event{Address: string(s.TailcatAddr())}); err != nil {
			return err
		}
		<-ctx.Done()
		return nil
	case "forward":
		ci, err := tailcat.ParseAddr(tailcat.Addr(cfg.Address))
		if err != nil || ci.PresharedKey == (tailcat.PresharedKey{}) {
			return stage("credential", errors.New("PSK address required"))
		}
		cl := &tailcat.Client{Server: tailcat.Addr(cfg.Address), Logf: func(string, ...any) {}}
		defer cl.Close()
		probe, cancelProbe := context.WithTimeout(ctx, 15*time.Second)
		_, err = cl.Ping(probe)
		cancelProbe()
		if err != nil {
			return stage("relay", err)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return stage("listener", err)
		}
		defer ln.Close()
		var flows connections
		defer flows.close()
		go func() { <-ctx.Done(); ln.Close(); flows.close() }()
		path := "relay"
		probe, cancelProbe = context.WithTimeout(ctx, 2*time.Second)
		if p, err := cl.DiscoPing(probe); err == nil && p.Endpoint != "" {
			path = "direct"
		}
		cancelProbe()
		if err := enc.Encode(event{Port: ln.Addr().(*net.TCPAddr).Port, Path: path}); err != nil {
			return err
		}
		for {
			c, err := ln.Accept()
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
			if !flows.add(c) {
				c.Close()
				continue
			}
			go func() {
				defer flows.remove(c)
				dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				up, err := cl.DialTCPPort(dctx, uint16(cfg.Port))
				if err != nil {
					c.Close()
					return
				}
				flows.pipe(ctx, c, up)
			}()
		}
	default:
		return stage("config", errors.New("invalid mode"))
	}
}
func loadKey(path string) (*tailcat.PrivateKey, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return tailcat.NewPrivateKey(), nil
	}
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 {
		return nil, errors.New("private key permissions")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var k tailcat.PrivateKey
	if err = json.Unmarshal(b, &k); err != nil {
		return nil, err
	}
	if k.Private.IsZero() || k.Public.PresharedKey == (tailcat.PresharedKey{}) {
		return nil, errors.New("invalid identity")
	}
	return &k, nil
}

type connections struct {
	mu     sync.Mutex
	closed bool
	live   map[net.Conn]bool
}

func (c *connections) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	for conn := range c.live {
		conn.Close()
	}
}
func (c *connections) add(conn net.Conn) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	if c.live == nil {
		c.live = map[net.Conn]bool{}
	}
	c.live[conn] = true
	return true
}
func (c *connections) remove(conn net.Conn) { c.mu.Lock(); delete(c.live, conn); c.mu.Unlock() }
func (c *connections) pipe(ctx context.Context, a, b net.Conn) {
	if ctx.Err() != nil || !c.add(a) || !c.add(b) {
		a.Close()
		b.Close()
		c.remove(a)
		c.remove(b)
		return
	}
	defer c.remove(a)
	defer c.remove(b)

	tailcat.ProxyConns(a, b)
}
