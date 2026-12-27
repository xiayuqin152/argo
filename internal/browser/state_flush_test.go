package browser

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestHandleStateURLTitleCoalescedAsyncFlush(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)

	tab := f.adoptTab("w1", "https://a.example/0")
	initialRaw, err := os.ReadFile(filepath.Join(e.dir, "tabs.json"))
	if err != nil {
		t.Fatal(err)
	}

	// Send 10 rapid URL/title state updates; none change takeover.
	for i := 1; i <= 10; i++ {
		f.send(map[string]any{
			"type": "state", "tab": tab.ID, "seq": i,
			"fields": map[string]any{
				"url":   fmt.Sprintf("https://a.example/%d", i),
				"title": fmt.Sprintf("Title %d", i),
			},
		})
	}

	// Wait for in-memory state to reflect seq 10.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if got := e.tab(tab.ID); got.URL == "https://a.example/10" && got.Title == "Title 10" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := e.tab(tab.ID); got.URL != "https://a.example/10" || got.Title != "Title 10" {
		t.Fatalf("in-memory state did not apply seq 10: %+v", got)
	}

	// Immediately after seq 10 (well before the 250ms debounce), tabs.json must
	// still hold the pre-churn snapshot (no synchronous fsync under Hub.mu).
	e.h.mu.Lock()
	pendingBeforeFlush := e.h.stateDirtySeq > e.h.stateSavedSeq && e.h.stateFlushStop != nil
	e.h.mu.Unlock()
	if !pendingBeforeFlush {
		t.Fatal("expected dirty state with armed debounce timer immediately after URL/title churn")
	}
	midRaw, err := os.ReadFile(filepath.Join(e.dir, "tabs.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(midRaw) != string(initialRaw) {
		t.Fatalf("tabs.json was written synchronously before debounce elapsed:\n%s", string(midRaw))
	}

	// After the 250ms debounce, the coalesced async flush writes the latest URL/title.
	deadline = time.Now().Add(3 * time.Second)
	var disk catalog
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(filepath.Join(e.dir, "tabs.json"))
		if err == nil && json.Unmarshal(raw, &disk) == nil {
			if len(disk.Tabs) == 1 && disk.Tabs[0].URL == "https://a.example/10" && disk.Tabs[0].Title == "Title 10" {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("debounced async flush did not persist latest URL/title: %+v", disk.Tabs)
}

func TestHandleStateDirtyFlushesSynchronouslyOnClose(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var (
		mu       sync.Mutex
		deferred int
	)
	e := newBrokerEnvWith(t, func(o *Options) {
		o.Layout = Layout{State: dir}
		o.AfterFunc = func(d time.Duration, fn func()) func() {
			if d == stateFlushDelay {
				// Never fire the debounce timer; Close() must flush synchronously.
				mu.Lock()
				deferred++
				mu.Unlock()
				return func() {}
			}
			tm := time.AfterFunc(d, fn)
			return func() { tm.Stop() }
		}
	})
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)

	tab := f.adoptTab("w1", "https://a.example/start")
	f.send(map[string]any{
		"type": "state", "tab": tab.ID, "seq": 1,
		"fields": map[string]any{"url": "https://a.example/final", "title": "Final Page"},
	})
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if got := e.tab(tab.ID); got.URL == "https://a.example/final" && got.Title == "Final Page" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	gotDeferred := deferred
	mu.Unlock()
	if gotDeferred == 0 {
		t.Fatal("expected stateFlushDelay debounce timer to be scheduled")
	}

	// Close must flush dirty state synchronously before returning.
	f.conn.CloseNow()
	e.h.Close()

	h2, err := New(Options{
		Layout:    Layout{State: dir},
		Workspace: func(string) error { return nil },
		Token:     func() string { return brokerToken },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	h2.mu.Lock()
	got := h2.findLocked(tab.ID)
	h2.mu.Unlock()
	if got == nil || got.URL != "https://a.example/final" || got.Title != "Final Page" {
		t.Fatalf("Close lost dirty URL/title state: %+v", got)
	}
}

func TestHandleStateTakeoverStillPersistsSynchronouslyOnError(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)

	tab := f.adoptTab("w1", "https://a.example/")
	win := e.window(t)
	win.Subscribe("browser", "w1", nil)
	win.NextData("browser", "tabs", 5*time.Second)

	// Force tabs.json persistence failure via directory replacement.
	tabsPath := filepath.Join(e.dir, "tabs.json")
	if err := os.Remove(tabsPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(tabsPath, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(tabsPath) })

	f.send(map[string]any{
		"type": "state", "tab": tab.ID, "seq": 1,
		"fields": map[string]any{"takeover": true, "title": "Should Rollback"},
	})

	// Expect persistence_failed notice and rollback of takeover in memory.
	gotNotice := false
	for range 5 {
		fr := win.Next(5 * time.Second)
		var payload map[string]any
		if json.Unmarshal(fr.Data, &payload) == nil {
			if payload["type"] == "notice" && payload["code"] == "persistence_failed" {
				gotNotice = true
				break
			}
			if ev, _ := payload["event"].(map[string]any); ev != nil && ev["code"] == "persistence_failed" {
				gotNotice = true
				break
			}
		}
	}
	if !gotNotice {
		t.Fatal("expected persistence_failed notice on synchronous takeover save failure")
	}
	if got := e.tab(tab.ID); got.Takeover {
		t.Fatalf("takeover was not rolled back after synchronous persistence failure: %+v", got)
	}
}

func TestHandleStateAsyncFlushConcurrentWithSaveLocked(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)

	tab := f.adoptTab("w1", "https://a.example/0")

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 1; i <= 40; i++ {
			e.h.mu.Lock()
			hs := e.h.host
			e.h.mu.Unlock()
			if hs == nil {
				return
			}
			e.h.handleState(hs, hostMessage{
				Type:  "state",
				Epoch: hs.epoch,
				Tab:   tab.ID,
				Seq:   uint64(i),
				Fields: map[string]any{
					"url":   fmt.Sprintf("https://a.example/%d", i),
					"title": fmt.Sprintf("T%d", i),
				},
			})
			if i%5 == 0 {
				e.h.flushState()
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 1; i <= 20; i++ {
			e.h.mu.Lock()
			if cur := e.h.findLocked(tab.ID); cur != nil {
				cur.Name = fmt.Sprintf("Name-%d", i)
				e.h.state.Revision++
				if err := e.h.saveLocked(); err != nil {
					e.h.mu.Unlock()
					t.Errorf("saveLocked failed: %v", err)
					return
				}
			}
			e.h.mu.Unlock()
			time.Sleep(time.Millisecond)
		}
	}()
	wg.Wait()

	f.conn.CloseNow()
	e.h.Close()
	h2, err := New(Options{
		Layout:    Layout{State: e.dir},
		Workspace: func(string) error { return nil },
		Token:     func() string { return brokerToken },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	h2.mu.Lock()
	got := h2.findLocked(tab.ID)
	h2.mu.Unlock()
	if got == nil || got.URL != "https://a.example/40" || got.Title != "T40" || got.Name != "Name-20" {
		t.Fatalf("concurrent flush/saveLocked final persisted tab = %+v, want URL=40 Title=T40 Name=Name-20", got)
	}
}
