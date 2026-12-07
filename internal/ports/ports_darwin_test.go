//go:build darwin

package ports

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFakeLsof(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fake-lsof")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReadLsofExitClassificationAndTruncation(t *testing.T) {
	t.Run("exit_1_empty_stdout_is_empty_result", func(t *testing.T) {
		lsof := writeFakeLsof(t, "exit 1")
		out := map[int][]Listen{}
		if err := readLsof(lsof, []string{"-p", "123"}, out); err != nil {
			t.Fatalf("readLsof exit-1 empty stdout = %v, want nil", err)
		}
		if len(out) != 0 {
			t.Fatalf("out = %+v, want empty", out)
		}
	})

	t.Run("exit_1_non_empty_unparseable_stdout_is_error", func(t *testing.T) {
		lsof := writeFakeLsof(t, "printf 'unexpected output\\n'; exit 1")
		out := map[int][]Listen{}
		if err := readLsof(lsof, []string{"-p", "123"}, out); err == nil {
			t.Fatal("expected error for exit-1 with non-empty unparseable stdout")
		}
	})

	t.Run("exit_2_is_error", func(t *testing.T) {
		lsof := writeFakeLsof(t, "exit 2")
		out := map[int][]Listen{}
		if err := readLsof(lsof, []string{"-p", "123"}, out); err == nil {
			t.Fatal("expected error for exit-2")
		}
	})

	t.Run("valid_rows_with_exit_1_succeeds", func(t *testing.T) {
		lsof := writeFakeLsof(t, "printf 'p4242\\ncnode\\nf12\\nn127.0.0.1:3000\\n'; exit 1")
		out := map[int][]Listen{}
		if err := readLsof(lsof, []string{"-p", "4242,99999"}, out); err != nil {
			t.Fatalf("readLsof valid rows + exit-1 = %v, want nil", err)
		}
		rows := out[4242]
		if len(rows) != 1 || rows[0].Port != 3000 || rows[0].Address != "127.0.0.1" || !rows[0].Loopback {
			t.Fatalf("parsed rows = %+v", out)
		}
	})

	t.Run("maxLsofBytes_truncation_is_error", func(t *testing.T) {
		// Emit more than maxLsofBytes (512 KiB) of output.
		lsof := writeFakeLsof(t, "dd if=/dev/zero bs=1024 count=600 2>/dev/null | tr '\\0' 'a'")
		out := map[int][]Listen{}
		err := readLsof(lsof, []string{"-p", "123"}, out)
		if err == nil || !strings.Contains(err.Error(), "超过限制") {
			t.Fatalf("truncation err = %v, want limit error", err)
		}
	})
}
