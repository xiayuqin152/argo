package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"loom/internal/install"
	"loom/internal/testisolate"
)

// No per-test HOME override: this is the TestMain default-path regression.
func TestDefaultInstallUsesPrivateTestContext(t *testing.T) {
	testisolate.RequirePrivate(t)
	var out bytes.Buffer
	if err := installCommand(nil, &out); err != nil {
		t.Fatal(err)
	}
	l, err := install.DefaultLayout()
	if err != nil {
		t.Fatal(err)
	}
	bin, err := os.Readlink(l.Link)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(bin); err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(filepath.Dir(bin)) != l.Base {
		t.Fatalf("installed outside private Base: %s", bin)
	}
}
