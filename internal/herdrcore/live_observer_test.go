package herdrcore

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"
)

func newLiveViewer(t *testing.T, iso isolatedHCEnv, start bool) *FramedClient {
	t.Helper()
	c, err := NewFramedClient(ClientOptions{Socket: iso.sock, AutoStart: start})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// Use distinct client connections as two applications do. Only the first
// viewer should control the shell, even when the second attaches and leaves.
func TestLiveSharedObserver(t *testing.T) {
	iso := newIsolatedHC(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	owner := newLiveViewer(t, iso, true)
	term, err := owner.TerminalRun(ctx, RunParams{
		Argv:     []string{"/bin/sh", "-c", `stty -echo; printf 'READY\n'; while read -r line; do printf 'RX:%s\n' "$line"; done`},
		NoParent: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer owner.TerminalKill(ctx, term.Address)
	attach := func(fc *FramedClient, p AttachParams) *Attachment {
		t.Helper()
		p.Terminal = term.Address
		a, err := fc.Attach(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { a.Close() })
		return a
	}
	read := func(a *Attachment, marker string) {
		t.Helper()
		var out bytes.Buffer
		for !bytes.Contains(out.Bytes(), []byte(marker)) {
			ev, err := a.Next(ctx)
			if err != nil {
				t.Fatalf("waiting for %q, got %q: %v", marker, out.String(), err)
			}
			if ev.Kind == FrameData {
				out.Write(ev.Data)
			}
			ev.Release()
		}
	}
	active := attach(owner, AttachParams{Cols: 117, Rows: 37, History: 8})
	read(active, "READY")
	checkOwner := func() {
		t.Helper()
		got, err := owner.TerminalGet(ctx, term.Address)
		if err != nil || got.PID == nil || *got.PID != *term.PID || got.Cols != 117 || got.Rows != 37 {
			t.Fatalf("active shell changed: %+v, %v", got, err)
		}
	}
	checkOwner()
	other := newLiveViewer(t, iso, false)
	for _, word := range []string{"before", "after"} {
		observer := attach(other, AttachParams{Observe: true, Cols: 64, Rows: 18})
		for _, err := range []error{
			observer.Focus(true), observer.Resize(55, 19),
			observer.WriteInput([]byte("unwanted\n"), false),
		} {
			if !errors.Is(err, ErrReadOnly) {
				t.Fatalf("observer action returned %v", err)
			}
		}
		checkOwner()
		if err := active.WriteInput([]byte(word+"\n"), false); err != nil {
			t.Fatal(err)
		}
		read(active, "RX:"+word)
		read(observer, "RX:"+word)
		if err := observer.Detach(); err != nil {
			t.Fatal(err)
		}
		checkOwner()
	}
}
