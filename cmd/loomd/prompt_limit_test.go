package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"loom/internal/control"
)

type endlessReader struct{ read int64 }

func (r *endlessReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	r.read += int64(len(p))
	return len(p), nil
}

func TestPromptLimitIsStreamedAndUsageClass(t *testing.T) {
	r := &endlessReader{}
	_, err := readPromptStream(r)
	if control.ExitCode(err) != control.CodeUsage || !strings.Contains(err.Error(), "16 MiB") || !strings.Contains(err.Error(), "--with") {
		t.Fatalf("endless prompt: exit %d err %v", control.ExitCode(err), err)
	}
	// Only the bounded prefix is read; an unbounded io.ReadAll would consume
	// this reader forever.
	if r.read > promptLimit+64<<10 {
		t.Fatalf("read %d bytes for a %d limit", r.read, promptLimit)
	}

	dir := t.TempDir()
	big := filepath.Join(dir, "big.txt")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(promptLimit + 1); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	if _, err := readPrompt(big, nil); control.ExitCode(err) != control.CodeUsage || !strings.Contains(err.Error(), "16 MiB") {
		t.Fatalf("oversize file: %v", err)
	}

	okFile := filepath.Join(dir, "ok.txt")
	if err := os.WriteFile(okFile, []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}
	if prompt, err := readPrompt(okFile, nil); err != nil || prompt != "hello" {
		t.Fatalf("normal file: %q %v", prompt, err)
	}
	if _, err := readPrompt("", []string{strings.Repeat("x", promptLimit+1)}); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("oversize argument prompt: %v", err)
	}
}

func TestPromptLimitRegularBoundarySparseAndNonRegular(t *testing.T) {
	dir := t.TempDir()

	// Exact promptLimit-sized regular file must succeed.
	exactPath := filepath.Join(dir, "exact.txt")
	exactBytes := []byte(strings.Repeat("a", promptLimit))
	if err := os.WriteFile(exactPath, exactBytes, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := readPrompt(exactPath, nil)
	if err != nil || len(got) != promptLimit || got != string(exactBytes) {
		t.Fatalf("exact promptLimit file: len=%d err=%v", len(got), err)
	}

	// Huge sparse file (1 GiB) must be rejected immediately via Stat without reading.
	sparsePath := filepath.Join(dir, "sparse.txt")
	sf, err := os.Create(sparsePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := sf.Truncate(1 << 30); err != nil {
		sf.Close()
		t.Fatal(err)
	}
	sf.Close()
	if _, err := readPrompt(sparsePath, nil); control.ExitCode(err) != control.CodeUsage || !strings.Contains(err.Error(), "16 MiB") {
		t.Fatalf("huge sparse file: exit=%d err=%v", control.ExitCode(err), err)
	}

	// Non-regular char device (/dev/null) returns empty string cleanly.
	if got, err := readPrompt(os.DevNull, nil); err != nil || got != "" {
		t.Fatalf("/dev/null prompt: %q %v", got, err)
	}

	// Non-regular FIFO streams cleanly without relying on Stat().Size().
	fifoPath := filepath.Join(dir, "prompt.fifo")
	if err := syscall.Mkfifo(fifoPath, 0600); err != nil {
		t.Fatal(err)
	}
	writeErr := make(chan error, 1)
	go func() {
		f, err := os.OpenFile(fifoPath, os.O_WRONLY, 0)
		if err != nil {
			writeErr <- err
			return
		}
		_, err = f.WriteString("from-fifo")
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		writeErr <- err
	}()
	fifoPrompt, err := readPrompt(fifoPath, nil)
	if werr := <-writeErr; werr != nil {
		t.Fatalf("fifo writer: %v", werr)
	}
	if err != nil || fifoPrompt != "from-fifo" {
		t.Fatalf("fifo prompt: %q %v", fifoPrompt, err)
	}

	// Directory is non-regular and still returns a read error (EISDIR).
	if _, err := readPrompt(dir, nil); err == nil {
		t.Fatal("reading directory as prompt should fail")
	}
}
