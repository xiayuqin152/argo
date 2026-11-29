package sessions

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Deleting a session while a scan runs must wait for the scan gate before
// taking the caller's guard, not the other way round. The server's guard is
// the cross-process task launch lock (providers.LockTaskLaunch), and a cold
// scan can take minutes: holding that lock while waiting for the scan stops
// every task start, Agent resume and fork for the whole scan.
func TestDeleteWaitsForScanBeforeGuard(t *testing.T) {
	ix, home, _ := newIndex(t)
	id := "guard-delete"
	path := filepath.Join(home, ".claude", "projects", "-work", id+".jsonl")
	writeFile(t, path, `{"type":"user","sessionId":"`+id+`","cwd":"/work","message":{"role":"user","content":"first"}}`+"\n")
	ctx := context.Background()
	if err := ix.Scan(ctx); err != nil {
		t.Fatal(err)
	}

	list, _ := ix.Snapshot()
	source := SessionSource(list[0])

	// Make the next scan block while it decodes the appended record.
	entered, release := make(chan struct{}), make(chan struct{})
	saved := recordReader
	recordReader = func(f *os.File) io.Reader {
		select {
		case <-entered:
		default:
			close(entered)
		}
		<-release
		return f
	}
	defer func() { recordReader = saved }()
	appendFile(t, path, `{"type":"user","sessionId":"`+id+`","cwd":"/work","message":{"role":"user","content":"second"}}`+"\n")
	scanDone := make(chan error, 1)
	go func() { scanDone <- ix.Scan(ctx) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the scan never reached the record reader")
	}

	guardRan := make(chan struct{})
	deleteDone := make(chan error, 1)
	go func() {
		_, err := ix.Delete(ctx, "claude", id, source, func() (func(), error) {
			close(guardRan)
			return nil, nil
		})
		deleteDone <- err
	}()
	select {
	case <-guardRan:
		t.Fatal("the guard (the task launch lock) was taken while the scan gate was still held")
	case <-time.After(300 * time.Millisecond):
	}

	close(release)
	if err := <-scanDone; err != nil {
		t.Fatal(err)
	}
	select {
	case <-guardRan:
	case <-time.After(5 * time.Second):
		t.Fatal("the guard never ran after the scan finished")
	}
	if err := <-deleteDone; err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("transcript survives the delete: %v", err)
	}
}
