package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"loom/internal/agent/model"
)

func sharesStringBacking(sub, parent string) bool {
	if len(sub) == 0 || len(parent) == 0 {
		return false
	}
	subStart := uintptr(unsafe.Pointer(unsafe.StringData(sub)))
	parentStart := uintptr(unsafe.Pointer(unsafe.StringData(parent)))
	parentEnd := parentStart + uintptr(len(parent))
	return subStart >= parentStart && subStart < parentEnd
}

func TestStage52StringsUnpinned(t *testing.T) {
	pad := strings.Repeat("a", 256<<10)

	t.Run("failureLine", func(t *testing.T) {
		bigMatch := "Exit code 1\n" + pad + "\n--- FAIL: TestAlpha (0.01s)\n" + pad
		got := failureLine(bigMatch)
		if got != "--- FAIL: TestAlpha (0.01s)" {
			t.Fatalf("failureLine match = %q", got)
		}
		if sharesStringBacking(got, bigMatch) {
			t.Fatal("failureLine retained backing string of multi-KiB input on failure match")
		}

		bigFirst := "Exit code 1\nfirst plain line\n" + pad
		got = failureLine(bigFirst)
		if got != "first plain line" {
			t.Fatalf("failureLine first = %q", got)
		}
		if sharesStringBacking(got, bigFirst) {
			t.Fatal("failureLine retained backing string on first-line fallback")
		}

		bigHeader := "Exit code 42\n" + strings.Repeat(" \n", 1024)
		got = failureLine(bigHeader)
		if got != "Exit code 42" {
			t.Fatalf("failureLine header = %q", got)
		}
		if sharesStringBacking(got, bigHeader) {
			t.Fatal("failureLine retained backing string on header fallback")
		}

		bigNoHeader := "<tool_use_error>\n\x1b[31merror: boom\x1b[0m\n" + pad + "\n</tool_use_error>"
		got = failureLine(bigNoHeader)
		if got != "error: boom" {
			t.Fatalf("failureLine ansi/xml = %q", got)
		}
		if sharesStringBacking(got, bigNoHeader) {
			t.Fatal("failureLine retained backing string on ANSI/XML input")
		}
	})

	t.Run("claudeTaskOutput", func(t *testing.T) {
		root := t.TempDir()
		origRoot := claudeTaskRoot
		claudeTaskRoot = func() string { return root }
		t.Cleanup(func() { claudeTaskRoot = origRoot })

		sid := "11111111-2222-3333-4444-555555555555"
		good := filepath.Join(root, "proj-demo", sid, "tasks", "task001.output")
		transcript := "/tmp/projects/proj-demo/" + sid + ".jsonl"
		bigText := pad + "\nOutput is being written to: " + good + ". " + pad
		got := claudeTaskOutput(transcript, bigText, "task001")
		if got != good {
			t.Fatalf("claudeTaskOutput = %q, want %q", got, good)
		}
		if sharesStringBacking(got, bigText) {
			t.Fatal("claudeTaskOutput retained backing string of large tool result")
		}
	})

	t.Run("codexCellsPut", func(t *testing.T) {
		c := &codexCollector{
			cells:    newRecentMap(),
			answered: map[string]bool{},
		}
		f := &codexFile{
			pending: []*codexCall{{
				tool:   &model.ToolCall{ID: "call-1", Name: "exec", Activity: "run test"},
				custom: true,
			}},
		}
		a := &model.Agent{ID: "agent-1"}
		bigOut := "Script running with cell ID cell_98765\n" + pad
		c.finishCall(f, a, "custom_tool_call_output", "call-1", "", bigOut, time.Now())
		if len(c.cells.order) != 1 || c.cells.order[0] != "cell_98765" {
			t.Fatalf("cells.order = %v, want [cell_98765]", c.cells.order)
		}
		if sharesStringBacking(c.cells.order[0], bigOut) {
			t.Fatal("codex cells key retained backing string of large custom output")
		}
	})

	t.Run("workflowMetaAndStarted", func(t *testing.T) {
		bigScript := pad + "\nexport const meta = { name: 'demo-flow', phases: [{ title: 'Alpha' }, { title: \"Beta\" }] };\n" + pad
		name, phases := workflowMeta(bigScript)
		if name != "demo-flow" || len(phases) != 2 || phases[0] != "Alpha" || phases[1] != "Beta" {
			t.Fatalf("workflowMeta = %q %v", name, phases)
		}
		if sharesStringBacking(name, bigScript) {
			t.Fatal("workflowMeta name retained backing string of script")
		}
		for i, ph := range phases {
			if sharesStringBacking(ph, bigScript) {
				t.Fatalf("workflowMeta phase[%d] retained backing string of script", i)
			}
		}

		bigNameOnly := pad + "\nexport const meta = { name: 'solo-flow' };\n" + pad
		solo, soloPhases := workflowMeta(bigNameOnly)
		if solo != "solo-flow" || soloPhases != nil {
			t.Fatalf("workflowMeta name-only = %q %v", solo, soloPhases)
		}
		if sharesStringBacking(solo, bigNameOnly) {
			t.Fatal("workflowMeta name-only retained backing string of script")
		}

		f := newClaudeFile("/tmp/session.jsonl")
		bigResult := "Started\nRun ID: wf_demo_123\nTask ID: task_demo_456\n" + pad
		f.workflowStarted(&claudeWorkflowCall{Name: "demo-flow"}, nil, bigResult, time.Now())
		if len(f.workflowRuns) != 1 || len(f.workflowTasks) != 1 {
			t.Fatalf("workflowRuns=%v workflowTasks=%v", f.workflowRuns, f.workflowTasks)
		}
		for runKey, call := range f.workflowRuns {
			if runKey != "wf_demo_123" || call.TaskID != "task_demo_456" {
				t.Fatalf("workflowRuns entry = %q %+v", runKey, call)
			}
			if sharesStringBacking(runKey, bigResult) {
				t.Fatal("workflowStarted runID key retained backing string")
			}
			if sharesStringBacking(call.TaskID, bigResult) {
				t.Fatal("workflowStarted call.TaskID retained backing string")
			}
		}
		for taskKey, runVal := range f.workflowTasks {
			if taskKey != "task_demo_456" || runVal != "wf_demo_123" {
				t.Fatalf("workflowTasks entry = %q -> %q", taskKey, runVal)
			}
			if sharesStringBacking(taskKey, bigResult) || sharesStringBacking(runVal, bigResult) {
				t.Fatal("workflowTasks entry retained backing string")
			}
		}
	})

	t.Run("extractBuildVersion", func(t *testing.T) {
		bigClean := pad + `{"version_version":"1.2.3.4"}` + pad
		got := extractBuildVersion(bigClean)
		if got != "1.2.3.4" {
			t.Fatalf("extractBuildVersion clean = %q, want 1.2.3.4", got)
		}
		if sharesStringBacking(got, bigClean) {
			t.Fatal("extractBuildVersion retained backing string on unescaped output")
		}

		bigEscaped := pad + `{\"version_version\":\"2.3.4.5\"}` + pad
		got = extractBuildVersion(bigEscaped)
		if got != "2.3.4.5" {
			t.Fatalf("extractBuildVersion escaped = %q, want 2.3.4.5", got)
		}
		if sharesStringBacking(got, bigEscaped) {
			t.Fatal("extractBuildVersion retained backing string on escaped output")
		}

		bigDoubleEscaped := pad + `\\\"version_version\\\":\\\"3.4.5.6\\\"` + pad
		got = extractBuildVersion(bigDoubleEscaped)
		if got != "3.4.5.6" {
			t.Fatalf("extractBuildVersion double-escaped = %q, want 3.4.5.6", got)
		}

		bigJSONFallback := pad + "\n" + `{"data":{"version":"4.5.6.7"}}` + "\n" + pad
		got = extractBuildVersion(bigJSONFallback)
		if got != "4.5.6.7" {
			t.Fatalf("extractBuildVersion json fallback = %q, want 4.5.6.7", got)
		}
		if sharesStringBacking(got, bigJSONFallback) {
			t.Fatal("extractBuildVersion json fallback retained backing string")
		}

		if conflict := extractBuildVersion(`{"version_version":"1.0.0.1"} {"version_version":"1.0.0.2"}`); conflict != "" {
			t.Fatalf("extractBuildVersion conflict = %q, want empty", conflict)
		}
	})
}

func TestStage52TaskListedCacheCapAndRefreshDirNoPollution(t *testing.T) {
	t.Run("cacheBoundAndLRU", func(t *testing.T) {
		var cache taskMetaCache
		total := taskListedCacheMax + 100
		for i := 0; i < total; i++ {
			p := fmt.Sprintf("/tasks/t-%04d/meta.json", i)
			cache.set(p, "s1", TaskMeta{ID: fmt.Sprintf("t-%04d", i), Run: "r1"})
		}
		cache.mu.Lock()
		nTasks := len(cache.tasks)
		nOrder := cache.order.Len()
		cache.mu.Unlock()
		if nTasks != taskListedCacheMax || nOrder != taskListedCacheMax {
			t.Fatalf("cache size = %d (order=%d), want %d", nTasks, nOrder, taskListedCacheMax)
		}
		if _, ok := cache.get("/tasks/t-0000/meta.json", "s1"); ok {
			t.Fatal("oldest entry t-0000 should have been evicted")
		}
		if _, ok := cache.get("/tasks/t-0099/meta.json", "s1"); ok {
			t.Fatal("oldest entry t-0099 should have been evicted")
		}
		// Touch t-0100 (currently oldest survivor) so it moves to the back.
		if meta, ok := cache.get("/tasks/t-0100/meta.json", "s1"); !ok || meta.ID != "t-0100" {
			t.Fatalf("expected t-0100 hit, got ok=%v meta=%+v", ok, meta)
		}
		// Insert one new entry; t-0101 should be evicted while t-0100 survives.
		cache.set("/tasks/t-new/meta.json", "s1", TaskMeta{ID: "t-new", Run: "r1"})
		if _, ok := cache.get("/tasks/t-0101/meta.json", "s1"); ok {
			t.Fatal("t-0101 should have been evicted after t-0100 was touched")
		}
		if _, ok := cache.get("/tasks/t-0100/meta.json", "s1"); !ok {
			t.Fatal("touched entry t-0100 should have survived eviction")
		}

		// Delete, forget, and clear keep map and list synchronized.
		cache.delete("/tasks/t-0100/meta.json")
		cache.forget(map[string]bool{"/tasks/t-new/meta.json": true})
		cache.mu.Lock()
		if len(cache.tasks) != 1 || cache.order.Len() != 1 {
			t.Fatalf("after forget: tasks=%d order=%d, want 1", len(cache.tasks), cache.order.Len())
		}
		cache.mu.Unlock()
		cache.clear()
		cache.mu.Lock()
		if len(cache.tasks) != 0 || cache.order.Len() != 0 {
			t.Fatalf("after clear: tasks=%d order=%d, want 0", len(cache.tasks), cache.order.Len())
		}
		cache.mu.Unlock()
	})

	t.Run("cacheConcurrentSafety", func(t *testing.T) {
		cache := taskMetaCache{limit: 32}
		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := 0; i < 200; i++ {
					p := fmt.Sprintf("/tasks/g%d-%d/meta.json", id, i%64)
					cache.set(p, "s1", TaskMeta{ID: p, Run: "r"})
					cache.get(p, "s1")
					if i%17 == 0 {
						cache.delete(p)
					}
				}
			}(g)
		}
		wg.Wait()
		cache.mu.Lock()
		defer cache.mu.Unlock()
		if len(cache.tasks) > 32 || len(cache.tasks) != cache.order.Len() {
			t.Fatalf("concurrent cap invariant violated: tasks=%d order=%d", len(cache.tasks), cache.order.Len())
		}
	})

	t.Run("refreshDirDoesNotPopulateTaskListedCache", func(t *testing.T) {
		if isolate(t) {
			return
		}
		dir := taskTestEnvironment(t)
		taskRunIdx.clear()
		taskListedCache.clear()
		t.Cleanup(func() {
			taskRunIdx.clear()
			taskListedCache.clear()
		})

		now := time.Now().UTC().Truncate(time.Second)
		for i := 0; i < 20; i++ {
			id := fmt.Sprintf("hist-%02d", i)
			writeTaskFixture(t, TaskMeta{
				ID:      id,
				Run:     "run-historical",
				CLI:     "claude",
				Engine:  "claude",
				Status:  TaskDone,
				Workdir: dir,
				Created: now,
			}, "historical")
		}
		warmDir := writeTaskFixture(t, TaskMeta{
			ID:      "warm-01",
			Run:     "run-warm",
			CLI:     "claude",
			Engine:  "claude",
			Status:  TaskDone,
			Workdir: dir,
			Created: now,
		}, "warm")
		warmMetaPath := filepath.Join(warmDir, "meta.json")
		warmInfo, err := os.Lstat(warmMetaPath)
		if err != nil {
			t.Fatal(err)
		}
		// Seed taskListedCache under the exact file stamp with a distinct Run sentinel
		// to prove refreshDir checks taskListedCache.get before reading disk.
		taskListedCache.set(warmMetaPath, taskFileStamp(warmInfo), TaskMeta{
			ID:  "warm-01",
			Run: "run-from-cache",
		})

		tasksRoot, err := TasksDir()
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(tasksRoot)
		if err != nil {
			t.Fatal(err)
		}
		d, empty, err := taskRunIdx.refreshDir(context.Background(), tasksRoot, info)
		if err != nil || empty {
			t.Fatalf("refreshDir = empty=%v err=%v", empty, err)
		}
		d.mu.Lock()
		knownCount := len(d.known)
		warmRun := d.known["warm-01"]
		histRun := d.known["hist-00"]
		d.mu.Unlock()
		if knownCount != 21 || warmRun != "run-from-cache" || histRun != "run-historical" {
			t.Fatalf("indexed known=%d warm=%q hist=%q", knownCount, warmRun, histRun)
		}

		taskListedCache.mu.Lock()
		cachedCount := len(taskListedCache.tasks)
		_, hasWarm := taskListedCache.tasks[warmMetaPath]
		taskListedCache.mu.Unlock()
		if cachedCount != 1 || !hasWarm {
			t.Fatalf("refreshDir polluted taskListedCache: count=%d hasWarm=%v, want 1/true", cachedCount, hasWarm)
		}

		// With an empty cache, refreshDir reads meta.Run directly from disk without
		// inserting any entries into taskListedCache.
		taskRunIdx.clear()
		taskListedCache.clear()
		d2, empty, err := taskRunIdx.refreshDir(context.Background(), tasksRoot, info)
		if err != nil || empty {
			t.Fatalf("cold refreshDir = empty=%v err=%v", empty, err)
		}
		d2.mu.Lock()
		coldWarmRun := d2.known["warm-01"]
		d2.mu.Unlock()
		if coldWarmRun != "run-warm" {
			t.Fatalf("cold refreshDir warm-01 run = %q, want run-warm", coldWarmRun)
		}
		taskListedCache.mu.Lock()
		coldCachedCount := len(taskListedCache.tasks)
		taskListedCache.mu.Unlock()
		if coldCachedCount != 0 {
			t.Fatalf("cold refreshDir populated taskListedCache with %d entries, want 0", coldCachedCount)
		}
	})
}

func TestStage52JSONLReaderPoolAndLargeLines(t *testing.T) {
	t.Run("poolBucketsAndReset", func(t *testing.T) {
		for _, tc := range []struct {
			hint int64
			want int
		}{
			{0, jsonlBufSmall},
			{1024, jsonlBufSmall},
			{jsonlBufSmall, jsonlBufSmall},
			{jsonlBufSmall + 1, jsonlBufMedium},
			{jsonlBufMedium, jsonlBufMedium},
			{jsonlBufMedium + 1, jsonlBufLarge},
			{10 << 20, jsonlBufLarge},
		} {
			r := acquireJSONLReader(strings.NewReader("first-payload\n"), tc.hint)
			if r.Size() != tc.want {
				t.Fatalf("hint=%d: reader size=%d, want %d", tc.hint, r.Size(), tc.want)
			}
			line, err := r.ReadString('\n')
			if err != nil || line != "first-payload\n" {
				t.Fatalf("first read = %q, %v", line, err)
			}
			releaseJSONLReader(r)

			// Re-acquiring from the same size bucket must not leak prior bytes.
			r2 := acquireJSONLReader(strings.NewReader("second\n"), tc.hint)
			if r2.Size() != tc.want {
				t.Fatalf("re-acquire hint=%d: reader size=%d, want %d", tc.hint, r2.Size(), tc.want)
			}
			line2, err := r2.ReadString('\n')
			if err != nil || line2 != "second\n" {
				t.Fatalf("second read = %q, %v", line2, err)
			}
			releaseJSONLReader(r2)
		}
	})

	t.Run("jsonlReadRecordsLargeAndOversized", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "transcript.jsonl")
		largeVal := strings.Repeat("x", 600<<10)
		oversizedVal := strings.Repeat("y", maxRecord+1024)
		skippedVal := strings.Repeat("z", 600<<10)

		var b strings.Builder
		b.WriteString(`{"kind":"keep","v":"` + largeVal + `"}` + "\n")
		b.WriteString(`{"kind":"skip","v":"` + skippedVal + `"}` + "\n")
		b.WriteString(`{"kind":"keep","v":"` + oversizedVal + `"}` + "\n")
		b.WriteString(`{"kind":"keep","v":"tail-ok"}` + "\n")
		if err := os.WriteFile(path, []byte(b.String()), 0600); err != nil {
			t.Fatal(err)
		}

		jf := jsonlFile{path: path}
		var seen []string
		err := jf.readRecords(
			func(line []byte) bool {
				// Prefix check lets all records enter, full-line check filters skip.
				return !strings.Contains(string(line), `"kind":"skip"`)
			},
			func(line []byte) error {
				var rec struct {
					V string `json:"v"`
				}
				if err := json.Unmarshal(line, &rec); err != nil {
					return err
				}
				seen = append(seen, rec.V)
				return nil
			},
		)
		if err == nil || jf.oversized != 1 {
			t.Fatalf("expected 1 oversized warning, got oversized=%d err=%v", jf.oversized, err)
		}
		if !jf.eof {
			t.Fatal("expected eof=true after reading full file")
		}
		if len(seen) != 2 || len(seen[0]) != len(largeVal) || seen[1] != "tail-ok" {
			t.Fatalf("seen lens = %d (%d, %q)", len(seen), len(seen[0]), seen[len(seen)-1])
		}
	})

	t.Run("scanPromptLinesLargeAndOversized", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "steer.jsonl")
		largeLine := `{"type":"user","text":"` + strings.Repeat("p", 600<<10) + `"}` + "\n"
		skipLine := `{"type":"other","text":"` + strings.Repeat("q", 600<<10) + `"}` + "\n"
		overLine := `{"type":"user","text":"` + strings.Repeat("r", maxRecord+1024) + `"}` + "\n"
		tailLine := `{"type":"user","text":"final-prompt"}` + "\n"
		content := largeLine + skipLine + overLine + tailLine
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}

		var visited []int
		var tailSeen bool
		next, err := scanPromptLines(path, 0,
			func(line []byte) bool { return strings.Contains(string(line), `"type":"user"`) },
			func(line []byte, _ int64) bool {
				visited = append(visited, len(line))
				if strings.Contains(string(line), "final-prompt") {
					tailSeen = true
				}
				return false
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		if next != int64(len(content)) {
			t.Fatalf("next offset = %d, want %d", next, len(content))
		}
		if len(visited) != 2 || !tailSeen {
			t.Fatalf("visited=%v tailSeen=%v, want 2 records including tail", visited, tailSeen)
		}
	})

	t.Run("codexThreadTitlesAndMetaWireLongLines", func(t *testing.T) {
		dir := t.TempDir()

		// codexThreadTitles: includes >4KiB line, blank line, and final line without trailing newline.
		idxPath := filepath.Join(dir, "session_index.jsonl")
		longName := "long-" + strings.Repeat("t", 8<<10)
		idxData := fmt.Sprintf("{\"id\":\"s1\",\"thread_name\":%q}\n\n{\"id\":\"s2\",\"thread_name\":\"no-newline\"}", longName)
		if err := os.WriteFile(idxPath, []byte(idxData), 0600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(idxPath)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		titles, err := codexThreadTitles(f)
		if err != nil {
			t.Fatal(err)
		}
		if titles["s1"] != model.TitleLine(longName) || titles["s2"] != "no-newline" {
			t.Fatalf("codexThreadTitles = %v", titles)
		}

		// readCodexMetaWire: test both >32KiB first line and no-trailing-newline small line.
		bigMetaPath := filepath.Join(dir, "big-meta.jsonl")
		bigMetaLine := fmt.Sprintf(`{"type":"session_meta","payload":{"id":"tid-big","cwd":"/tmp/demo","base_instructions":%q}}`+"\n", strings.Repeat("i", 40<<10))
		if err := os.WriteFile(bigMetaPath, []byte(bigMetaLine), 0600); err != nil {
			t.Fatal(err)
		}
		meta, err := readCodexMetaWire(bigMetaPath)
		if err != nil || meta.ID != "tid-big" || meta.CWD != "/tmp/demo" {
			t.Fatalf("readCodexMetaWire big = %+v, %v", meta, err)
		}

		smallMetaPath := filepath.Join(dir, "small-meta.jsonl")
		if err := os.WriteFile(smallMetaPath, []byte(`{"type":"session_meta","payload":{"id":"tid-small","cwd":"/tmp/small"}}`), 0600); err != nil {
			t.Fatal(err)
		}
		metaSmall, err := readCodexMetaWire(smallMetaPath)
		if err != nil || metaSmall.ID != "tid-small" || metaSmall.CWD != "/tmp/small" {
			t.Fatalf("readCodexMetaWire small = %+v, %v", metaSmall, err)
		}
	})
}

func TestStage52RecentMapAndPromptIndexInPlaceShift(t *testing.T) {
	t.Run("recentMapInPlaceShift", func(t *testing.T) {
		r := newRecentMap()
		for i := 0; i < recentKeep; i++ {
			r.put(fmt.Sprintf("k-%04d", i), fmt.Sprintf("v-%04d", i))
		}
		basePtr := unsafe.SliceData(r.order)
		baseCap := cap(r.order)

		// Updating an existing key must not grow or reorder.
		r.put("k-0000", "v-updated")
		if got, ok := r.get("k-0000"); !ok || got != "v-updated" {
			t.Fatalf("existing key update = %q, %v", got, ok)
		}

		// Evict 1000 keys; backing array pointer and capacity must not drift.
		const extra = 1000
		for i := recentKeep; i < recentKeep+extra; i++ {
			r.put(fmt.Sprintf("k-%04d", i), fmt.Sprintf("v-%04d", i))
		}
		if len(r.order) != recentKeep || len(r.m) != recentKeep {
			t.Fatalf("sizes: order=%d map=%d, want %d", len(r.order), len(r.m), recentKeep)
		}
		if unsafe.SliceData(r.order) != basePtr || cap(r.order) != baseCap {
			t.Fatalf("recentMap backing array drifted: cap %d->%d ptrEqual=%v", baseCap, cap(r.order), unsafe.SliceData(r.order) == basePtr)
		}
		if _, ok := r.get("k-0000"); ok {
			t.Fatal("evicted key k-0000 still present")
		}
		firstKept := fmt.Sprintf("k-%04d", extra)
		lastKept := fmt.Sprintf("k-%04d", recentKeep+extra-1)
		if r.order[0] != firstKept || r.order[recentKeep-1] != lastKept {
			t.Fatalf("order bounds = [%s .. %s], want [%s .. %s]", r.order[0], r.order[recentKeep-1], firstKept, lastKept)
		}
	})

	t.Run("promptIndexInPlaceShift", func(t *testing.T) {
		var idx promptIndex
		var jf jsonlFile
		owners := make([]*model.PromptRef, recentKeep+1000)
		for i := range owners {
			owners[i] = &model.PromptRef{ID: fmt.Sprintf("p-%04d", i)}
		}
		for i := 0; i < recentKeep; i++ {
			jf.recordStart = int64(i * 10)
			jf.offset = int64((i + 1) * 10)
			idx.record(&jf, owners[i])
		}
		basePtr := unsafe.SliceData(idx.spans)
		baseCap := cap(idx.spans)

		const extra = 1000
		for i := recentKeep; i < recentKeep+extra; i++ {
			jf.recordStart = int64(i * 10)
			jf.offset = int64((i + 1) * 10)
			idx.record(&jf, owners[i])
		}
		if len(idx.spans) != recentKeep {
			t.Fatalf("spans len = %d, want %d", len(idx.spans), recentKeep)
		}
		if unsafe.SliceData(idx.spans) != basePtr || cap(idx.spans) != baseCap {
			t.Fatalf("promptIndex backing array drifted: cap %d->%d ptrEqual=%v", baseCap, cap(idx.spans), unsafe.SliceData(idx.spans) == basePtr)
		}
		if idx.spans[0].owner != owners[extra] || idx.spans[recentKeep-1].owner != owners[recentKeep+extra-1] {
			t.Fatalf("spans bounds mismatch: first=%v last=%v", idx.spans[0].owner, idx.spans[recentKeep-1].owner)
		}
	})
}
