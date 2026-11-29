package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/argocli"
	"loom/internal/control"
	"loom/internal/rgdist/rgtest"
	"loom/internal/testisolate"
)

// End-filtered body searches rebuild their result from a map on every page.
// Duplicate native IDs must retain the same physical-source order as the list.
func TestVaultEndedSourcePaging(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	s.Token = testToken
	root := sessionRoot(t, &env{home: home}, "ended-source-pages")
	const id = "shared-ended-source"
	for i := range 9 {
		p := writeClaudeSession(t, home, filepath.Join(root, fmt.Sprint(i)), id, "SOURCEPAGINGNEEDLE", "synthetic")
		if err := os.Chtimes(p, vaultEndAt, vaultEndAt); err != nil {
			t.Fatal(err)
		}
	}
	zero := 0
	vaultEndRun(t, id, vaultEndAt, vaultEndedRuntime(model.EndExit, &zero, vaultEndAt))
	vaultEndScan(t, s)
	rg := rgtest.Require(t)
	s.RG = func() string { return rg }
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/sessions/vault", s.listSessionVault)
	get := func(body bool, offset, limit int) vaultBodyResponse {
		t.Helper()
		path := fmt.Sprintf("/api/sessions/vault?end=any&q=SOURCEPAGINGNEEDLE&offset=%d&limit=%d", offset, limit)
		if body {
			path += "&body=1"
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err := s.cliRequest(ctx, mux, argocli.Request{Method: "GET", Path: path}, cliCaller{})
		if err != nil || out.Status != http.StatusOK {
			t.Fatalf("CLI HTTP dispatch %s: status=%d err=%v body=%s", path, out.Status, err, out.Body)
		}
		var got vaultBodyResponse
		if err := json.Unmarshal(out.Body, &got); err != nil {
			t.Fatal(err)
		}
		if got.Total != 9 || got.Offset != offset || got.Truncated {
			t.Fatalf("source page: %+v", got)
		}
		return got
	}
	oracle := get(false, 0, 200)
	want := make([]string, 0, len(oracle.Sessions))
	for _, row := range oracle.Sessions {
		want = append(want, row.Source)
	}
	if len(want) != 9 || !sort.StringsAreSorted(want) {
		t.Fatalf("list lost source order: %v", want)
	}
	// A strict tie-break also makes the failure deterministic before the fix.
	if !vaultEndedLess(oracle.Sessions[0], oracle.Sessions[1]) {
		t.Error("different physical sources compare equal at the same end time/engine/native ID")
	}
	for _, body := range []bool{false, true} {
		for _, limit := range []int{1, 4} {
			var gotSources []string
			for offset := 0; ; {
				page := get(body, offset, limit)
				if len(page.Sessions) != min(limit, 9-offset) || page.NextOffset != nextOffset(9, offset, limit) {
					t.Fatalf("body=%v offset=%d limit=%d: size=%d next=%d", body, offset, limit, len(page.Sessions), page.NextOffset)
				}
				for _, row := range page.Sessions {
					if row.ID != id || row.Source == "" || body && len(row.Matches) == 0 {
						t.Fatalf("physical source/snippet lost: %+v", row)
					}
					gotSources = append(gotSources, row.Source)
				}
				if page.NextOffset == 0 {
					break
				}
				offset = page.NextOffset
			}
			if !reflect.DeepEqual(gotSources, want) {
				t.Errorf("body=%v limit=%d source pages drifted: got=%v want=%v", body, limit, gotSources, want)
			}
		}
		if page := get(body, 9, 4); len(page.Sessions) != 0 || page.NextOffset != 0 {
			t.Fatalf("body=%v past-end page: %+v", body, page)
		}
	}
}

// Cancel a live socket request after its private rg fixture has started. The
// existing gate blocks without sleep, and exec retains the PID Search owns.
func TestVaultCLIRequestCancellationReapsSearch(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	s.Token = testToken
	root := sessionRoot(t, &env{home: home}, "cancel-search")
	writeClaudeSession(t, home, root, "cancel-search", "CANCELNEEDLE", "synthetic")
	vaultEndScan(t, s)
	for _, key := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
		t.Setenv(key, "")
	}
	started := filepath.Join(t.TempDir(), "started.fifo")
	if err := syscall.Mkfifo(started, 0600); err != nil {
		t.Fatal(err)
	}
	reader, err := os.OpenFile(started, os.O_RDWR|syscall.O_NONBLOCK, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if err := reader.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARGO_TEST_SEARCH_STARTED", started)
	gate := testisolate.NewGate(t)
	rg := filepath.Join(t.TempDir(), "held-rg")
	if err := os.WriteFile(rg, []byte("#!/bin/sh\nprintf '%s\\n' \"$$\" > \"$ARGO_TEST_SEARCH_STARTED\"\nexec "+gate.Command()+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	s.RG = func() string { return rg }
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/sessions/vault", s.listSessionVault)
	finished := make(chan argocli.Response, 1)
	c := control.NewServer()
	defer c.Close()
	c.Handle("cli.request", func(ctx context.Context, req control.Request) (any, error) {
		var p argocli.Request
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, err
		}
		out, err := s.cliRequest(ctx, mux, p, cliCaller{})
		finished <- out
		return out, err
	})
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(socket); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- control.Call(ctx, "cli.request", argocli.Request{Method: "GET", Path: "/api/sessions/vault?body=1&q=CANCELNEEDLE"}, nil)
	}()
	line, err := bufio.NewReader(reader).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(line[:len(line)-1])
	if err != nil || pid <= 0 {
		t.Fatalf("search fixture PID %q: %v", line, err)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("CLI cancellation: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("CLI did not return after cancel")
	}
	select {
	case out := <-finished:
		if out.Status == http.StatusOK || s.vaultDecorator().body != nil || len(s.sessionSearchSlots) != 0 {
			t.Fatalf("cancel committed a result or leaked a slot: status=%d slots=%d", out.Status, len(s.sessionSearchSlots))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("HTTP/index handler did not return after cancel")
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("Search did not Wait/reap fixture PID %d: %v", pid, err)
	}
	t.Log("CLI disconnect canceled HTTP/index search; search process reaped, slot released, cache unchanged")
}
