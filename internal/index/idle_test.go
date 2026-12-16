package index

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestIdleReleaseIgnoresStatusAndBackgroundInvalidation(t *testing.T) {
	cold, hot := t.TempDir(), t.TempDir()
	writeFiles(t, cold, map[string]string{"a.go": "package p\nfunc Kept() {}\n"})
	writeFiles(t, hot, map[string]string{"a.go": "package p\nfunc Hot() {}\n"})
	m := newTestManager(t, "")
	build(t, m, cold, hot)
	m.mu.Lock()
	m.roots[cold].lastUsed = time.Now().Add(-31 * time.Minute)
	m.mu.Unlock()
	m.releaseIdle(time.Now())
	if st := m.Status([]string{cold})[0]; st.State != StateReady {
		t.Fatalf("root idle for 31m was released early under 24h default: %+v", st)
	}
	m.mu.Lock()
	m.roots[cold].lastUsed = time.Now().Add(-m.idleAfter - time.Minute)
	m.mu.Unlock()
	_ = m.Status([]string{cold})
	_ = m.Invalidate(cold)
	waitRoots(t, m, cold)
	writeFiles(t, cold, map[string]string{"a.go": "package p\nfunc Kept() {}\nfunc Added() {}\n"})
	if err := m.Invalidate(cold, "a.go"); err != nil {
		t.Fatal(err)
	}
	waitRoots(t, m, cold)
	if st := m.Status([]string{cold})[0]; st.Symbols != 2 {
		t.Fatalf("background edit was not indexed: %+v", st)
	}
	m.releaseIdle(time.Now())
	status := m.Status([]string{cold, hot})
	if status[0].State != StateIdle || status[1].State != StateReady {
		t.Fatalf("idle release: %+v", status)
	}
	if _, err := os.Stat(cachePath(m.cfg.cacheDir, cold)); err != nil {
		t.Fatal(err)
	}
	_ = m.Invalidate(cold)
	_ = m.Invalidate(cold, "a.go")
	if st := m.Status([]string{cold})[0]; st.State != StateIdle {
		t.Fatal("background notification resurrected an idle index")
	}
	build(t, m, cold)
	if !has(names(m, cold), "Kept") {
		t.Fatal("released cache could not reload")
	}
}

func TestIdleSweepRunsAndEnsureRenewsUsage(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"a.go": "package p\nfunc Live() {}\n"})
	m, err := NewManager(Options{CacheDir: t.TempDir(), IdleTimeout: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	build(t, m, root)
	for i := 0; i < 4; i++ {
		time.Sleep(40 * time.Millisecond)
		if err := m.Ensure(root); err != nil {
			t.Fatal(err)
		}
		if m.Status([]string{root})[0].State == StateIdle {
			t.Fatal("recent use was released")
		}
	}
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if m.Status([]string{root})[0].State == StateIdle {
			return
		}
	}
	t.Fatal("idle sweeper did not release the root")
}

func TestEnsureWaitsForReleaseSave(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"a.go": "package p\nfunc Before() {}\n"})
	m := newTestManager(t, "")
	build(t, m, root)
	r, _ := m.runner(root, false)
	r.idx.opMu.Lock() // hold retirement at its final save
	released := make(chan error, 1)
	go func() { released <- m.Release(root) }()
	for {
		m.mu.Lock()
		retiring := r.retired != nil
		m.mu.Unlock()
		if retiring {
			break
		}
		time.Sleep(time.Millisecond)
	}
	ensured := make(chan error, 1)
	go func() { ensured <- m.Ensure(root) }()
	select {
	case err := <-ensured:
		r.idx.opMu.Unlock()
		t.Fatalf("Ensure raced retirement: %v", err)
	case <-time.After(10 * time.Millisecond):
	}
	writeFiles(t, root, map[string]string{"a.go": "package p\nfunc AfterRelease() {}\n"})
	r.idx.opMu.Unlock()
	if err := <-released; err != nil {
		t.Fatal(err)
	}
	if err := <-ensured; err != nil {
		t.Fatal(err)
	}
	waitRoots(t, m, root)
	if got := names(m, root); !has(got, "AfterRelease") || has(got, "Before") {
		t.Fatalf("new generation lost changes: %v", got)
	}
}

func TestSnapshotQueriesRespectContextDuringRelease(t *testing.T) {
	root := t.TempDir()
	content := []byte("package p\nfunc Kept() {}\n")
	writeFiles(t, root, map[string]string{"a.go": string(content)})
	m := newTestManager(t, "")
	build(t, m, root)
	r := m.roots[root]
	r.idx.opMu.Lock() // keep Release at its final save until queries return
	released := make(chan error, 1)
	go func() { released <- m.Release(root) }()
	t.Cleanup(func() {
		r.idx.opMu.Unlock()
		if err := <-released; err != nil {
			t.Error(err)
		}
	})
	select {
	case <-r.exited:
	case <-time.After(time.Second):
		t.Fatal("Release did not stop the root runner")
	}

	roots := []string{root}
	lookup := func(ctx context.Context) error {
		_, _, err := m.Lookup(ctx, "Kept", nil, roots)
		return err
	}
	check := func(t *testing.T, ctx context.Context, query func(context.Context) error, want error) {
		t.Helper()
		result := make(chan error, 1)
		go func() { result <- query(ctx) }()
		select {
		case err := <-result:
			if !errors.Is(err, want) {
				t.Errorf("query returned %v, want %v", err, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("query remained blocked on Release after %v", want)
		}
	}
	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		check(t, ctx, lookup, context.Canceled)
	})
	t.Run("watch invalidation", func(t *testing.T) {
		check(t, t.Context(), func(context.Context) error { return m.Invalidate(root, "a.go") }, nil)
	})
	for _, query := range []struct {
		name string
		run  func(context.Context) error
	}{
		{"Lookup", lookup},
		{"LookupBatch", func(ctx context.Context) error {
			_, err := m.LookupBatch(ctx, []string{"Kept"}, roots, 1)
			return err
		}},
		{"Symbols", func(ctx context.Context) error {
			_, err := m.Symbols(ctx, "Kept", roots, 1)
			return err
		}},
		{"Definition", func(ctx context.Context) error {
			_, err := m.Definition(ctx, filepath.Join(root, "a.go"), content, 2, 6, roots)
			return err
		}},
		{"Wait", func(ctx context.Context) error { return m.Wait(ctx, root) }},
	} {
		t.Run(query.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			check(t, ctx, query.run, context.DeadlineExceeded)
		})
	}
}
