package gateway

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestA2Gen(t *testing.T) {
	out := os.Getenv("A2GEN_OUT")
	if out == "" {
		t.Skip("A2GEN_OUT unset")
	}
	dir := filepath.Join(out, "config", "gateway")
	os.MkdirAll(dir, 0700)
	if _, _, err := OpenDevices(dir).Add("MacBook Pro", time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
}
