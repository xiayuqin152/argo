package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadPID(t *testing.T) {
	base := t.TempDir()
	for key, dir := range map[string]string{
		"HOME": "home", "XDG_DATA_HOME": "data", "XDG_STATE_HOME": "state", "XDG_CONFIG_HOME": "config",
	} {
		t.Setenv(key, filepath.Join(base, dir))
	}

	t.Run("missing record", func(t *testing.T) {
		if pid, port := readPID(); pid != 0 || port != 0 {
			t.Fatalf("missing record: pid=%d port=%d", pid, port)
		}
	})
	t.Run("current serve record", func(t *testing.T) {
		lock, err := lockPID(3432)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		if pid, port := readPID(); pid != os.Getpid() || port != 3432 {
			t.Fatalf("active serve: pid=%d port=%d, want pid=%d port=3432", pid, port, os.Getpid())
		}
		if start := readPIDStart(); start == "" {
			t.Fatal("active serve record has no start identity")
		}
	})
	t.Run("incomplete record", func(t *testing.T) {
		p, err := pidFile()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("123 3432\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if pid, port := readPID(); pid != 0 || port != 0 {
			t.Fatalf("record without start identity: pid=%d port=%d", pid, port)
		}
	})
}
