package slots

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/procid"
	"loom/internal/testisolate"
)

// helperEnv makes the test binary act as `loomd slot run`: Acquire, then Exec.
const helperEnv = "SLOTS_TEST_HELPER"

type helperSpec struct {
	Name string
	High bool
	Argv []string
}

func TestMain(m *testing.M) {
	if spec := os.Getenv(helperEnv); spec != "" {
		os.Exit(helper(spec))
	}
	os.Exit(testisolate.Main(m.Run))
}

func helper(raw string) int {
	var s helperSpec
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return 90
	}
	pollInterval, staleGrace = 20*time.Millisecond, 200*time.Millisecond
	os.Unsetenv(helperEnv)
	h, err := Acquire(context.Background(), Request{Name: s.Name, High: s.High, Command: s.Argv, Progress: func(p Progress) {
		fmt.Fprintf(os.Stderr, "wait ahead=%d busy=%d max=%d\n", p.Ahead, p.Busy, p.Max)
	}})
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 3
	}
	fmt.Fprintf(os.Stderr, "acquired slot=%d nested=%v\n", h.Slot, h.Nested)
	err = Exec(h, s.Argv)
	fmt.Fprintln(os.Stderr, "exec:", err)
	return 4
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

type proc struct {
	cmd    *exec.Cmd
	stderr *syncBuffer
	done   chan error
}

type fixture struct {
	t     *testing.T
	dir   string
	gates map[string]*testisolate.Gate
}

func newFixture(t *testing.T, config string) *fixture {
	testisolate.RequirePrivate(t)
	f := &fixture{t: t, dir: t.TempDir(), gates: make(map[string]*testisolate.Gate)}
	t.Setenv("XDG_STATE_HOME", filepath.Join(f.dir, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(f.dir, "config"))
	t.Setenv("LOOM_RUN_ID", "")
	f.config(config)
	return f
}

func (f *fixture) config(body string) {
	f.t.Helper()
	dir := filepath.Join(f.dir, "config", "loom")
	if err := os.MkdirAll(dir, 0700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(body), 0600); err != nil {
		f.t.Fatal(err)
	}
}

// hold starts a waiter whose command records its id in order, then holds the
// place until release(id).
func (f *fixture) hold(id string, high bool, env ...string) *proc {
	gate := testisolate.NewGate(f.t)
	f.gates[id] = gate
	script := fmt.Sprintf(`echo %s >> %s/order; touch %s/started.%s; exec %s`, id, f.dir, f.dir, id, gate.Command())
	return f.run(high, []string{"sh", "-c", script}, env...)
}

func (f *fixture) run(high bool, argv []string, env ...string) *proc {
	f.t.Helper()
	spec, _ := json.Marshal(helperSpec{Name: "heavy", High: high, Argv: argv})
	p := &proc{cmd: exec.Command(os.Args[0]), stderr: &syncBuffer{}, done: make(chan error, 1)}
	p.cmd.Env = append(append(os.Environ(), helperEnv+"="+string(spec)), env...)
	p.cmd.Stderr = p.stderr
	if err := p.cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	go func() { p.done <- p.cmd.Wait() }()
	f.t.Cleanup(func() {
		p.cmd.Process.Kill()
		<-p.done
	})
	return p
}

// exited waits for p to end and returns its error; the cleanup then finds
// it already reaped.
func exited(t *testing.T, p *proc) error {
	t.Helper()
	select {
	case err := <-p.done:
		p.done <- nil
		return err
	case <-time.After(15 * time.Second):
		t.Fatalf("process did not exit:\n%s", p.stderr)
		return nil
	}
}

func (f *fixture) release(id string) {
	f.gates[id].Release()
}

func (f *fixture) started(id string) bool {
	_, err := os.Stat(filepath.Join(f.dir, "started."+id))
	return err == nil
}

func (f *fixture) order() string {
	b, _ := os.ReadFile(filepath.Join(f.dir, "order"))
	return strings.Join(strings.Fields(string(b)), " ")
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waiting waits until p reported a wait with this view.
func waiting(t *testing.T, p *proc, view string) {
	t.Helper()
	waitFor(t, "wait "+view, func() bool { return strings.Contains(p.stderr.String(), "wait "+view) })
}

// writeLead records a Leader run whose wrapper is process pid.
func writeLead(t *testing.T, run string, leader bool, pid int, start string, exited bool) {
	t.Helper()
	if err := store.Create(model.Manifest{Version: 1, ID: run, Created: time.Now().UTC(), Leader: leader, LaunchID: "launch-1"}); err != nil {
		t.Fatal(err)
	}
	rt := model.Runtime{LaunchID: "launch-1", PID: pid, ProcessStart: start, Started: time.Now().UTC()}
	if exited {
		now := time.Now().UTC()
		rt.Exited = &now
	}
	if err := store.Write(run, "runtime.json", rt); err != nil {
		t.Fatal(err)
	}
}

// Arrival order, except that a verified Lead's --priority high goes first.
func TestQueueServesHighPriorityThenArrival(t *testing.T) {
	f := newFixture(t, `{"slots":{"heavy":{"max":1}}}`)
	writeLead(t, "20261106-000000-aaaaaaaa", true, os.Getpid(), procid.Start(os.Getpid()), false)
	f.hold("A", false)
	waitFor(t, "A holds", func() bool { return f.started("A") })
	b := f.hold("B", false)
	waiting(t, b, "ahead=0 busy=1")
	c := f.hold("C", false)
	waiting(t, c, "ahead=1 busy=1")
	d := f.hold("D", true, "LOOM_RUN_ID=20261106-000000-aaaaaaaa")
	waiting(t, d, "ahead=0 busy=1")
	for _, next := range [][2]string{{"A", "D"}, {"D", "B"}, {"B", "C"}} {
		f.release(next[0])
		waitFor(t, next[1]+" holds", func() bool { return f.started(next[1]) })
	}
	f.release("C")
	if got := f.order(); got != "A D B C" {
		t.Fatalf("order = %q", got)
	}
}

// LOOM_RUN_ID is self-reported: only a running Leader whose wrapper is an
// ancestor of the caller counts.
func TestPriorityHighNeedsTheLeadersProcessTree(t *testing.T) {
	newFixture(t, `{"slots":{"heavy":{"max":1}}}`)
	other := exec.Command("sleep", "30")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { other.Process.Kill(); other.Wait() }()
	self, otherPID := os.Getpid(), other.Process.Pid
	waitFor(t, "sleep identity", func() bool { return procid.Start(otherPID) != "" })
	for i, c := range []struct {
		name   string
		leader bool
		pid    int
		start  string
		exited bool
		want   string // "" accepts
	}{
		{"leader ancestor", true, self, procid.Start(self), false, ""},
		{"not a leader", false, self, procid.Start(self), false, "不是 Leader"},
		{"forged: leader elsewhere", true, otherPID, procid.Start(otherPID), false, "不能自报"},
		{"leader exited", true, self, procid.Start(self), true, "没有在运行"},
		{"pid reused", true, self, "1", false, "没有在运行"},
	} {
		run := fmt.Sprintf("20261106-000000-0000000%d", i)
		writeLead(t, run, c.leader, c.pid, c.start, c.exited)
		t.Setenv("LOOM_RUN_ID", run)
		got, err := callerLead()
		if c.want == "" && (err != nil || got != run) || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: callerLead() = %q, %v; want %q", c.name, got, err, c.want)
		}
	}
	t.Setenv("LOOM_RUN_ID", "")
	if _, err := callerLead(); err == nil || !strings.Contains(err.Error(), "没有 LOOM_RUN_ID") {
		t.Errorf("no run: %v", err)
	}
}

// The command's children inherit the place: it is held until the last of
// them exits, not when the command itself does.
func TestPlaceHeldUntilTheWholeTreeExits(t *testing.T) {
	f := newFixture(t, `{"slots":{"heavy":{"max":1}}}`)
	// Closing the gate also cancels the background child on test failure.
	gate := testisolate.NewGate(t)
	f.gates["bg"] = gate
	child := fmt.Sprintf(`(touch %s/started.bg; exec %s) >/dev/null 2>&1 & exit 0`, f.dir, gate.Command())
	t.Cleanup(func() { f.release("bg") })
	a := f.run(false, []string{"sh", "-c", child})
	if err := exited(t, a); err != nil {
		t.Fatalf("A: %v %s", err, a.stderr)
	}
	waitFor(t, "background child", func() bool { return f.started("bg") })
	b := f.hold("B", false)
	waiting(t, b, "ahead=0 busy=1")
	time.Sleep(100 * time.Millisecond) // several polls of B
	if f.started("B") {
		t.Fatal("B started while A's background child held the place")
	}
	f.release("bg")
	waitFor(t, "B holds", func() bool { return f.started("B") })
	f.release("B")
}

// Killed waiters and holders leave nothing behind: the next waiter gets the
// place and the queue ends empty.
func TestKilledWaiterAndHolderLeaveNothing(t *testing.T) {
	f := newFixture(t, `{"slots":{"heavy":{"max":1}}}`)
	a := f.hold("A", false)
	waitFor(t, "A holds", func() bool { return f.started("A") })
	b := f.hold("B", false)
	waiting(t, b, "ahead=0 busy=1")
	c := f.hold("C", false)
	waiting(t, c, "ahead=1 busy=1")
	for _, p := range []*proc{b, a} {
		p.cmd.Process.Signal(syscall.SIGKILL)
		exited(t, p)
	}
	waitFor(t, "C holds", func() bool { return f.started("C") })
	f.release("C")
	exited(t, c)
	queue := filepath.Join(f.dir, "state", "loom", "slots", "heavy", "queue")
	if left, _ := os.ReadDir(queue); len(left) != 0 {
		t.Fatalf("queue left %d tickets", len(left))
	}
	list, err := List()
	if err != nil || len(list) != 1 || len(list[0].Holders)+len(list[0].Waiting) != 0 {
		t.Fatalf("List = %+v, %v", list, err)
	}
}

// Lowering max while places are held: a waiter that sees a free index below
// the new max still waits until fewer than max places are held.
func TestLoweredMaxNeverAdmitsMore(t *testing.T) {
	f := newFixture(t, `{"slots":{"heavy":{"max":2}}}`)
	f.hold("A", false)
	waitFor(t, "A holds", func() bool { return f.started("A") })
	f.hold("B", false)
	waitFor(t, "B holds", func() bool { return f.started("B") })
	f.config(`{"slots":{"heavy":{"max":1}}}`)
	c := f.hold("C", false)
	waiting(t, c, "ahead=0 busy=2 max=1")
	f.release("A")
	waiting(t, c, "ahead=0 busy=1 max=1")
	if f.started("C") {
		t.Fatal("C started with B still holding and max=1")
	}
	f.release("B")
	waitFor(t, "C holds", func() bool { return f.started("C") })
	f.release("C")
}

// A held command calling slot run again runs at once, also when the state
// directory is reached through a symlink.
func TestNestedRunInsideAPlaceDoesNotWait(t *testing.T) {
	f := newFixture(t, `{"slots":{"heavy":{"max":1}}}`)
	link := filepath.Join(f.dir, "state-link")
	if err := os.Symlink(filepath.Join(f.dir, "state"), link); err != nil {
		t.Fatal(err)
	}
	spec, _ := json.Marshal(helperSpec{Name: "heavy", Argv: []string{"touch", filepath.Join(f.dir, "inner")}})
	// timeout: an inner run that waits for the outer one's place would wait forever.
	inner := fmt.Sprintf(`XDG_STATE_HOME=%s %s=%q timeout 5 %q`, link, helperEnv, string(spec), os.Args[0])
	a := f.run(false, []string{"sh", "-c", inner})
	if err := exited(t, a); err != nil {
		t.Fatalf("outer: %v %s", err, a.stderr)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "inner")); err != nil || !strings.Contains(a.stderr.String(), "nested=true") {
		t.Fatalf("inner run: %v\n%s", err, a.stderr)
	}
}

func TestConfigRejectsBadNamesAndMax(t *testing.T) {
	f := newFixture(t, `{}`)
	for _, c := range []struct{ body, want string }{
		{`{"slots":{"heavy":{"max":2},"swift":{"max":1}}}`, ""},
		{`{"slots":{"he*vy":{"max":1}}}`, "名额名"},
		{`{"slots":{"a?":{"max":1}}}`, "名额名"},
		{`{"slots":{"[x]":{"max":1}}}`, "名额名"},
		{`{"slots":{"../x":{"max":1}}}`, "名额名"},
		{`{"slots":{".hidden":{"max":1}}}`, "名额名"},
		{`{"slots":{"heavy":{"max":0}}}`, "正整数"},
		{`{"slots":{"heavy":{}}}`, "正整数"},
		{`{"slots":["heavy"]}`, "格式不对"},
	} {
		f.config(c.body)
		_, err := Config()
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v; want %q", c.body, err, c.want)
		}
	}
	f.config(`{"slots":{"heavy":{"max":1}}}`)
	if _, err := Acquire(context.Background(), Request{Name: "swift"}); err == nil || !strings.Contains(err.Error(), ErrUnknown.Error()) {
		t.Errorf("undefined slot: %v", err)
	}
}

// GET /api/slots shows holders and waiters and changes nothing: a dead
// ticket (ordered after B's, so B does not clean it) is skipped, not removed.
func TestAPIListsHoldersAndWaitersReadOnly(t *testing.T) {
	f := newFixture(t, `{"slots":{"heavy":{"max":1}}}`)
	f.hold("A", false)
	waitFor(t, "A holds", func() bool { return f.started("A") })
	b := f.hold("B", false)
	waiting(t, b, "ahead=0 busy=1")
	queue := filepath.Join(f.dir, "state", "loom", "slots", "heavy", "queue")
	dead := filepath.Join(queue, "1-99999999999999999999-1")
	if err := os.WriteFile(dead, []byte(`{"pid":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	API{}.Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/slots", nil))
	var got struct{ Slots []Status }
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	s := got.Slots[0]
	if s.Name != "heavy" || s.Max != 1 || len(s.Holders) != 1 || !s.Holders[0].Alive || s.Holders[0].Acquired == nil ||
		len(s.Waiting) != 1 || s.Waiting[0].PID != b.cmd.Process.Pid || s.Waiting[0].Command[0] != "sh" {
		t.Fatalf("slots = %s", rec.Body)
	}
	if _, err := os.Stat(dead); err != nil {
		t.Fatalf("listing removed a ticket: %v", err)
	}
}
