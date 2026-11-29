// Package statefiletest serves the A2 state samples (testdata/a2, written by
// the A2 build's own code; see testdata/a2gen) to the owners' upgrade tests.
package statefiletest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// A2 returns the sample at rel (e.g. "config/notify.json").
func A2(t testing.TB, rel string) []byte {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate statefile testdata")
	}
	b, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "testdata", "a2", filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Install writes the sample at rel to dst (parents created, mode 0600) and
// returns its bytes.
func Install(t testing.TB, rel, dst string) []byte {
	t.Helper()
	b := A2(t, rel)
	Write(t, dst, b)
	return b
}

// Write writes b to dst, creating its parents.
func Write(t testing.TB, dst string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, b, 0600); err != nil {
		t.Fatal(err)
	}
}

// WithVersion returns the object document b with its version set to v
// (a document "written by another build").
func WithVersion(t testing.TB, b []byte, v int) []byte {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	m["version"] = json.RawMessage(strconv.Itoa(v))
	out, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Read returns the bytes at p.
func Read(t testing.TB, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Siblings lists the files next to p whose names start with base(p)+infix
// (".pre-v", ".invalid-", ".invalid-items-"). A directory with * ? [ in its
// name is matched literally.
func Siblings(t testing.TB, p, infix string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(p))
	if err != nil {
		t.Fatal(err)
	}
	var m []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), filepath.Base(p)+infix) {
			m = append(m, filepath.Join(filepath.Dir(p), e.Name()))
		}
	}
	return m
}
