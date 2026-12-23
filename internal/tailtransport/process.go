// Package tailtransport owns a single-port Tailcat helper. Gateway TLS and
// device authentication remain end-to-end; this package never decodes them.
package tailtransport

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

type Config struct {
	Mode         string `json:"mode"`
	Address      string `json:"address,omitempty"`
	Port         int    `json:"port"`
	KeyFile      string `json:"keyFile,omitempty"`
	IPv6Loopback bool   `json:"ipv6Loopback,omitempty"` // serve only
}
type Ready struct {
	Port    int    `json:"port,omitempty"`
	Address string `json:"address,omitempty"`
	Path    string `json:"path,omitempty"`
	Error   string `json:"error,omitempty"`
}

// Child never includes helper output or configuration in diagnostics.
type Child struct {
	cmd   *exec.Cmd
	input io.WriteCloser
	done  chan struct{}
	once  sync.Once
}

func Start(ctx context.Context, executable string, cfg Config) (*Child, Ready, error) {
	c := &Child{cmd: exec.Command(executable), done: make(chan struct{})}
	var err error
	c.input, err = c.cmd.StdinPipe()
	if err != nil {
		return nil, Ready{}, errors.New("Tailcat input unavailable")
	}
	out, writeEnd, err := os.Pipe()
	if err != nil {
		c.input.Close()
		return nil, Ready{}, errors.New("Tailcat output unavailable")
	}
	c.cmd.Stdout = writeEnd
	if err = c.cmd.Start(); err != nil {
		writeEnd.Close()
		c.input.Close()
		out.Close()
		return nil, Ready{}, errors.New("Tailcat helper could not start")
	}
	writeEnd.Close()
	go func() { c.cmd.Wait(); close(c.done) }()
	fail := func() (*Child, Ready, error) {
		c.Close()
		return nil, Ready{}, errors.New("Tailcat helper failed or startup timed out; retry explicitly")
	}
	if err = json.NewEncoder(c.input).Encode(cfg); err != nil {
		// The scanner only takes ownership after configuration succeeds.
		out.Close()
		return fail()
	}
	ready := make(chan Ready, 1)
	go func() {
		defer out.Close()
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 4096), 65536)
		var r Ready
		if !sc.Scan() {
			r.Error = "invalid readiness"
		} else if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			r = Ready{Error: "invalid readiness"}
		}
		ready <- r
		io.Copy(io.Discard, out)
	}()
	timer := time.NewTimer(40 * time.Second)
	defer timer.Stop()
	select {
	case r := <-ready:
		if r.Error != "" || (cfg.Mode == "serve" && r.Address == "") || (cfg.Mode == "forward" && (r.Port < 1 || r.Port > 65535)) {
			c.Close()
			return nil, Ready{}, helperError(r.Error)
		}
		return c, r, nil
	case <-ctx.Done():
		return fail()
	case <-timer.C:
		return fail()
	}
}
func (c *Child) Done() <-chan struct{} { return c.done }
func (c *Child) Close() {
	c.once.Do(func() {
		c.input.Close()
		select {
		case <-c.done:
			return
		case <-time.After(2 * time.Second):
		}
		c.cmd.Process.Kill()
		<-c.done
	})
}

// Never return untrusted/raw helper output, even if it resembles an error.
func helperError(code string) error {
	switch code {
	case "relay":
		return errors.New("Tailcat relay unreachable; check development-machine internet/DERP access and retry")
	case "identity":
		return errors.New("Tailcat identity could not be loaded or saved; check owner-only gateway/tailcat directory")
	case "credential":
		return errors.New("Tailcat credential is invalid; obtain a new connection code")
	case "listener":
		return errors.New("Tailcat loopback listener failed")
	case "config":
		return errors.New("Tailcat helper configuration/version mismatch")
	default:
		return errors.New("Tailcat helper failed or returned invalid readiness; retry explicitly")
	}
}
