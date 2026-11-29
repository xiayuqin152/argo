package procsig

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// sigIgn runs a child that reports its SigIgn mask.
func sigIgn(t *testing.T) uint64 {
	t.Helper()
	out, err := exec.Command("sh", "-c", "grep '^SigIgn:' /proc/$$/status").Output()
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(out))
	v, err := strconv.ParseUint(fields[1], 16, 64)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestAbsorbDoesNotLeakIgnoredSignalsToChildren(t *testing.T) {
	if _, err := os.Stat("/proc/self/status"); err != nil {
		t.Skip("needs /proc")
	}
	if os.Getenv("PROCSIG_TEST_HELPER") == "1" {
		mask := uint64(1)<<(syscall.SIGHUP-1) | 1<<(syscall.SIGINT-1) | 1<<(syscall.SIGPIPE-1)
		Absorb(syscall.SIGHUP, syscall.SIGINT, syscall.SIGPIPE)
		if got := sigIgn(t); got&mask != 0 {
			t.Fatalf("child inherited ignored signals: SigIgn=%x", got)
		}
		// The process itself still survives them.
		if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		return
	}
	// Run the self-SIGHUP check in a child subprocess without testisolate's
	// signal-to-exit handler so Absorb's survival semantics are tested directly.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestAbsorbDoesNotLeakIgnoredSignalsToChildren$")
	cmd.Env = append(os.Environ(), "PROCSIG_TEST_HELPER=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("helper failed: %v\n%s", err, out)
	}
}
