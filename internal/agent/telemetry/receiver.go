package telemetry

import (
	"compress/gzip"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/auth"
	"loom/internal/paths"
)

const maxExport = 8 << 20

type Receiver struct {
	listener net.Listener
	server   *http.Server
	mu       sync.Mutex // serializes appends, including concurrent exports for a run
}

// Listen binds only IPv4 loopback. Its selected port is runtime state, retained
// across serve restarts so agents in ptyd keep their working exporter endpoint.
// Tokens live in each run's private directory, never in global configuration.
func Listen() (*Receiver, error) {
	path, err := paths.State("otel-listen")
	if err != nil {
		return nil, err
	}
	addr := "127.0.0.1:0"
	b, err := os.ReadFile(path)
	if err == nil {
		addr = strings.TrimSpace(string(b))
		host, port, err := net.SplitHostPort(addr)
		n, portErr := strconv.ParseUint(port, 10, 16)
		if err != nil || host != "127.0.0.1" || portErr != nil || n == 0 {
			return nil, errors.New("invalid OTel loopback listener state")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := net.Listen("tcp4", addr)
	if err != nil && addr != "127.0.0.1:0" {
		// The port retained across restarts is gone: another process took it
		// while serve was down. Failing here would make serve retry forever
		// (the supervisor cannot fix a foreign listener); bind a fresh
		// loopback port and retain that instead. Agents still running in ptyd
		// keep the old endpoint and lose telemetry until they restart.
		log.Printf("OTel listener: %v; choosing a new loopback port", err)
		addr = "127.0.0.1:0"
		ln, err = net.Listen("tcp4", addr)
	}
	if err != nil {
		return nil, fmt.Errorf("OTel listener: %w", err)
	}
	if bound := ln.Addr().String(); bound != addr || addr == "127.0.0.1:0" {
		if err := saveAddress(path, bound); err != nil {
			ln.Close()
			return nil, err
		}
	}
	r := &Receiver{listener: ln}
	r.server = &http.Server{Handler: r, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
	go func() {
		if err := r.server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("OTel receiver: %v", err)
		}
	}()
	return r, nil
}

func saveAddress(path, addr string) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".otel-listen-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.WriteString(addr + "\n")
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (r *Receiver) Close() error {
	if r == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return errors.Join(r.server.Shutdown(ctx), r.server.Close())
}

func (r *Receiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if !auth.LocalHost(req.Host) || req.Header.Get("Origin") != "" {
		respondError(w, http.StatusForbidden, "OTel accepts local exporters only")
		return
	}
	if req.URL.Path != "/v1/logs" {
		respondError(w, http.StatusNotFound, "unknown OTLP signal")
		return
	}
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		respondError(w, http.StatusMethodNotAllowed, "OTLP requires POST")
		return
	}
	run, ok := authenticate(req.Header.Get("X-Loom-OTel"))
	if !ok {
		respondError(w, http.StatusUnauthorized, "invalid OTel session token")
		return
	}
	mediaType, _, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		respondError(w, http.StatusUnsupportedMediaType, "OTLP requires application/json")
		return
	}
	var body io.Reader = http.MaxBytesReader(w, req.Body, maxExport)
	switch req.Header.Get("Content-Encoding") {
	case "", "identity":
	case "gzip":
		gz, err := gzip.NewReader(body)
		if err != nil {
			respondError(w, http.StatusBadRequest, "invalid gzip")
			return
		}
		defer gz.Close()
		body = gz
	default:
		respondError(w, http.StatusUnsupportedMediaType, "unsupported OTLP encoding")
		return
	}
	b, err := io.ReadAll(io.LimitReader(body, maxExport+1))
	var tooBig *http.MaxBytesError
	if len(b) > maxExport || errors.As(err, &tooBig) {
		respondError(w, http.StatusRequestEntityTooLarge, "OTLP export exceeds 8 MiB")
		return
	}
	if err != nil {
		respondError(w, http.StatusBadRequest, "cannot read OTLP export")
		return
	}
	requests, err := parseLogs(b, time.Now().UTC())
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := r.append(run, requests); err != nil {
		// Do not return paths, raw events or credentials to the exporter.
		log.Printf("OTel run %s: %v", run, err)
		respondError(w, http.StatusInternalServerError, "cannot save OTel usage")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte("{}")) // ExportLogsServiceResponse with no partial rejection
}

func authenticate(header string) (string, bool) {
	parts := strings.Split(header, ".")
	if len(parts) != 3 || !auth.ValidToken(parts[2]) {
		return "", false
	}
	m, err := store.Manifest(parts[0])
	if err != nil || m.LaunchID != parts[1] {
		return "", false
	}
	dir, err := store.Dir(m.ID)
	if err != nil {
		return "", false
	}
	// Reading, rather than creating, is essential: unauthenticated requests
	// must not create or replace any run state.
	b, err := os.ReadFile(filepath.Join(dir, "otel-token"))
	if err != nil || subtle.ConstantTimeCompare([]byte(strings.TrimSpace(string(b))), []byte(parts[2])) != 1 {
		return "", false
	}
	return m.ID, true
}

func (r *Receiver) append(run string, requests []model.RequestUsage) error {
	if len(requests) == 0 {
		return nil
	}
	var b strings.Builder
	enc := json.NewEncoder(&b)
	for _, request := range requests {
		if err := enc.Encode(request); err != nil {
			return err
		}
	}
	dir, err := store.Dir(run)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	f, err := os.OpenFile(filepath.Join(dir, "otel.jsonl"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	_, writeErr := io.WriteString(f, b.String())
	return errors.Join(writeErr, f.Close())
}

func respondError(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	// OTLP failures use the google.rpc.Status JSON shape.
	rpcCode := 3 // INVALID_ARGUMENT
	switch code {
	case http.StatusUnauthorized:
		rpcCode = 16 // UNAUTHENTICATED
	case http.StatusForbidden:
		rpcCode = 7 // PERMISSION_DENIED
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		rpcCode = 12 // UNIMPLEMENTED
	case http.StatusRequestEntityTooLarge:
		rpcCode = 8 // RESOURCE_EXHAUSTED
	case http.StatusInternalServerError:
		rpcCode = 13 // INTERNAL
	}
	json.NewEncoder(w).Encode(map[string]any{"code": rpcCode, "message": message})
}
