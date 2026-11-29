package main

import (
	"os"
	"path/filepath"
	"strings"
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
