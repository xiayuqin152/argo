package ptyd

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"loom/internal/userscope"
)

// FT57-03: every terminal starts in its own systemd user scope, named after
// the terminal, so what it leaves running is still found by its cgroup.
// Where the host has no user manager, or the manager is in another PID
// namespace (it would read systemd-run's PID as another process), the
// terminal starts unscoped, and either way the command itself runs.
func TestTerminalStartsInItsScope(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		fail    bool
		otherNS bool
		scoped  bool
	}{
		{"user manager", false, false, true},
		{"no user manager", true, false, false},
		{"manager in another PID namespace", false, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			bin := shortTemp(t)
			log := filepath.Join(bin, "scope.log")
			// The real one (systemd 252): moves itself into the scope, then
			// execs what follows "--"; fails with the bus error when there
			// is no manager.
			// Its namespace probe (--wait --pipe … readlink /proc/self/ns/pid)
			// prints the manager's PID namespace.
			script(t, filepath.Join(bin, "systemd-run"), `[ "$SCOPE_FAIL" = 1 ] && { echo "Failed to connect to bus: No medium found" >&2; exit 1; }
case "$*" in *--pipe*) [ "$OTHER_PIDNS" = 1 ] && { echo "pid:[1]"; exit 0; };; esac
printf '%s\n' "$*" >> "$SCOPE_LOG"
while [ "$1" != "--" ]; do shift; done; shift
exec "$@"`)
			script(t, filepath.Join(bin, "loginctl"), `[ "$*" = "show-user `+strconv.Itoa(os.Getuid())+` -p Linger --value" ] || exit 2
echo yes`)
			fail := "0"
			if c.fail {
				fail = "1"
			}
			other := "0"
			if c.otherNS {
				other = "1"
			}
			cl, _ := startDaemon(t, "PATH="+bin+":"+os.Getenv("PATH"), "SCOPE_LOG="+log, "SCOPE_FAIL="+fail, "OTHER_PIDNS="+other)
			info, err := cl.Create(CreateSpec{WS: "ws1", CWD: bin, Cols: 80, Rows: 24, Command: []string{"/bin/sh", "-c", `echo "ran $1"; exec sleep 30`, "sh", "x"}})
			if err != nil {
				t.Fatal(err)
			}
			s, _, err := cl.Attach(info.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			readUntil(t, s, "ran x")
			b, _ := os.ReadFile(log)
			want := "--unit=" + userscope.TerminalUnit(info.ID) + " -- /bin/sh -c"
			if got := strings.Contains(string(b), want); got != c.scoped {
				t.Fatalf("scoped %v, want %v; systemd-run calls:\n%s", got, c.scoped, b)
			}
		})
	}
}

func script(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}
