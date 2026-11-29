package ptyd

// Regression tests for Orca / herdr problems (docs/api.md v1.15,
// TESTPLAN 第 12 节).

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// OR-7: a program animates its title with OSC 0 and OSC 2 every 100 ms
// (spinner + fixed text, like OMP/Pi and Claude Code). ptyd announces the
// title once per real change, at most 2 events a second on both the attach
// stream and the daemon-wide subscription, and the stream carries exactly
// the title sequences the program wrote (nothing injected, nothing
// rewritten).
//
// Mutation: compare the raw title instead of titleSignature in readLoop →
// red (10 events a second).
func TestRegressOR7SpinnerTitlesNeitherFlickerNorAreInjected(t *testing.T) {
	t.Parallel()
	c, _ := startDaemon(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sub, err := c.Subscribe(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const frames = 30 // 3 s at 100 ms
	script := `stty -echo; read go; i=0; for f in $(seq 1 ` + "30" + `); do
  case $((f % 4)) in 0) s=⠋;; 1) s=⠙;; 2) s=⠹;; 3) s=⠸;; esac
  if [ $((f % 2)) = 0 ]; then printf '\033]0;%s Pi: fix the build\007' "$s"; else printf '\033]2;%s Pi: fix the build\033\\' "$s"; fi
  sleep 0.1
done; echo TITLE-END; sleep 30`
	info, err := c.Create(CreateSpec{CWD: shortTemp(t), Command: []string{"/bin/bash", "-c", script}})
	if err != nil {
		t.Fatal(err)
	}
	s, _, err := c.Attach(info.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	time.Sleep(200 * time.Millisecond)
	c.Input(info.ID, []byte("go\n"))
	start := time.Now()
	out, events := readUntilLong(t, s, "TITLE-END", 15*time.Second)
	elapsed := time.Since(start).Seconds()
	var titles []string
	for _, ev := range events {
		if ev.Type == "title" {
			titles = append(titles, ev.Title)
		}
	}
	if float64(len(titles)) > 2*elapsed || len(titles) != 1 || titleSignature(titles[0]) != "Pi: fix the build" {
		t.Fatalf("title events on the stream in %.1fs: %q", elapsed, titles)
	}
	// Subscription: titles of this terminal, drained for a moment.
	var subTitles int
	drain := time.After(300 * time.Millisecond)
loop:
	for {
		select {
		case ev, ok := <-sub:
			if !ok {
				break loop
			}
			if ev.Type == "title" && ev.ID == info.ID {
				subTitles++
			}
		case <-drain:
			break loop
		}
	}
	if float64(subTitles) > 2*elapsed || subTitles != 1 {
		t.Fatalf("title events on the subscription: %d in %.1fs", subTitles, elapsed)
	}
	// The stream: exactly the program's sequences, byte for byte.
	osc0, osc2 := strings.Count(out, "\x1b]0;"), strings.Count(out, "\x1b]2;")
	if osc0 != frames/2 || osc2 != frames/2 || strings.Count(out, "\x1b]") != frames {
		t.Fatalf("title sequences in the stream: OSC0 %d OSC2 %d total %d", osc0, osc2, strings.Count(out, "\x1b]"))
	}
	if !strings.Contains(out, "\x1b]2;⠙ Pi: fix the build\x1b\\") || !strings.Contains(out, "\x1b]0;⠹ Pi: fix the build\x07") {
		t.Fatalf("a title sequence was rewritten: %q", clip([]byte(out)))
	}
}

// readUntilLong is readUntil with a caller-chosen timeout.
func readUntilLong(t *testing.T, s *Stream, want string, timeout time.Duration) (string, []Event) {
	t.Helper()
	var out bytes.Buffer
	var events []Event
	done := make(chan error, 1)
	go func() {
		for {
			data, ev, err := s.Next()
			if err != nil {
				done <- err
				return
			}
			if ev != nil {
				events = append(events, *ev)
				continue
			}
			out.Write(data)
			if strings.Contains(out.String(), want) {
				done <- nil
				return
			}
		}
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("stream ended before %q: %v", want, err)
		}
	case <-time.After(timeout):
		s.Close()
		<-done
		t.Fatalf("timed out waiting for %q; output %q", want, clip(out.Bytes()))
	}
	return out.String(), events
}

// utmpUsers returns the USER_PROCESS records of the utmp file by ut_line
// (struct utmp of glibc on Linux: 384 bytes, ut_type at 0, ut_line [32] at
// 8), each record as its raw bytes.
func utmpUsers(t *testing.T, path string) map[string][]string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Skipf("no utmp: %v", err)
	}
	const size, userProcess = 384, 7
	lines := map[string][]string{}
	for off := 0; off+size <= len(b); off += size {
		rec := b[off : off+size]
		if int16(binary.LittleEndian.Uint16(rec[0:2])) != userProcess {
			continue
		}
		line := rec[8:40]
		if i := bytes.IndexByte(line, 0); i >= 0 {
			line = line[:i]
		}
		lines[string(line)] = append(lines[string(line)], string(rec))
	}
	return lines
}

func whoLines() map[string]bool {
	out := map[string]bool{}
	if path, err := exec.LookPath("who"); err == nil {
		b, _ := exec.Command(path).Output()
		for _, l := range strings.Split(string(b), "\n") {
			out[l] = true
		}
	}
	return out
}

// OR-9: ptyd's PTYs are not registered in utmp/wtmp (tmux registers every
// pane through libutempter, so syslog's *.emerg wall broadcasts land in
// them and garble TUIs). Three new terminals must not show up in utmp or
// in `who`.
//
// Mutation: register each PTY with the utempter helper in Server.create
// (and deregister it in terminal.close) → red.
func TestRegressOR9TerminalsAreNotInUtmp(t *testing.T) {
	t.Parallel()
	utmp := "/var/run/utmp"
	// Stale records of closed tmux panes stay in utmp and a new PTY may get
	// their number: only records written after this point count.
	baseline := map[string]bool{}
	for _, recs := range utmpUsers(t, utmp) { // skips when there is none
		for _, r := range recs {
			baseline[r] = true
		}
	}
	whoBefore := whoLines()
	c, _ := startDaemon(t)
	var ttys []string
	var ids []string
	for i := 0; i < 3; i++ {
		info, err := c.Create(CreateSpec{CWD: shortTemp(t), Command: []string{"/bin/sh", "-c", "tty; echo TTY-DONE; sleep 30"}})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, info.ID)
		s, _, err := c.Attach(info.ID)
		if err != nil {
			t.Fatal(err)
		}
		out, _ := readUntil(t, s, "TTY-DONE")
		s.Close()
		tty := ""
		for _, l := range strings.Split(out, "\n") {
			if l = strings.TrimSpace(l); strings.HasPrefix(l, "/dev/pts/") {
				tty = strings.TrimPrefix(l, "/dev/")
			}
		}
		if tty == "" {
			t.Fatalf("no tty in %q", out)
		}
		ttys = append(ttys, tty)
	}
	defer func() {
		// End them through ptyd (not by killing the daemon) so their
		// close path runs.
		for _, id := range ids {
			c.Kill(id)
		}
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if list, err := c.List(); err == nil && len(list) == 0 {
				break
			}
		}
	}()
	users := utmpUsers(t, utmp)
	whoAfter := whoLines()
	for _, tty := range ttys {
		for _, r := range users[tty] {
			if !baseline[r] {
				t.Errorf("%s is registered in %s", tty, utmp)
			}
		}
		for l := range whoAfter {
			if f := strings.Fields(l); len(f) > 1 && f[1] == tty && !whoBefore[l] {
				t.Errorf("who lists %s: %s", tty, l)
			}
		}
	}
}
