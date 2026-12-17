package usagestats

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

func TestAttentionDoesNotMarkPresentOrCallRuns(t *testing.T) {
	base := t.TempDir()
	claude := filepath.Join(base, "claude")
	now := fixedNow()
	var runsCalls atomic.Int32
	svc, err := New(Options{
		StateFile: filepath.Join(base, "usage.json"),
		Location:  now.Location(),
		Now:       func() time.Time { return now },
		Homes:     []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}},
		Runs: func() ([]Run, error) {
			runsCalls.Add(1)
			return nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)

	scan(t, svc)
	if svc.interested() {
		t.Fatal("initial scan should not mark service present")
	}

	_ = svc.Summary(1)
	_ = svc.UpstreamStatus(1)
	if runsCalls.Load() != 0 {
		t.Fatalf("empty usage loaded the manifest list %d times", runsCalls.Load())
	}

	// Polling Attention while fresh must neither mark present nor call Runs.
	now = now.Add(15 * time.Second)
	if hint := svc.Attention(); hint != nil {
		t.Fatalf("unexpected burst: %+v", hint)
	}
	if svc.interested() {
		t.Fatal("fresh Attention() poll pinned presentUntil")
	}
	if runsCalls.Load() != 0 {
		t.Fatalf("Attention() called Options.Runs %d times, want 0", runsCalls.Load())
	}

	// Polling Attention after data goes stale must refresh on demand, return the
	// burst, and still leave presentUntil unset and Options.Runs untouched.
	now = now.Add(3 * time.Minute)
	writeThresholdErrors(t, claude, now)
	hint := svc.Attention()
	if hint == nil || hint.Sessions != 3 || hint.Errors != 6 {
		t.Fatalf("stale Attention() did not refresh burst: %+v", hint)
	}
	if svc.interested() {
		t.Fatal("stale Attention() poll pinned presentUntil")
	}
	if runsCalls.Load() != 0 {
		t.Fatalf("stale Attention() called Options.Runs %d times, want 0", runsCalls.Load())
	}
}

func TestMaybeSaveAsyncBackgroundAndFlushCloseDeterministic(t *testing.T) {
	base := t.TempDir()
	claude := filepath.Join(base, "claude")
	cf := filepath.Join(claude, "projects", "-work-proj-a", "s1.jsonl")
	pad := line(map[string]any{"type": "user", "message": map[string]any{"content": strings.Repeat("p", 2*headBytes)}})
	writeFile(t, cf, pad+claudeRecord("m1", "2026-11-02T10:00:00+08:00", "/work/proj-a", "vendor/model-a", 10, 20, 0, 0))
	statePath := filepath.Join(base, "state", "usage-stats.json")

	now := fixedNow()
	svc, err := New(Options{
		StateFile:          statePath,
		Location:           now.Location(),
		Now:                func() time.Time { return now },
		CacheWriteInterval: time.Hour,
		Homes:              []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	saveEntered := make(chan struct{})
	saveRelease := make(chan struct{})
	var saveCount atomic.Int32
	svc.saveCacheHook = func() {
		if saveCount.Add(1) == 1 {
			close(saveEntered)
			<-saveRelease
		}
	}

	svc.Start(context.Background())

	// Wait until the background save worker enters saveCache and is blocked.
	select {
	case <-saveEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("background save worker did not start")
	}

	// While saveCache is blocked in the background worker, scan completion and
	// HTTP summary must already have returned cleanly without waiting for disk.
	if svc.Summary(7).Scanning {
		t.Fatal("scan remained scanning=true while background save was blocked")
	}
	mux := http.NewServeMux()
	svc.Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/usage/summary?days=7", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP summary status %d while background save blocked", rec.Code)
	}

	// Append a second record and trigger a fresh scan while save 1 is still blocked.
	appendFile(t, cf, claudeRecord("m2", "2026-11-02T10:05:00+08:00", "/work/proj-a", "vendor/model-a", 30, 40, 0, 0))
	scanDone := make(chan error, 1)
	go func() {
		scanDone <- svc.Scan(context.Background())
	}()
	select {
	case err := <-scanDone:
		if err != nil {
			t.Fatalf("second Scan failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("second Scan blocked on background saveCache")
	}

	// Start Flush concurrently: it must wait for save 1 to finish and then write
	// the second scan's state synchronously.
	flushDone := make(chan error, 1)
	go func() {
		flushDone <- svc.Flush()
	}()
	select {
	case <-flushDone:
		t.Fatal("Flush returned before in-flight background save finished")
	case <-time.After(30 * time.Millisecond):
	}

	close(saveRelease)
	select {
	case err := <-flushDone:
		if err != nil {
			t.Fatalf("Flush failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Flush did not complete after releasing background save")
	}

	flushed := readCacheFile(t, statePath)
	if st := flushed.Files[cf]; st == nil || len(st.Buckets) != 1 || st.Buckets[0].Input != 40 || st.Buckets[0].Requests != 2 {
		t.Fatalf("Flush did not persist latest scan state: %+v", st)
	}

	// Append a third record, scan, and verify Close() flushes synchronously.
	appendFile(t, cf, claudeRecord("m3", "2026-11-02T10:10:00+08:00", "/work/proj-a", "vendor/model-a", 50, 60, 0, 0))
	if err := svc.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	svc.Close()
	closedCache := readCacheFile(t, statePath)
	if st := closedCache.Files[cf]; st == nil || len(st.Buckets) != 1 || st.Buckets[0].Input != 90 || st.Buckets[0].Requests != 3 {
		t.Fatalf("Close did not flush final state: %+v", st)
	}
}

func TestWriteCacheFileParityAndRoundTrip(t *testing.T) {
	encodeIDs := func(ids []fileID) string {
		t.Helper()
		raw, err := binary.Append(nil, binary.LittleEndian, ids)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawStdEncoding.EncodeToString(raw)
	}
	loc := fixedNow().Location()
	special := "model:vendor/a+b &=?%#\"'\\<>\t\r\n\x00\x1f /中文\u2028\u2029" + string([]byte{0xff, 0xfe})
	ts1 := time.Date(2026, 11, 2, 10, 11, 12, 123456789, loc)
	ts2 := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)

	files := map[string]*fileState{
		"/work/claude/full.jsonl": {
			Engine:   "claude",
			Label:    "Claude \"Code\" <中文>",
			Identity: fileIdentity{123, 456},
			Offset:   12345,
			Size:     67890,
			MTime:    ts1,
			Head:     "deadbeef01234567",
			Model:    special,
			CWD:      "/work/dir with \"quotes\" & <tags>/中文",
			Buckets: []aggregate{
				{Day: 20759, Model: special, CWD: "/work/proj-a", Input: 100, Output: 200, CacheRead: 300, CacheWrite: 400, Requests: 5},
				{Day: 20758, Model: "", CWD: "", Input: 0, Output: 0, CacheRead: 0, CacheWrite: 0, Requests: 1},
			},
			IDs: []fileID{
				{Day: 20759, Hash: 0x0123456789abcdef},
				{Day: 20758, Hash: 0xfedcba9876543210},
			},
			Duplicates: []fileID{{Day: 20759, Hash: 0x1122334455667788}},
			Errors: []UpstreamError{
				{At: ts1, Kind: providers.UpstreamNoEligible, Model: special},
				{At: ts2, Kind: providers.UpstreamQuota},
			},
			Claude: &providers.ClaudeMessage{
				Hash:       0x1234567890abcdef,
				At:         ts1,
				Model:      special,
				CWD:        "/work/proj-a",
				Input:      11,
				Output:     22,
				CacheRead:  33,
				CacheWrite: 44,
			},
		},
		"/work/codex/rollout.jsonl": {
			Engine:   "codex",
			Identity: fileIdentity{1<<53 + 1, 1<<63 + 1},
			Offset:   4096,
			Size:     4096,
			MTime:    ts2,
			Codex: &providers.CodexTotal{
				CodexCall: providers.CodexCall{Total: 1800, BaseTotal: 1300, BaseInput: 1000, BaseRead: 200, BaseWrite: 100, At: ts2, Model: "B", CWD: "/work/b",
					Ordinal: 5, ResponseHash: 1<<63 + 3, ReadSource: 3, WriteSource: 2, ThreadWrite: 110, Gap: true,
					UsageCounters: providers.UsageCounters{PendingRead: 30, PendingWrite: 10, Inferred: true}},
				LastOrdinal: 7, Pending: &providers.CodexCall{Total: 2000, BaseInput: -1, ThreadRead: -1, ResponseHash: 9},
				Charged: &providers.CodexCall{Total: 1300, At: ts2, Model: "A", CWD: "/work/a",
					UsageCounters: providers.UsageCounters{Input: 700, CacheRead: 200, CacheWrite: 100, Output: 300, Quality: providers.UsageComponents}},
			},
		},
		"/work/expired/zero.jsonl": {
			Engine: "claude",
			MTime:  ts2,
		},
		"/work/nil.jsonl": nil,
	}

	// Verify byte-for-byte parity of appendFileState against encoding/json on fileStateWire.
	for path, st := range files {
		if st == nil {
			continue
		}
		wantWire := fileStateWire{
			Engine: st.Engine, Label: st.Label, Identity: st.Identity, Offset: st.Offset, Size: st.Size,
			MTimeNS: st.MTime.UnixNano(), Head: st.Head, Model: st.Model, CWD: st.CWD,
			Buckets: st.Buckets, IDs: encodeIDs(st.IDs), Duplicates: encodeIDs(st.Duplicates),
			Errors: st.Errors, Codex: st.Codex, Claude: st.Claude,
		}
		wantBytes, err := json.Marshal(wantWire)
		if err != nil {
			t.Fatalf("%s json.Marshal(wire): %v", path, err)
		}
		gotBytes, _, err := appendFileState(nil, st, nil)
		if err != nil {
			t.Fatalf("%s appendFileState: %v", path, err)
		}
		if !bytes.Equal(gotBytes, wantBytes) {
			t.Fatalf("%s mismatch:\n got: %s\nwant: %s", path, gotBytes, wantBytes)
		}
		for i, b := range st.Buckets {
			wantAgg, err := json.Marshal([]any{b.Day, b.Model, b.CWD, b.Input, b.Output, b.CacheRead, b.CacheWrite, b.Requests})
			if err != nil {
				t.Fatal(err)
			}
			gotAgg := appendAggregate(nil, b)
			if !bytes.Equal(gotAgg, wantAgg) {
				t.Fatalf("%s bucket[%d] mismatch:\n got: %s\nwant: %s", path, i, gotAgg, wantAgg)
			}
		}
	}

	var buf bytes.Buffer
	if err := writeCacheFile(&buf, "Asia/Shanghai", files); err != nil {
		t.Fatalf("writeCacheFile: %v", err)
	}
	raw := buf.Bytes()
	if len(raw) == 0 || raw[len(raw)-1] != '\n' {
		t.Fatalf("writeCacheFile missing trailing newline: %q", raw)
	}

	var decoded cacheFile
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(writeCacheFile): %v\n%s", err, raw)
	}
	if decoded.Version != cacheVersion || decoded.TZ != "Asia/Shanghai" {
		t.Fatalf("decoded header: version=%d tz=%q", decoded.Version, decoded.TZ)
	}
	if len(decoded.Files) != 3 {
		t.Fatalf("decoded file count = %d, want 3", len(decoded.Files))
	}
	for path, want := range files {
		if want == nil {
			continue
		}
		got := decoded.Files[path]
		if got == nil {
			t.Fatalf("missing %s after round-trip", path)
		}
		if !got.MTime.Equal(want.MTime) {
			t.Fatalf("%s MTime mismatch: got %v want %v", path, got.MTime, want.MTime)
		}
		gotCopy, wantCopy := *got, *want
		gotCopy.MTime, wantCopy.MTime = time.Time{}, time.Time{}
		// Normalize invalid UTF-8 bytes in expected strings to U+FFFD per byte as encoding/json does.
		sanitize := func(s string) string {
			var out string
			if b, err := json.Marshal(s); err == nil {
				_ = json.Unmarshal(b, &out)
			}
			return out
		}
		wantCopy.Model = sanitize(wantCopy.Model)
		if len(wantCopy.Buckets) > 0 {
			wantCopy.Buckets = append([]aggregate(nil), wantCopy.Buckets...)
			for i := range wantCopy.Buckets {
				wantCopy.Buckets[i].Model = sanitize(wantCopy.Buckets[i].Model)
			}
		}
		if len(wantCopy.Errors) > 0 {
			wantCopy.Errors = append([]UpstreamError(nil), wantCopy.Errors...)
			for i := range wantCopy.Errors {
				wantCopy.Errors[i].Model = sanitize(wantCopy.Errors[i].Model)
				if !gotCopy.Errors[i].At.Equal(wantCopy.Errors[i].At) {
					t.Fatalf("%s error[%d].At mismatch: %v != %v", path, i, gotCopy.Errors[i].At, wantCopy.Errors[i].At)
				}
				gotCopy.Errors[i].At, wantCopy.Errors[i].At = time.Time{}, time.Time{}
			}
		}
		if wantCopy.Claude != nil {
			c := *wantCopy.Claude
			c.Model = sanitize(c.Model)
			if !gotCopy.Claude.At.Equal(c.At) {
				t.Fatalf("%s claude.At mismatch: %v != %v", path, gotCopy.Claude.At, c.At)
			}
			gc := *gotCopy.Claude
			gc.At, c.At = time.Time{}, time.Time{}
			gotCopy.Claude, wantCopy.Claude = &gc, &c
		}
		if !reflect.DeepEqual(gotCopy, wantCopy) {
			t.Fatalf("%s round-trip mismatch:\n got: %+v\nwant: %+v", path, gotCopy, wantCopy)
		}
	}
}

func TestHTTPCancelDoesNotAbortSharedScanForGate(t *testing.T) {
	h := newGateScanHarness(t, optInGateConfig)
	writeThresholdErrors(t, h.claude, fixedNow().Add(-time.Minute))
	t.Cleanup(h.svc.Close)

	mux := http.NewServeMux()
	h.svc.Register(mux)

	reqCtx, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()
	httpDone := make(chan int, 1)
	go func() {
		req := httptest.NewRequest("GET", "/api/usage/summary?days=7", nil).WithContext(reqCtx)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		httpDone <- rec.Code
	}()

	// Wait for the HTTP request to claim the shared singleton scan.
	h.waitEntered()

	// Gate arrives and binds to the HTTP-initiated scan generation.
	gateDone := h.startGate(context.Background())
	h.next(scanWaiting)

	// Browser closes the HTTP request while the shared scan is still paused.
	cancelReq()
	select {
	case <-httpDone:
	case <-time.After(3 * time.Second):
		t.Fatal("HTTP handler did not return promptly after request cancellation")
	}

	// Release the shared scan; it must finish under the service lifecycle context
	// so Gate succeeds instead of receiving context.Canceled.
	h.owner.open()
	if err := h.result(gateDone); err != nil {
		t.Fatalf("Gate failed after unrelated HTTP request cancelled: %v", err)
	}
	gate, err := h.svc.Gate()
	if err != nil || gate.Mode != providers.UpstreamHold || gate.Burst == nil || gate.Burst.Sessions != 3 {
		t.Fatalf("Gate after detached HTTP scan: %+v %v", gate, err)
	}
}

func TestFinishScanRunPreservesScanningAfterSetLocation(t *testing.T) {
	h := newGateScanHarness(t, optInGateConfig)
	h.owner.open()
	t.Cleanup(h.svc.Close)

	h.svc.Start(context.Background())
	// Wait for the startup scan to complete.
	deadline := time.Now().Add(5 * time.Second)
	for h.svc.scanInFlight() {
		if time.Now().After(deadline) {
			t.Fatal("startup scan did not finish")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Pause the next scan claimed by an external caller.
	callerBarrier := h.pause(scanClaimed)
	callerCtx, cancelCaller := context.WithCancel(context.Background())
	defer cancelCaller()
	callerDone := h.startScan(callerCtx)
	h.waitSignal(callerBarrier.entered, "caller scan did not claim ownership")

	// While callerScan (tzGen=0) is in flight, switch timezone: SetLocation bumps
	// tzGen to 1, drops published state, sets scanning=true, and wakes s.loop.
	h.svc.SetLocation("UTC", time.UTC)

	// Hold the upcoming rebuild scan (from s.loop) at scanClaimed as well, so we
	// can observe scanning immediately after callerScan fails with Canceled.
	rebuildBarrier := h.pause(scanClaimed)
	cancelCaller()
	callerBarrier.open()
	if err := h.result(callerDone); !errors.Is(err, context.Canceled) {
		t.Fatalf("caller scan: got %v, want context.Canceled", err)
	}

	// finishScanRun must NOT have clobbered s.scanning=false while the live
	// background loop's timezone rebuild is pending/running.
	if !h.svc.scanInFlight() {
		t.Fatal("cancelled pre-SetLocation scan clobbered scanning=false before timezone rebuild")
	}

	// Wait for the background loop's UTC rebuild to claim and finish.
	h.waitSignal(rebuildBarrier.entered, "background loop did not start timezone rebuild")
	rebuildBarrier.open()
	deadline = time.Now().Add(5 * time.Second)
	for h.svc.scanInFlight() {
		if time.Now().After(deadline) {
			t.Fatal("timezone rebuild did not finish")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if sum := h.svc.Summary(1); sum.Timezone != "UTC" || sum.Scanning {
		t.Fatalf("post-rebuild summary: tz=%q scanning=%v", sum.Timezone, sum.Scanning)
	}
}

func BenchmarkWriteCacheFile(b *testing.B) {
	now := fixedNow()
	files := make(map[string]*fileState, 400)
	for i := range 400 {
		buckets := make([]aggregate, 10)
		for j := range buckets {
			buckets[j] = aggregate{
				Day:        uint32(20750 + j),
				Model:      "claude-sonnet-4-5-20250929",
				CWD:        fmt.Sprintf("/work/project-%d", i%20),
				Input:      int64(1000 + j*10),
				Output:     int64(500 + j*5),
				CacheRead:  int64(3000 + j*100),
				CacheWrite: int64(200 + j),
				Requests:   int64(3 + j),
			}
		}
		ids := make([]fileID, 40)
		for j := range ids {
			ids[j] = fileID{Day: 20759, Hash: uint64(i*1000 + j)}
		}
		files[fmt.Sprintf("/home/user/.claude/projects/-work-%d/session-%04d.jsonl", i%20, i)] = &fileState{
			Engine:  "claude",
			Label:   "Claude Code",
			Offset:  123456,
			Size:    123456,
			MTime:   now,
			Head:    "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			Model:   "claude-sonnet-4-5-20250929",
			CWD:     fmt.Sprintf("/work/project-%d", i%20),
			Buckets: buckets,
			IDs:     ids,
		}
	}
	var dst bytes.Buffer
	dst.Grow(2 << 20)
	b.ResetTimer()
	b.ReportAllocs()
	for range b.N {
		dst.Reset()
		if err := writeCacheFile(&dst, "Asia/Shanghai", files); err != nil {
			b.Fatal(err)
		}
	}
}
