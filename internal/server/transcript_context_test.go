package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

func TestTaskTranscriptRequestContext(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, scenario := range []string{"shared-read", "snapshot-wait", "refresh-wait", "already-cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			meta := providers.TaskMeta{ID: "request-context", TaskID: "request-context", Engine: "claude", CLI: "claude", Status: providers.TaskDone, Created: time.Now(), Attempts: 1}
			if scenario == "refresh-wait" {
				meta.Status, meta.Created = providers.TaskStarting, time.Now().Add(-providers.StartTimeout-time.Second)
			}
			dir := protocolTaskFixture(t, meta, "generation one\n")
			before, err := os.ReadFile(filepath.Join(dir, "meta.json"))
			if err != nil {
				t.Fatal(err)
			}
			lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0600)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			mode := syscall.LOCK_EX
			if scenario == "shared-read" {
				mode = syscall.LOCK_SH
			}
			if err := syscall.Flock(int(lock.Fd()), mode); err != nil {
				t.Fatal(err)
			}
			timeout := 100 * time.Millisecond
			if scenario == "shared-read" {
				timeout = time.Second
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			if scenario == "already-cancelled" {
				cancel()
			}
			req := httptest.NewRequest("GET", "/api/tasks/"+meta.ID+"/transcript?since=4&generation=0", nil).WithContext(ctx)
			req.SetPathValue("id", meta.ID)
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				w := httptest.NewRecorder()
				(&Server{}).taskTranscript(w, req)
				done <- w
			}()
			var response *httptest.ResponseRecorder
			select {
			case response = <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("handler did not return while fixture flock was held")
			}
			if scenario == "shared-read" {
				var got transcriptView
				if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil || response.Code != 200 || got.ID != meta.ID || got.Text != "generation one\n" || got.Generation != 1 || got.Next != int64(len(got.Text)) {
					t.Fatalf("shared handler: HTTP %d %s err=%v", response.Code, response.Body.String(), err)
				}
			} else if response.Code < 400 || response.Code == 404 || !strings.Contains(response.Body.String(), ctx.Err().Error()) || strings.Contains(response.Body.String(), "generation one") {
				t.Fatalf("cancelled handler: HTTP %d %s", response.Code, response.Body.String())
			}
			after, err := os.ReadFile(filepath.Join(dir, "meta.json"))
			if err != nil || string(after) != string(before) {
				t.Fatalf("request changed fixture metadata: %v", err)
			}
		})
	}
}
