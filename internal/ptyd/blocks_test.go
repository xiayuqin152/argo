package ptyd

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func feedAll(v *vt, chunks ...string) []oscMark {
	var out []oscMark
	for _, c := range chunks {
		v.Feed([]byte(c))
		out = append(out, v.marks...)
	}
	return out
}

func TestMarksAreParsedAcrossChunksWithOffsetsAndCwd(t *testing.T) {
	t.Parallel()
	v := newVT()
	prompt := "\x1b]7;file://h/w\x07\x1b]133;A\x07$ "
	marks := feedAll(v, prompt, "ls\r\n\x1b]133;E;l", "s -l\x07\x1b]13", "3;C\x07out\r\n\x1b]133;D;2\x1b\\", "\x1b]133;B\x07\x1b]133;Z\x07\x1b]133;Cx\x07")
	if len(marks) != 4 {
		t.Fatalf("marks %+v", marks)
	}
	want := []struct {
		kind byte
		arg  string
		end  string // the stream up to the mark ends with this
	}{{'A', "", "\x1b]133;A\x07"}, {'E', "s -l", "\x1b]133;E;ls -l\x07"}, {'C', "", "\x1b]133;C\x07"}, {'D', "2", "\x1b]133;D;2\x1b\\"}}
	stream := strings.Join([]string{prompt, "ls\r\n\x1b]133;E;l", "s -l\x07\x1b]13", "3;C\x07out\r\n\x1b]133;D;2\x1b\\"}, "")
	for i, w := range want {
		m := marks[i]
		if m.kind != w.kind || (w.kind != 'E' && m.arg != w.arg) || m.cwd != "/w" {
			t.Fatalf("mark %d: %+v", i, m)
		}
		if !strings.HasSuffix(stream[:m.off], w.end) {
			t.Fatalf("mark %d at %d: stream there ends %q", i, m.off, stream[max(0, m.off-20):m.off])
		}
	}
	if marks[1].arg != "ls -l" {
		t.Fatalf("E arg %q", marks[1].arg)
	}
}

func TestBlockLogStates(t *testing.T) {
	t.Parallel()
	var l blockLog
	t0 := time.Unix(1000, 0)
	step := func(kind byte, arg string, off int64, ms int, cwd string) []Block {
		return l.apply(oscMark{kind, arg, off, cwd}, t0.Add(time.Duration(ms)*time.Millisecond))
	}
	if ch := step('A', "", 10, 0, "/a"); len(ch) != 1 || ch[0].Seq != 1 || ch[0].State != "prompt" || ch[0].Prompt != 10 {
		t.Fatalf("A: %+v", ch)
	}
	// An empty line: D without C changes nothing, the next A moves the prompt.
	if ch := step('D', "0", 15, 0, "/a"); ch != nil {
		t.Fatalf("D at a prompt: %+v", ch)
	}
	if ch := step('A', "", 20, 0, "/a"); len(ch) != 1 || ch[0].Seq != 1 || ch[0].Prompt != 20 {
		t.Fatalf("second A: %+v", ch)
	}
	step('E', "make\x1b[31m\ttest", 30, 0, "/a")
	ch := step('C', "", 40, 100, "/a")
	if len(ch) != 1 || ch[0].State != "running" || ch[0].Start != 40 || ch[0].Command != "make [31m test" || ch[0].CWD != "/a" || ch[0].Started == nil {
		t.Fatalf("C: %+v", ch)
	}
	if step('C', "", 45, 100, "/a") != nil {
		t.Fatal("a repeated C must not start another block")
	}
	ch = step('D', "2", 90, 1600, "/a")
	if len(ch) != 1 || ch[0].State != "done" || ch[0].End != 90 || ch[0].Exit == nil || *ch[0].Exit != 2 || ch[0].Duration == nil || *ch[0].Duration != 1500 {
		t.Fatalf("D: %+v", ch)
	}
	// The returned blocks are copies.
	*ch[0].Exit = 99
	if *l.list[0].Exit != 2 {
		t.Fatal("apply returned shared state")
	}
	// The E text belongs to the next command only.
	step('A', "", 100, 0, "/b")
	if ch := step('C', "", 110, 0, "/b"); ch[0].Command != "" || ch[0].Seq != 2 || ch[0].CWD != "/b" {
		t.Fatalf("stale command: %+v", ch)
	}
	// A prompt without D ends the running command with no status.
	ch = step('A', "", 200, 0, "/b")
	if len(ch) != 2 || ch[0].Seq != 2 || ch[0].State != "done" || ch[0].Exit != nil || ch[1].Seq != 3 || ch[1].State != "prompt" {
		t.Fatalf("A while running: %+v", ch)
	}
	// C with no prompt mark (an integration that sends only C and D).
	step('C', "", 210, 0, "")
	step('D', "x", 220, 0, "")
	if ch := step('C', "", 230, 0, ""); ch[0].Seq != 4 || ch[0].Prompt != 0 {
		t.Fatalf("C without A: %+v", ch)
	}
	if l.list[2].Exit != nil {
		t.Fatal("a non-numeric status must stay unknown")
	}
	// Pruning keeps the newest block and the ones still in the buffer.
	l.prune(205)
	if len(l.list) != 2 || l.list[0].Seq != 3 {
		t.Fatalf("prune: %+v", l.list)
	}
	l.prune(1 << 40)
	if len(l.list) != 1 || l.list[0].Seq != 4 {
		t.Fatalf("prune keeps the newest: %+v", l.list)
	}
}

func TestMarksCwdComesFromOsc7AcrossFeeds(t *testing.T) {
	t.Parallel()
	v := newVT()
	// OSC 7 arrives in one read and the OSC 133 mark in the next: the
	// directory must still be attached to the mark.
	v.Feed([]byte("\x1b]7;file://host/a%20b\x07"))
	if len(v.marks) != 0 || v.lastCwd != "/a b" {
		t.Fatalf("osc 7: marks %+v cwd %q", v.marks, v.lastCwd)
	}
	v.Feed([]byte("$ \x1b]133;A\x07"))
	if len(v.marks) != 1 || v.marks[0].cwd != "/a b" || v.marks[0].kind != 'A' {
		t.Fatalf("A: %+v", v.marks)
	}
	// C and D in the same read as output keep the directory seen at C; a
	// later OSC 7 only affects later marks.
	v.Feed([]byte("\x1b]133;C\x07out\x1b]133;D;0\x07"))
	if len(v.marks) != 2 || v.marks[0].cwd != "/a b" || v.marks[1].cwd != "/a b" || v.marks[1].arg != "0" {
		t.Fatalf("C/D: %+v", v.marks)
	}
	v.Feed([]byte("\x1b]7;file://h/a/b\x07\x1b]133;A\x1b\\\x1b]133;B\x07\x1b]133;Z\x07"))
	if len(v.marks) != 1 || v.marks[0].cwd != "/a/b" {
		t.Fatalf("new cwd / ignored marks: %+v", v.marks)
	}
	// A malformed OSC 7 does not forget the last good directory.
	v.Feed([]byte("\x1b]7;not-a-file-url\x07\x1b]133;C\x07"))
	if len(v.marks) != 1 || v.marks[0].cwd != "/a/b" {
		t.Fatalf("malformed osc 7: %+v", v.marks)
	}
}

func TestBlockLogExitCodesAndDuration(t *testing.T) {
	t.Parallel()
	ptr := func(n int) *int { return &n }
	cases := []struct {
		arg  string
		want *int
	}{
		{"", nil}, {"x", nil}, {"-1", nil}, {"256", nil}, {"0", ptr(0)}, {"7", ptr(7)}, {" 12 ", ptr(12)},
	}
	for _, c := range cases {
		var l blockLog
		t0 := time.Unix(100, 0)
		l.apply(oscMark{kind: 'A', off: 10}, t0)
		l.apply(oscMark{kind: 'C', off: 20}, t0)
		l.apply(oscMark{kind: 'D', arg: c.arg, off: 30}, t0.Add(1500*time.Millisecond))
		b := l.list[0]
		if c.want == nil {
			if b.Exit != nil {
				t.Fatalf("exit %q: %+v", c.arg, b)
			}
		} else if b.Exit == nil || *b.Exit != *c.want {
			t.Fatalf("exit %q: %+v", c.arg, b)
		}
		if b.Duration == nil || *b.Duration != 1500 {
			t.Fatalf("duration %q: %+v", c.arg, b)
		}
	}
	// D without a running command (an empty line) changes nothing.
	var l blockLog
	l.apply(oscMark{kind: 'A', off: 10}, time.Now())
	if ch := l.apply(oscMark{kind: 'D', arg: "0", off: 20}, time.Now()); ch != nil {
		t.Fatalf("D at the prompt: %+v", ch)
	}
}

func TestBlockPruneAndSince(t *testing.T) {
	t.Parallel()
	var l blockLog
	mk := func(seq int64, prompt, start, end int64, state string) {
		b := Block{Seq: seq, State: state, Prompt: prompt, Start: start, End: end}
		l.list = append(l.list, b)
	}
	mk(1, 10, 20, 30, "done")
	mk(2, 40, 50, 60, "done")
	mk(3, 70, 0, 0, "prompt")

	l.prune(35) // block 1's output is no longer in the replay buffer
	if len(l.list) != 2 || l.list[0].Seq != 2 {
		t.Fatalf("prune: %+v", l.list)
	}
	if got := l.since(35); len(got) != 2 || got[0].Seq != 2 || got[1].Seq != 3 {
		t.Fatalf("since 35: %+v", got)
	}
	// A done block that ended before start is no longer listed; the newest
	// block (a prompt waiting for input) always is.
	if got := l.since(61); len(got) != 1 || got[0].Seq != 3 {
		t.Fatalf("since 61: %+v", got)
	}
	if got := l.since(1 << 40); len(got) != 1 || got[0].Seq != 3 {
		t.Fatalf("since beyond: %+v", got)
	}
	// A block straddling start keeps sending its end mark.
	mk(4, 80, 90, 100, "done")
	if got := l.since(95); len(got) < 1 || got[len(got)-1].Seq != 4 {
		t.Fatalf("since straddling: %+v", got)
	}
	l.prune(1 << 40) // only the newest block survives, even when it is done
	if len(l.list) != 1 || l.list[0].Seq != 4 {
		t.Fatalf("prune newest: %+v", l.list)
	}
}

func TestBlockLogBounds(t *testing.T) {
	t.Parallel()
	var l blockLog
	long := strings.Repeat("<", 3000) + "é"
	cwd := "/" + strings.Repeat("<", maxOSC) // OSC 7 text is terminal output too
	for i := int64(0); i < maxBlocks+50; i++ {
		l.apply(oscMark{kind: 'E', arg: long}, time.Now())
		l.apply(oscMark{kind: 'C', off: 10 * (i + 1), cwd: cwd}, time.Now())
		l.apply(oscMark{kind: 'D', arg: "0", off: 10*(i+1) + 5}, time.Now())
	}
	if len(l.list) != maxBlocks || l.list[len(l.list)-1].Seq != maxBlocks+50 {
		t.Fatalf("kept %d, last %d", len(l.list), l.list[len(l.list)-1].Seq)
	}
	if c := l.list[0].Command; len(c) != maxBlockCommand || strings.ContainsRune(c, '�') {
		t.Fatalf("command of %d bytes", len(c))
	}
	snap := l.since(0)
	if len(snap) == 0 || len(snap) > snapshotBlocks || snap[len(snap)-1].Seq != maxBlocks+50 {
		t.Fatalf("snapshot of %d", len(snap))
	}
	b, _ := json.Marshal(Event{Type: "snapshot", Blocks: snap})
	if len(b) > MaxFrame/2 {
		t.Fatalf("a snapshot of %d bytes", len(b))
	}
	if got, state := cleanCommand("a\u0085b\x7f\xffc"); got != "a b �c" || state != "normalized" {
		t.Fatalf("cleanCommand %q, state %q", got, state)
	}
}

// blockTap reads a stream, checking that every block event arrives exactly
// at the offset of its mark (the bytes before it in the stream end there).
type blockTap struct {
	t      *testing.T
	s      *Stream
	pos    int64 // stream offset of the next output byte
	skip   int   // mode prefix bytes still to come
	out    strings.Builder
	blocks map[int64]Block
	snap   *Event
}

func newBlockTap(t *testing.T, s *Stream) *blockTap {
	return &blockTap{t: t, s: s, blocks: map[int64]Block{}}
}

// until reads until cond holds.
func (bt *blockTap) until(what string, cond func() bool) {
	bt.t.Helper()
	done := make(chan error, 1)
	go func() {
		for !cond() {
			data, ev, err := bt.s.Next()
			if err != nil {
				done <- err
				return
			}
			switch {
			case ev != nil && ev.Type == "snapshot":
				e := *ev
				bt.snap, bt.pos, bt.skip = &e, ev.Offset, ev.Prefix
				for _, b := range ev.Blocks {
					bt.blocks[b.Seq] = b
				}
			case ev != nil && ev.Type == "block":
				b := *ev.Block
				at := map[string]int64{"prompt": b.Prompt, "running": b.Start, "done": b.End}[b.State]
				if at != bt.pos {
					done <- &RemoteError{Msg: "block " + b.State + " event off its mark"}
					return
				}
				bt.blocks[b.Seq] = b
			case ev == nil && bt.skip > 0:
				bt.skip = 0
			case ev == nil:
				bt.pos += int64(len(data))
				bt.out.Write(data)
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			bt.t.Fatalf("%s: %v; output %q", what, err, bt.out.String())
		}
	case <-time.After(8 * time.Second):
		bt.s.Close()
		<-done
		bt.t.Fatalf("%s: timed out; blocks %+v output %q", what, bt.blocks, bt.out.String())
	}
}

func (bt *blockTap) done(n int) bool {
	c := 0
	for _, b := range bt.blocks {
		if b.State == "done" {
			c++
		}
	}
	return c >= n
}

// With history turned off bash keeps the last entry around; the E mark must
// not repeat that stale line for commands it does not record.
func TestBashWithoutHistoryHasNoCommandLine(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	base := shortTemp(t)
	home, state := filepath.Join(base, "home"), filepath.Join(base, "state")
	os.MkdirAll(home, 0700)
	os.WriteFile(filepath.Join(home, ".bash_profile"), []byte("PS1='$ '\nHISTFILE=/dev/null\n"), 0600)
	c, _ := startDaemon(t, "HOME="+home, "XDG_STATE_HOME="+state, "LOOM_PTYD_TEST_SHELL=/bin/bash")
	info, err := c.Create(CreateSpec{CWD: home})
	if err != nil {
		t.Fatal(err)
	}
	s, _, err := c.AttachWith(info.ID, AttachOptions{Flow: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	bt := newBlockTap(t, s)
	bt.until("first prompt", func() bool { return len(bt.blocks) == 1 })
	for i, cmd := range []string{"echo one\n", "set +o history\n", "echo two\n", "set -o history\n", "echo three\n"} {
		s.Write([]byte(cmd))
		n := i + 1
		bt.until(cmd, func() bool { return bt.done(n) })
	}
	s.Ack(1 << 20)
	if got := bt.blocks[2].Command; got != "set +o history" {
		t.Fatalf("recorded command: %q", got)
	}
	for _, seq := range []int64{3, 4} {
		if got := bt.blocks[seq].Command; got != "" {
			t.Fatalf("command %d while history was off: %q", seq, got)
		}
	}
	if got := bt.blocks[5].Command; got != "echo three" {
		t.Fatalf("command after history came back: %q", got)
	}
}

// A real bash with Loom's rc file: each command becomes a block with its
// command line, directory, status and duration, delivered in the stream at
// its marks; a command history leaves out has no command line; a new attach
// gets the buffered blocks in its snapshot.
func TestBashCommandBlocks(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	base := shortTemp(t)
	home, state := filepath.Join(base, "home"), filepath.Join(base, "state")
	os.MkdirAll(home, 0700)
	os.WriteFile(filepath.Join(home, ".bash_profile"), []byte("PS1='$ '\nHISTFILE=/dev/null\nHISTCONTROL=ignorespace\n"), 0600)
	c, _ := startDaemon(t, "HOME="+home, "XDG_STATE_HOME="+state, "LOOM_PTYD_TEST_SHELL=/bin/bash")
	dir := filepath.Join(base, "work")
	os.MkdirAll(filepath.Join(dir, "sub"), 0755)
	info, err := c.Create(CreateSpec{CWD: dir})
	if err != nil {
		t.Fatal(err)
	}
	s, _, err := c.AttachWith(info.ID, AttachOptions{Flow: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	bt := newBlockTap(t, s)
	bt.until("first prompt", func() bool { return len(bt.blocks) == 1 })
	s.Write([]byte("sleep 0.3; false\n"))
	bt.until("false", func() bool { return bt.done(1) })
	s.Write([]byte(" echo hid'den'\n"))
	bt.until("hidden", func() bool { return bt.done(2) })
	s.Write([]byte("cd sub; printf 'é\\n'; (exit 7)\n"))
	bt.until("cd", func() bool { return bt.done(3) && len(bt.blocks) == 4 })
	s.Ack(1 << 20)

	b1, b2, b3, b4 := bt.blocks[1], bt.blocks[2], bt.blocks[3], bt.blocks[4]
	if b1.Command != "sleep 0.3; false" || b1.Exit == nil || *b1.Exit != 1 || b1.CWD != dir || b1.Duration == nil || *b1.Duration < 250 {
		t.Fatalf("block 1: %+v", b1)
	}
	if !(b1.Prompt < b1.Start && b1.Start < b1.End && b1.End < b2.Prompt) {
		t.Fatalf("offsets: %+v %+v", b1, b2)
	}
	if b2.Command != "" || b2.Exit == nil || *b2.Exit != 0 {
		t.Fatalf("block 2 (left out of history): %+v", b2)
	}
	if b3.Command != "cd sub; printf 'é\\n'; (exit 7)" || *b3.Exit != 7 || b3.CWD != dir {
		t.Fatalf("block 3: %+v", b3)
	}
	if b4.State != "prompt" {
		t.Fatalf("block 4: %+v", b4)
	}
	out := bt.out.String()
	// The output of block 3 is the bytes between its start and end marks.
	snapStart := bt.snap.Offset
	if seg := out[b3.Start-snapStart : b3.End-snapStart]; !strings.Contains(seg, "é\r\n") || strings.Contains(seg, "133;C") {
		t.Fatalf("block 3 output %q", seg)
	}

	// A second view gets the blocks in its snapshot, then the next ones live.
	s2, _, err := c.Attach(info.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	bt2 := newBlockTap(t, s2)
	bt2.until("snapshot", func() bool { return bt2.snap != nil })
	if len(bt2.snap.Blocks) != 4 || bt2.snap.Blocks[2].Command != b3.Command || bt2.snap.Blocks[3].State != "prompt" {
		t.Fatalf("snapshot blocks %+v", bt2.snap.Blocks)
	}
	s2.Write([]byte("pwd\n"))
	bt2.until("pwd", func() bool { return bt2.done(4) })
	if b := bt2.blocks[4]; b.Command != "pwd" || b.CWD != filepath.Join(dir, "sub") || *b.Exit != 0 {
		t.Fatalf("block 4 live: %+v", b)
	}
	// Resuming after an offset also lists the buffered blocks.
	since := bt2.pos
	s3, _, err := c.AttachWith(info.ID, AttachOptions{Since: &since})
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	bt3 := newBlockTap(t, s3)
	bt3.until("resume", func() bool { return bt3.snap != nil })
	if !bt3.snap.Resume || len(bt3.snap.Blocks) != 5 {
		t.Fatalf("resume snapshot %+v", bt3.snap)
	}
}

func TestBlockLogCompactionAndZeroing(t *testing.T) {
	t.Parallel()
	var l blockLog
	t0 := time.Unix(1000, 0)
	total := maxBlocks*3 + 100
	for i := int64(1); i <= int64(total); i++ {
		l.apply(oscMark{kind: 'E', arg: "echo hi"}, t0)
		l.apply(oscMark{kind: 'C', off: i * 10, cwd: "/tmp"}, t0)
		l.apply(oscMark{kind: 'D', arg: "0", off: i*10 + 5}, t0.Add(time.Millisecond))
	}
	if len(l.list) != maxBlocks {
		t.Fatalf("len(l.list) = %d, want %d", len(l.list), maxBlocks)
	}
	wantFirst := int64(total - maxBlocks + 1)
	if l.list[0].Seq != wantFirst || l.list[len(l.list)-1].Seq != int64(total) {
		t.Fatalf("seq range [%d..%d], want [%d..%d]", l.list[0].Seq, l.list[len(l.list)-1].Seq, wantFirst, total)
	}
	// Every slot in backing outside l.list must be zeroed so stale pointers are released.
	off := cap(l.backing) - cap(l.list)
	for i := 0; i < off; i++ {
		if l.backing[i] != (Block{}) {
			t.Fatalf("stale prefix slot %d not zeroed: %+v", i, l.backing[i])
		}
	}
	for i := off + len(l.list); i < len(l.backing); i++ {
		if l.backing[i] != (Block{}) {
			t.Fatalf("stale suffix slot %d not zeroed: %+v", i, l.backing[i])
		}
	}
	// Capacity should remain stable during further steady-state appends.
	steadyCap := cap(l.backing)
	for i := int64(total + 1); i <= int64(total+maxBlocks*2); i++ {
		l.apply(oscMark{kind: 'C', off: i * 10, cwd: "/tmp"}, t0)
		l.apply(oscMark{kind: 'D', arg: "0", off: i*10 + 5}, t0.Add(time.Millisecond))
	}
	if cap(l.backing) != steadyCap {
		t.Fatalf("backing capacity grew in steady state: %d -> %d", steadyCap, cap(l.backing))
	}
}

func TestBlockLogSinceSlabCloning(t *testing.T) {
	var empty blockLog
	if got := empty.since(0); got != nil {
		t.Fatalf("empty since = %#v, want nil", got)
	}

	var promptOnly blockLog
	promptOnly.apply(oscMark{kind: 'A', off: 10}, time.Unix(100, 0))
	if allocs := testing.AllocsPerRun(50, func() {
		got := promptOnly.since(0)
		if len(got) != 1 || got[0].Exit != nil || got[0].Started != nil || got[0].Duration != nil {
			t.Fatalf("promptOnly since = %+v", got)
		}
	}); allocs > 1 {
		t.Fatalf("promptOnly since allocs = %v, want <= 1", allocs)
	}

	var full blockLog
	t0 := time.Unix(1000, 0)
	for i := int64(1); i <= snapshotBlocks; i++ {
		full.apply(oscMark{kind: 'E', arg: "ls"}, t0)
		full.apply(oscMark{kind: 'C', off: i * 10, cwd: "/w"}, t0)
		full.apply(oscMark{kind: 'D', arg: "7", off: i*10 + 5}, t0.Add(50*time.Millisecond))
	}
	snap := full.since(0)
	if len(snap) != snapshotBlocks {
		t.Fatalf("snap len = %d, want %d", len(snap), snapshotBlocks)
	}
	*snap[0].Exit = 99
	*snap[0].Duration = 999
	if *full.list[0].Exit != 7 || *full.list[0].Duration != 50 || *snap[1].Exit != 7 {
		t.Fatal("since returned aliased pointer fields")
	}
	if allocs := testing.AllocsPerRun(20, func() {
		_ = full.since(0)
	}); allocs > 2 {
		t.Fatalf("full since allocs = %v, want <= 2", allocs)
	}
}

func TestCommandWordParity(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   \t\r\n  ", ""},
		{"ls -la", "ls"},
		{"  FOO=1 BAR_2=baz go test ./... ", "go"},
		{"FOO=1", ""},
		{" 　VAR=x　git status", "git"},
		{"a-b=1 foo", "a-b=1"},
		{"=foo bar", "=foo"},
		{"é=1 bar", "é=1"},
		{strings.Repeat("a", 256), strings.Repeat("a", 256)},
		{strings.Repeat("a", 257), ""},
	}
	for _, tc := range cases {
		if got := commandWord(tc.in); got != tc.want {
			t.Fatalf("commandWord(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if allocs := testing.AllocsPerRun(100, func() {
		if got := commandWord("  FOO=1 BAR=2 go test ./... "); got != "go" {
			t.Fatalf("got %q", got)
		}
	}); allocs != 0 {
		t.Fatalf("commandWord allocs = %v, want 0", allocs)
	}
}
