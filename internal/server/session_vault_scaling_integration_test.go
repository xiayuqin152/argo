package server

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"loom/internal/sessions"
)

type scalingScanContext struct {
	context.Context
	index   *sessions.Index
	points  []int
	entered chan sessions.ScanStatus
	release chan struct{}
}

func (ctx *scalingScanContext) Err() error {
	if len(ctx.points) > 0 {
		_, status := ctx.index.Snapshot()
		if status.Scanning && status.Scanned == ctx.points[0] {
			ctx.points = ctx.points[1:]
			select {
			case ctx.entered <- status:
			case <-ctx.Context.Done():
			}
			select {
			case <-ctx.release:
			case <-ctx.Context.Done():
			}
		}
	}
	return ctx.Context.Err()
}

func TestVaultScalingColdPartialWindowIntegration(t *testing.T) {
	testVaultScalingColdPartialWindow(t, false)
}

func TestVaultSourceScalingColdPartialWindowIntegration(t *testing.T) {
	testVaultScalingColdPartialWindow(t, true)
}

func testVaultScalingColdPartialWindow(t *testing.T, duplicate bool) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	root := sessionRoot(t, &env{home: home}, "scaling-intersection")
	type expectedHit struct {
		id, source string
		number     int
	}
	var expected []expectedHit
	for number := range 70 {
		id, cwd := fmt.Sprintf("scaling-%03d", number), root
		if duplicate {
			id = fmt.Sprintf("scaling-%03d", number/2)
			cwd = filepath.Join(root, fmt.Sprintf("copy-%d", number%2))
		}
		path := writeClaudeSession(t, home, cwd, id, fmt.Sprintf("BODYNEEDLE %03d", number), "synthetic")
		source := sessions.SessionSource(sessions.Session{Engine: "claude", ID: id, Home: filepath.Join(home, ".claude"), Transcript: path})
		expected = append(expected, expectedHit{id: id, source: source, number: number})
		if err := os.Chtimes(path, time.Unix(0, 0), time.Unix(0, 0)); err != nil {
			t.Fatal(err)
		}
	}
	sort.Slice(expected, func(left, right int) bool {
		if expected[left].id != expected[right].id {
			return expected[left].id < expected[right].id
		}
		return expected[left].source < expected[right].source
	})
	rg, counts := countRG(t)
	var selectedRG atomic.Pointer[string]
	selectedRG.Store(&rg)
	s.RG = func() string { return *selectedRG.Load() }
	s.addProfileHomes()
	base, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	ctx := &scalingScanContext{Context: base, index: s.sessions, points: []int{32, 41, 64}, entered: make(chan sessions.ScanStatus), release: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- s.sessions.Scan(ctx) }()
	scanFinished := false
	t.Cleanup(func() {
		cancel()
		if !scanFinished {
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Error("scan did not exit after cancellation")
			}
		}
	})
	expectedByGeneration := map[uint64][]expectedHit{}
	waitPoint := func(scanned, rows int, generation uint64) sessions.ScanStatus {
		t.Helper()
		select {
		case status := <-ctx.entered:
			list, current := s.sessions.Snapshot()
			present := map[string]bool{}
			for _, sess := range list {
				present[sessions.SessionSource(sess)] = true
			}
			expectedByGeneration[generation] = nil
			for _, hit := range expected {
				if present[hit.source] {
					expectedByGeneration[generation] = append(expectedByGeneration[generation], hit)
				}
			}
			if status.Scanned != scanned || !reflect.DeepEqual(current, status) || !status.Scanning || status.Total != 70 || status.Generation != generation || !status.Updated.IsZero() || len(list) != rows {
				t.Fatalf("point %d rows=%d status=%+v current=%+v", scanned, len(list), status, current)
			}
			t.Logf("cold checkpoint: rows=%d status=%+v", len(list), status)
			return status
		case <-base.Done():
			t.Fatal("scan checkpoint deadline")
		}
		return sessions.ScanStatus{}
	}
	checkPage := func(got vaultBodyResponse, total, offset, calls int, generation uint64, scanning bool) {
		t.Helper()
		if got.Total != total || got.Offset != offset || len(got.Sessions) != min(8, total-offset) || got.NextOffset != nextOffset(total, offset, 8) || got.Scan.Generation != generation || got.Scan.Scanning != scanning || got.Scan.Error != "" || rgCalls(t, counts) != calls {
			t.Fatalf("page total=%d offset=%d calls=%d: %+v actual calls=%d", total, offset, calls, got, rgCalls(t, counts))
		}
		ordered := expectedByGeneration[generation]
		if ordered == nil {
			ordered = expected
		}
		for index, row := range got.Sessions {
			want := ordered[offset+index]
			if row.ID != want.id || row.Source != want.source || len(row.Matches) != 1 || row.Matches[0].Snippet != fmt.Sprintf("BODYNEEDLE %03d", want.number) {
				t.Fatalf("page identity/snippet: %+v", row)
			}
		}
	}
	pageURL := func(offset int) string {
		return fmt.Sprintf("/api/sessions/vault?body=1&q=BODYNEEDLE&limit=8&offset=%d", offset)
	}
	get := func(offset int) vaultBodyResponse {
		t.Helper()
		return decodeVaultBody(t, vaultBodyRequest(s, pageURL(offset)))
	}
	resume := func() {
		t.Helper()
		select {
		case ctx.release <- struct{}{}:
		case <-base.Done():
			t.Fatal("scan resume deadline")
		}
	}
	first := waitPoint(32, 32, 2)
	checkPage(get(0), 32, 0, 1, first.Generation, true)
	checkPage(get(8), 32, 8, 2, first.Generation, true)
	resume()
	middle := waitPoint(41, 32, first.Generation)
	checkPage(get(16), 32, 16, 3, middle.Generation, true)
	checkPage(get(0), 32, 0, 4, middle.Generation, true)
	dir := t.TempDir()
	readyPath, releasePath := filepath.Join(dir, "ready"), filepath.Join(dir, "release")
	for _, path := range []string{readyPath, releasePath} {
		if err := syscall.Mkfifo(path, 0600); err != nil {
			t.Fatal(err)
		}
	}
	ready, err := os.OpenFile(readyPath, os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ready.Close() })
	release, err := os.OpenFile(releasePath, os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { release.Close() })
	heldRG, output := filepath.Join(dir, "held-rg"), filepath.Join(dir, "output")
	script := fmt.Sprintf("#!/bin/sh\n%q \"$@\" > %q || exit $?\nprintf x > %q\nread -r release < %q\ncat %q\n", rg, output, readyPath, releasePath, output)
	if err := os.WriteFile(heldRG, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	selectedRG.Store(&heldRG)
	lateDone := make(chan *httptest.ResponseRecorder, 1)
	lateFinished := make(chan struct{})
	go func() { defer close(lateFinished); lateDone <- vaultBodyRequest(s, pageURL(8)) }()
	releaseLate := sync.OnceFunc(func() {
		if _, err := release.WriteString("release\n"); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(func() {
		releaseLate()
		select {
		case <-lateFinished:
		case <-time.After(3 * time.Second):
			t.Error("late handler did not exit")
		}
	})
	readyDone := make(chan error, 1)
	go func() { var marker [1]byte; _, err := ready.Read(marker[:]); readyDone <- err }()
	select {
	case err := <-readyDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-base.Done():
		t.Fatal("late rg capture deadline")
	}
	selectedRG.Store(&rg)
	resume()
	waitPoint(64, 64, 3)
	checkPage(get(32), 64, 32, 6, 3, true)
	resume()
	select {
	case err := <-done:
		scanFinished = true
		if err != nil {
			t.Fatal(err)
		}
	case <-base.Done():
		t.Fatal("final scan deadline")
	}
	_, final := s.sessions.Snapshot()
	if final.Scanned != 70 || final.Total != 70 || final.Generation != 4 || final.Updated.IsZero() || final.Scanning || final.Error != "" {
		t.Fatalf("final publication: %+v", final)
	}
	checkPage(get(0), 70, 0, 7, final.Generation, false)
	checkPage(get(8), 70, 8, 7, final.Generation, false)
	checkPage(get(0), 70, 0, 7, final.Generation, false)
	releaseLate()
	select {
	case response := <-lateDone:
		checkPage(decodeVaultBody(t, response), 32, 8, 7, middle.Generation, true)
	case <-base.Done():
		t.Fatal("late response deadline")
	}
	decorator := s.vaultDecorator()
	decorator.mu.Lock()
	entry := decorator.body
	decorator.mu.Unlock()
	if entry == nil || entry.gen != middle.Generation || entry.total != 32 || entry.start != 8 || len(entry.hits) != 24 {
		t.Fatalf("late partial did not land with its original stamp: %+v", entry)
	}
	checkPage(get(8), 70, 8, 8, final.Generation, false)
	checkPage(get(16), 70, 16, 8, final.Generation, false)
	checkPage(get(8), 70, 8, 8, final.Generation, false)
	t.Logf("PASS intersection: scanned 32->41 with generation2/rows32; partial64 gen3; final70 gen4; late gen2 rejected; adjacent/back window hits; rg calls=%d", rgCalls(t, counts))
}
