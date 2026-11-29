// Command macsim runs the simulated Mac tunnel (internal/gateway/macsim)
// between a page and a real loomd gateway, with a network model in between,
// and serves a small control API so a browser probe can read its counters and
// inject faults. It is test tooling for measuring the cost of the Mac's path
// to a dev machine; run it inside tools/sandbox.sh, never against a live gateway.
//
//	macsim --code argo1:... --rtt 250ms --jitter 30ms --listen 127.0.0.1:3433 --ctl 127.0.0.1:3434
//
// Control API (GET): /info  /stats  /reset  /kill  /rtt?ms=N  /stall?on=1  /refuse?on=1
// /restart (stop the tunnel and start a new one on the same port, as a Mac reconnect does)
// /hello (block until the control stream said hello)
// /health?total=20&each=3 (Health.wait: probe /api/health until 200 or the total passes)
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"loom/internal/gateway"
	"loom/internal/gateway/macsim"
)

func main() {
	code := flag.String("code", "", "pairing code from `argo pair` (pairs once, then dials the gateway through the link)")
	device := flag.String("device", "", "paired device id (instead of --code)")
	token := flag.String("token", "", "device token (instead of --code)")
	gw := flag.String("gateway", "", "gateway address (with --device/--token)")
	fp := flag.String("fingerprint", "", "gateway certificate fingerprint (with --device/--token)")
	rtt := flag.Duration("rtt", 0, "round-trip time of the simulated network")
	jitter := flag.Duration("jitter", 0, "jitter of the simulated network")
	seed := flag.Int64("seed", 1, "jitter seed")
	listen := flag.String("listen", "127.0.0.1:0", "local port the page connects to")
	ctl := flag.String("ctl", "127.0.0.1:0", "control API address")
	pool := flag.Int("pool", 0, "idle streams to keep ready (0 = one stream per local connection, as today)")
	poolPar := flag.Int("pool-parallel", 0, "concurrent background opens of the pool (default 4)")
	tfo := flag.Bool("tfo", false, "model TCP Fast Open: the handshake round trip is not charged before the first bytes")
	flag.Parse()

	ctx := context.Background()
	var ep macsim.Endpoint
	var creds macsim.Creds
	switch {
	case *code != "":
		c, err := gateway.ParseCode(*code)
		fatal(err)
		creds, err = macsim.Pair(ctx, c, "macsim")
		fatal(err)
		ep = macsim.Endpoint{Addr: net.JoinHostPort(c.Host, strconv.Itoa(c.Port)), Fingerprint: c.Fingerprint}
	case *device != "" && *token != "" && *gw != "" && *fp != "":
		creds = macsim.Creds{Device: *device, Token: *token}
		ep = macsim.Endpoint{Addr: *gw, Fingerprint: *fp}
	default:
		fatal(fmt.Errorf("need --code, or --gateway --fingerprint --device --token"))
	}
	link, err := macsim.NewLink("127.0.0.1:0", ep.Addr, *rtt, *jitter, *seed)
	fatal(err)
	defer link.Close()
	link.SetFastOpen(*tfo)
	cfg := macsim.Config{
		Endpoint: macsim.Endpoint{Addr: link.Addr(), Fingerprint: ep.Fingerprint}, Creds: creds,
		Listen: *listen, Pool: *pool, PoolParallel: *poolPar,
		Logf: func(f string, a ...any) { fmt.Fprintf(os.Stderr, "macsim: "+f+"\n", a...) },
	}
	var mu sync.Mutex
	cur := macsim.New(cfg)
	fatal(cur.Start())
	tunnel := func() *macsim.Tunnel { mu.Lock(); defer mu.Unlock(); return cur }
	defer func() { tunnel().Close() }()

	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("/info", func(w http.ResponseWriter, r *http.Request) {
		c, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		if _, err := tunnel().WaitHello(c); err != nil {
			http.Error(w, err.Error(), 503)
			return
		}
		tok, err := tunnel().Token(c)
		if err != nil {
			http.Error(w, err.Error(), 503)
			return
		}
		reply(w, map[string]any{"tunnel": tunnel().Addr(), "token": tok, "rttMs": link.RTT().Milliseconds()})
	})
	mux.HandleFunc("/stats", func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]any{"tunnel": tunnel().Stats(), "link": map[string]any{
			"accepted": link.Accepted(), "dialed": link.Dialed(), "active": link.Active(), "peak": link.PeakActive()}})
	})
	mux.HandleFunc("/reset", func(w http.ResponseWriter, r *http.Request) { tunnel().Reset(); reply(w, "ok") })
	mux.HandleFunc("/kill", func(w http.ResponseWriter, r *http.Request) { reply(w, map[string]int{"killed": link.KillAll()}) })
	mux.HandleFunc("/rtt", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.URL.Query().Get("ms"))
		link.SetRTT(time.Duration(n) * time.Millisecond)
		reply(w, "ok")
	})
	mux.HandleFunc("/stall", func(w http.ResponseWriter, r *http.Request) {
		link.Stall(r.URL.Query().Get("on") == "1")
		reply(w, "ok")
	})
	mux.HandleFunc("/refuse", func(w http.ResponseWriter, r *http.Request) {
		link.RefuseNew(r.URL.Query().Get("on") == "1")
		reply(w, "ok")
	})
	mux.HandleFunc("/restart", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		addr := cur.Addr()
		cur.Close()
		link.KillAll() // the old tunnel's streams and the page's sockets end with it
		cfg.Listen = addr
		next := macsim.New(cfg)
		var err error
		for i := 0; i < 50; i++ {
			if err = next.Start(); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		cur = next
		reply(w, "ok")
	})
	mux.HandleFunc("/hello", func(w http.ResponseWriter, r *http.Request) {
		c, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		if _, err := tunnel().WaitHello(c); err != nil {
			http.Error(w, err.Error(), 503)
			return
		}
		reply(w, "ok")
	})
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		total := time.Duration(atoiDefault(r.URL.Query().Get("total"), 20)) * time.Second
		each := time.Duration(atoiDefault(r.URL.Query().Get("each"), 3)) * time.Second
		c, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		if _, err := tunnel().WaitHello(c); err != nil {
			http.Error(w, err.Error(), 503)
			return
		}
		tok, err := tunnel().Token(c)
		if err != nil {
			http.Error(w, err.Error(), 503)
			return
		}
		type attempt struct {
			AtMS float64 `json:"atMs"`
			MS   float64 `json:"ms"`
			Err  string  `json:"err,omitempty"`
		}
		var attempts []attempt
		start := time.Now()
		ok := false
		for time.Since(start) < total && !ok {
			a := attempt{AtMS: float64(time.Since(start).Microseconds()) / 1000}
			t0 := time.Now()
			err := healthOnce(tunnel().Addr(), tok, min(each, max(500*time.Millisecond, total-time.Since(start))))
			a.MS = float64(time.Since(t0).Microseconds()) / 1000
			if err != nil {
				a.Err = err.Error()
			}
			ok = err == nil
			attempts = append(attempts, a)
			if !ok {
				time.Sleep(300 * time.Millisecond)
			}
		}
		reply(w, map[string]any{"ok": ok, "ms": float64(time.Since(start).Microseconds()) / 1000, "attempts": attempts})
	})
	cl, err := net.Listen("tcp", *ctl)
	fatal(err)
	fmt.Printf("macsim tunnel=%s ctl=%s link=%s rtt=%v\n", tunnel().Addr(), cl.Addr(), link.Addr(), *rtt)
	go http.Serve(cl, mux)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
}

func atoiDefault(s string, d int) int {
	if n, err := strconv.Atoi(s); err == nil && n > 0 {
		return n
	}
	return d
}

// healthOnce is Health.probe: one GET /api/health with a hard deadline.
func healthOnce(addr, token string, timeout time.Duration) error {
	req, _ := http.NewRequest("GET", "http://"+addr+"/api/health", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: timeout, Transport: &http.Transport{DisableKeepAlives: true, Proxy: nil}}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return err
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

func fatal(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "macsim:", err)
		os.Exit(1)
	}
}
