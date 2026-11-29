package usagestats

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

func TestUpstreamCacheV4ReclassifiesExistingTranscripts(t *testing.T) {
	for _, appendBeforeUpgrade := range []bool{false, true} {
		name := "unchanged"
		if appendBeforeUpgrade {
			name = "append-before-upgrade"
		}
		t.Run(name, func(t *testing.T) {
			h := newGateScanHarness(t, optInGateConfig)
			stamp := fixedNow().Add(-time.Minute).Format(time.RFC3339)
			paths := make([]string, 3)
			for i := range paths {
				sid := fmt.Sprintf("aaaaaaaa-0000-0000-0000-%012d", i+1)
				paths[i] = filepath.Join(h.claude, "projects", "-w", sid+".jsonl")
				writeFile(t, paths[i],
					line(map[string]any{"type": "user", "message": map[string]any{"content": strings.Repeat("x", 2*headBytes)}})+
						claudeRecord("ok-"+sid, stamp, "/work/upstream", "vendor/model-a", 10, 20, 30, 40)+
						claudeUpstreamError("bad-a-"+sid, stamp, "vendor/model-a", "API Error: 400 Upstream request failed: This Go model requires Global regions.")+
						claudeUpstreamError("bad-b-"+sid, stamp, "vendor/model-a", "API Error: 400 Upstream request failed: This Go model requires Global regions.")+
						claudeUpstreamError("quota-"+sid, stamp, "vendor/model-a", "API Error: Request rejected (429) · upstream account quota usage limit has been reached; wait for quota to reset"))
			}
			h.owner.open()
			if err := h.result(h.startScan(context.Background())); err != nil {
				t.Fatal(err)
			}
			if err := h.svc.Flush(); err != nil {
				t.Fatal(err)
			}
			// A legitimate v4 wire index: full native offsets, real four-counter
			// buckets/IDs, and precisely the categories the old parser persisted.
			old := readCacheFile(t, h.svc.statePath)
			old.Version = 4
			for i, path := range paths {
				sid := fmt.Sprintf("aaaaaaaa-0000-0000-0000-%012d", i+1)
				old.Files[path].Errors = []UpstreamError{
					{At: fixedNow().Add(-time.Minute), Kind: providers.UpstreamRequestFailed, Model: "vendor/model-a", Key: "claude\x00bad-a-" + sid},
					{At: fixedNow().Add(-time.Minute), Kind: providers.UpstreamRequestFailed, Model: "vendor/model-a", Key: "claude\x00bad-b-" + sid},
					{At: fixedNow().Add(-time.Minute), Kind: providers.UpstreamRateLimit, Model: "vendor/model-a", Key: "claude\x00quota-" + sid},
				}
			}
			b, err := json.Marshal(old)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, h.svc.statePath, string(b))
			want := Bucket{Input: 30, Output: 60, CacheRead: 90, CacheWrite: 120, Requests: 3}
			wantErrors := 3
			wantAction := actionKeep
			if appendBeforeUpgrade {
				appendFile(t, paths[0], claudeRecord("new-ok", stamp, "/work/upstream", "vendor/model-a", 7, 8, 9, 10)+
					claudeUpstreamError("new-quota", stamp, "vendor/model-a", "API Error: Request rejected (429) · upstream account quota usage limit has been reached"))
				want.Input += 7
				want.Output += 8
				want.CacheRead += 9
				want.CacheWrite += 10
				want.Requests++
				wantErrors++
				wantAction = actionAppend
			}
			info, err := os.Stat(paths[0])
			if err != nil {
				t.Fatal(err)
			}
			if action := classify(paths[0], old.Files[paths[0]], info, fixedNow().AddDate(0, 0, -30)); action != wantAction {
				t.Fatalf("v4 fixture must exercise keep/append, got %v want %v", action, wantAction)
			}
			// The first page request performs the upgrade itself. No deletion of
			// the cache, touch/truncation of native files, or forced Refresh.
			svc, err := New(h.svc.opts)
			if err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			svc.Register(mux)
			read := func(path string, dest any) {
				t.Helper()
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
				}
				if err := json.Unmarshal(rec.Body.Bytes(), dest); err != nil {
					t.Fatal(err)
				}
			}
			assertPage := func() {
				t.Helper()
				var summary Summary
				read("/api/usage/summary?days=1", &summary)
				got := summary.Today
				if got.Input != want.Input || got.Output != want.Output || got.CacheRead != want.CacheRead || got.CacheWrite != want.CacheWrite || got.Requests != want.Requests {
					t.Fatalf("upgrade duplicated or lost four counters: %+v want %+v", got, want)
				}
				var status UpstreamStatus
				read("/api/usage/upstream?days=1", &status)
				if status.Errors != wantErrors || len(status.ByKind) != 1 || status.ByKind[0].Name != providers.UpstreamQuota || status.ByKind[0].Errors != wantErrors {
					t.Fatalf("v4 classifications survived upgrade: %+v", status)
				}
				var gate UpstreamGateResponse
				read("/api/upstream/gate", &gate)
				if !gate.Allowed || gate.Mode != providers.UpstreamOpen {
					t.Fatalf("v4 user errors caused a false hold: %+v", gate)
				}
			}
			assertPage()
			if err := svc.Flush(); err != nil {
				t.Fatal(err)
			}
			if got := readCacheFile(t, svc.statePath).Version; got != cacheVersion || got == 4 {
				t.Fatalf("reclassified cache not upgraded: %d", got)
			}
			if err := svc.Scan(context.Background()); err != nil {
				t.Fatal(err)
			}
			assertPage()
			svc, err = New(h.svc.opts)
			if err != nil {
				t.Fatal(err)
			}
			mux = http.NewServeMux()
			svc.Register(mux)
			assertPage()
			if after, err := os.Stat(paths[0]); err != nil || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
				t.Fatal("upgrade changed the native transcript")
			}
		})
	}
}
