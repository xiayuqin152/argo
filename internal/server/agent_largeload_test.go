package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// writeSyntheticRollout writes a Codex rollout of about size bytes: mostly
// records the parser skips undecoded (12 KB each, like token usage), with the
// tool calls and messages it does parse spread through it, and a final
// task_complete. It never copies a real session.
func writeSyntheticRollout(t *testing.T, path, session string, size int64) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriterSize(f, 4<<20)
	w.WriteString(codexMetaLine(session))
	skipped := `{"timestamp":"2026-11-01T10:00:00Z","type":"event_msg","payload":{"type":"token_usage_record","text":"` + strings.Repeat("x", 12<<10) + `"}}` + "\n"
	w.WriteString(codexStarted)
	var written int64
	for n := 0; written < size; n++ {
		if n%300 == 0 {
			fmt.Fprintf(w, `{"timestamp":"2026-11-01T10:00:%02dZ","type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"c%d","arguments":"{\"cmd\":\"ls\"}"}}`+"\n", n/300%60, n)
			fmt.Fprintf(w, `{"timestamp":"2026-11-01T10:00:%02dZ","type":"response_item","payload":{"type":"function_call_output","call_id":"c%d","output":"ok"}}`+"\n", n/300%60, n)
			fmt.Fprintf(w, `{"timestamp":"2026-11-01T10:00:%02dZ","type":"response_item","payload":{"type":"message","role":"assistant","id":"m%d","content":[{"type":"output_text","text":"working"}]}}`+"\n", n/300%60, n)
		}
		w.WriteString(skipped)
		written += int64(len(skipped))
	}
	w.WriteString(codexComplete)
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	evictPageCache(f) // a restarted loomd reads it cold
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func percentile(d []time.Duration, p float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	s := append([]time.Duration(nil), d...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[int(float64(len(s)-1)*p)]
}

func vmHWM() string {
	b, _ := os.ReadFile("/proc/self/status")
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "VmHWM") {
			return strings.TrimSpace(strings.TrimPrefix(l, "VmHWM:"))
		}
	}
	return "?"
}

// Manual measurement (set LOOM_LARGE_ROLLOUT_GIB, e.g. 2): while a multi-GiB
// rollout is read for the first time, /api/terminals and /api/attention must
// answer in under 100 ms and another Agent's state must keep reaching the event
// stream. It uses only HTTP and the event socket, so the same file measures
// the tree before this change, where both requests wait for the whole read.
func TestZZLargeRolloutListingsStayResponsive(t *testing.T) {
	gib, _ := strconv.ParseFloat(os.Getenv("LOOM_LARGE_ROLLOUT_GIB"), 64)
	if gib <= 0 {
		t.Skip("set LOOM_LARGE_ROLLOUT_GIB to measure a synthetic multi-GiB rollout")
	}
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)

	bigDir := t.TempDir()
	bigPath := filepath.Join(bigDir, "rollout.jsonl")
	genStart := time.Now()
	writeSyntheticRollout(t, bigPath, "01a08f44-4c96-7df0-9d4a-e4d99c22aea8", int64(gib*(1<<30)))
	info, _ := os.Stat(bigPath)
	t.Logf("synthetic rollout: %d bytes, generated in %s", info.Size(), time.Since(genStart).Round(time.Second))

	big := model.Manifest{ID: store.NewID(), WorkspaceID: ws, CWD: a, RootSessionID: "01a08f44-4c96-7df0-9d4a-e4d99c22aea8", Transcript: bigPath, NativeHome: bigDir, Profile: model.Profile{Name: "Codex", Engine: "codex"}}
	small, smallTerm, smallPath := codexAgentTerminal(t, e, ws, a, "01b08f44-4c96-7df0-9d4a-e4d99c22aea9", codexStarted+codexComplete)
	if err := store.Create(big); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(agentMeta{Run: big.ID, Profile: "Codex", Engine: "codex"})
	bigTerm, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: a, Command: []string{"/bin/cat"}, Agent: meta, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.s.PTY.Kill(bigTerm.ID) })
	_ = smallTerm

	var mu sync.Mutex
	lat := map[string][]time.Duration{}
	record := func(name string, d time.Duration) {
		mu.Lock()
		lat[name] = append(lat[name], d)
		mu.Unlock()
	}
	bigCardSeen := func() bool {
		var cards []agentCard
		start := time.Now()
		e.api(http.MethodGet, "/api/agents?ws="+ws, nil, &cards)
		record("agents", time.Since(start))
		for _, c := range cards {
			if c.Run == big.ID {
				return true
			}
		}
		return false
	}

	// A restarted page: event socket first (it starts the poll and the read).
	start := time.Now()
	events, _, err := e.dial("/api/agents/events?ws="+ws, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer events.CloseNow()
	eventsCh := make(chan agentEvent, 256)
	go func() {
		for {
			_, data, err := events.Read(context.Background())
			if err != nil {
				close(eventsCh)
				return
			}
			var ev agentEvent
			if json.Unmarshal(data, &ev) == nil {
				eventsCh <- ev
			}
		}
	}()

	// Another Agent changes state shortly after the read began.
	updated := make(chan time.Duration, 1)
	go func() {
		time.Sleep(500 * time.Millisecond)
		f, err := os.OpenFile(smallPath, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return
		}
		f.WriteString(`{"timestamp":"2026-11-01T10:05:00Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t9"}}` + "\n")
		f.Close()
		at := time.Now()
		for ev := range eventsCh {
			if ev.Run == small.ID && ev.State == "working" {
				updated <- time.Since(at)
				return
			}
		}
	}()

	deadline := time.Now().Add(10 * time.Minute)
	for !bigCardSeen() {
		paths := []string{"/api/terminals?ws=" + ws, "/api/attention"}
		if os.Getenv("LOOM_LARGE_FIRST") == "attention" {
			paths[0], paths[1] = paths[1], paths[0] // which one meets the unfinished read first
		}
		for _, path := range paths {
			t0 := time.Now()
			w := e.do(http.MethodGet, path, nil, bearer)
			record(path[:strings.IndexAny(path+"?", "?")], time.Since(t0))
			if w.Code != http.StatusOK {
				t.Fatalf("GET %s: %d", path, w.Code)
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the big rollout was never read")
		}
		time.Sleep(20 * time.Millisecond)
	}
	firstRead := time.Since(start)
	var updateLatency time.Duration
	select {
	case updateLatency = <-updated:
	case <-time.After(30 * time.Second):
		t.Fatal("another Agent's state change never reached the event stream")
	}
	t.Logf("first read of %.1f GiB finished %s after the page connected; VmHWM of the test process: %s", gib, firstRead.Round(10*time.Millisecond), vmHWM())
	t.Logf("another Agent's state change reached the event stream in %s", updateLatency.Round(time.Millisecond))
	worst := time.Duration(0)
	for _, name := range []string{"/api/terminals", "/api/attention", "agents"} {
		d := lat[name]
		t.Logf("%-16s n=%-4d p50=%-8s p99=%-8s max=%s", name, len(d), percentile(d, 0.5).Round(time.Microsecond), percentile(d, 0.99).Round(time.Microsecond), percentile(d, 1).Round(time.Microsecond))
		if name != "agents" && percentile(d, 1) > worst {
			worst = percentile(d, 1)
		}
	}
	if worst > 100*time.Millisecond {
		t.Errorf("a listing took %s during the first read, want < 100ms", worst)
	}
}
