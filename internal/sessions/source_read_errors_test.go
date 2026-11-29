package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type sourceReadStatus struct {
	Error        string
	SourceErrors []struct{ Engine, Home, Path, Error string }
}

func readSourceStatus(t *testing.T, ix *Index) sourceReadStatus {
	t.Helper()
	_, status := ix.Snapshot()
	b, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	var result sourceReadStatus
	if err := json.Unmarshal(b, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func sourceReadRecord(t *testing.T, engine, home, folder, id string) string {
	t.Helper()
	path := filepath.Join(home, "projects", folder, id+".jsonl")
	body := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":\"/fixture/repo\",\"message\":{\"role\":\"user\",\"content\":\"searchable-healthy\"}}\n", id)
	if engine == "codex" {
		path = filepath.Join(home, "sessions", folder, "rollout-"+id+".jsonl")
		body = fmt.Sprintf("{\"type\":\"session_meta\",\"payload\":{\"id\":%q,\"cwd\":\"/fixture/repo\",\"source\":\"cli\"}}\n{\"type\":\"response_item\",\"payload\":{\"type\":\"message\",\"role\":\"user\",\"content\":\"searchable-healthy\"}}\n", id)
	}
	writeFile(t, path, body)
	return path
}

func TestSourceReadPermissionFailures(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		for _, area := range []string{"root", "nested", "transcript"} {
			for _, warm := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/warm=%v", engine, area, warm), func(t *testing.T) {
					_, home, cache := newIndex(t)
					blocked, good, missing := filepath.Join(home, "blocked"), filepath.Join(home, "good"), filepath.Join(home, "missing")
					opts := Options{CacheDir: cache, ClaudeHomes: []string{filepath.Join(home, "absent-claude")}, CodexHomes: []string{filepath.Join(home, "absent-codex")}}
					if engine == "claude" {
						opts.ClaudeHomes = []string{blocked, good, missing}
					} else {
						opts.CodexHomes = []string{blocked, good, missing}
					}
					ix := New(opts)
					file := sourceReadRecord(t, engine, blocked, "blocked-folder", "blocked-record")
					sourceReadRecord(t, engine, blocked, "readable-folder", "sibling-record")
					sourceReadRecord(t, engine, good, "records", "good-record")
					if warm {
						if list, err := ix.List(context.Background(), ""); err != nil || len(list) != 3 {
							t.Fatalf("warm fixture: rows=%d err=%v", len(list), err)
						}
						// The ordinary incremental scanner will actually read the file.
						appendFile(t, file, "{}\n")
					}
					deletedSibling := warm && area != "root"
					if deletedSibling {
						sibling := filepath.Join(blocked, "projects", "readable-folder", "sibling-record.jsonl")
						if engine == "codex" {
							sibling = filepath.Join(blocked, "sessions", "readable-folder", "rollout-sibling-record.jsonl")
						}
						if err := os.Remove(sibling); err != nil {
							t.Fatal(err)
						}
					}
					locked := file
					if area == "nested" {
						locked = filepath.Dir(file)
					} else if area == "root" {
						locked = filepath.Dir(filepath.Dir(file))
					}
					mode := os.FileMode(0700)
					if area == "transcript" {
						mode = 0600
					}
					if err := os.Chmod(locked, 0); err != nil {
						t.Fatal(err)
					}
					defer os.Chmod(locked, mode)
					probe, err := os.Open(locked)
					if probe != nil {
						probe.Close()
					}
					if !errors.Is(err, os.ErrPermission) {
						t.Fatalf("fixture requires real permission denied; uid=%d path=%s err=%v", os.Geteuid(), locked, err)
					}
					t.Logf("real permission denied: engine=%s uid=%d path=%s", engine, os.Geteuid(), locked)
					sourceReadRecord(t, engine, good, "records", "new-readable-record")
					list, err := ix.List(context.Background(), "")
					if err != nil {
						t.Fatalf("a source failure discarded readable results: %v", err)
					}
					status := readSourceStatus(t, ix)
					if status.Error == "" || len(status.SourceErrors) == 0 {
						t.Fatalf("SOURCE_READ_DIAGNOSTIC_MISSING: rows=%d status=%+v", len(list), status)
					}
					found := false
					for _, failure := range status.SourceErrors {
						if failure.Engine == engine && failure.Home == blocked && failure.Path == locked && strings.Contains(strings.ToLower(failure.Error), "permission denied") {
							found = true
						}
						if failure.Home == missing {
							t.Fatalf("missing native home became a read failure: %+v", failure)
						}
					}
					if !found || !strings.Contains(status.Error, locked) {
						t.Fatalf("failure lost source/path: %+v", status)
					}
					ids := []string{}
					for _, row := range list {
						ids = append(ids, row.ID)
					}
					want := 3
					if warm {
						want = 4
					} else if area == "root" {
						want = 2
					}
					if deletedSibling {
						want--
					}
					if len(list) != want || !slices.Contains(ids, "good-record") || !slices.Contains(ids, "new-readable-record") || warm && !slices.Contains(ids, "blocked-record") {
						t.Fatalf("readable/last-good records lost: got=%v want count=%d", ids, want)
					}
					if deletedSibling && slices.Contains(ids, "sibling-record") {
						t.Fatalf("failure retained a deleted record outside its path: %v", ids)
					}
					for _, query := range []string{"searchable-healthy", "no-synthetic-match"} {
						result, err := ix.Search(context.Background(), SearchOptions{Query: query, RG: searchRG(t)})
						if err != nil {
							t.Fatalf("search lost partial readable results: %v", err)
						}
						raw, _ := json.Marshal(result)
						if !strings.Contains(string(raw), `"sourceErrors"`) || query == "searchable-healthy" && result.Total < 2 || query == "no-synthetic-match" && result.Total != 0 {
							t.Fatalf("search omitted source failure/healthy results: %s", raw)
						}
					}
					cancelled, stop := context.WithCancel(context.Background())
					stop()
					if _, err := ix.Search(cancelled, SearchOptions{Query: "searchable-healthy", Cached: true, RG: searchRG(t)}); !errors.Is(err, context.Canceled) {
						t.Fatalf("cancelled cached source search returned success: %v", err)
					}
					if err := os.Chmod(locked, mode); err != nil {
						t.Fatal(err)
					}
					list, err = ix.List(context.Background(), "")
					status = readSourceStatus(t, ix)
					recovered := 4
					if deletedSibling {
						recovered--
					}
					if err != nil || len(list) != recovered || status.Error != "" || len(status.SourceErrors) != 0 {
						t.Fatalf("permission recovery did not clear failure/restore records: rows=%d status=%+v err=%v", len(list), status, err)
					}
					ctx, cancel := context.WithCancel(context.Background())
					cancel()
					if _, err := ix.List(ctx, ""); !errors.Is(err, context.Canceled) {
						t.Fatalf("cancel not propagated: %v", err)
					}
					if failures := readSourceStatus(t, ix).SourceErrors; len(failures) != 0 {
						t.Fatalf("cancel became a source read failure: %+v", failures)
					}
				})
			}
		}
	}
}

func TestSourceReadMissingHomesAreEmpty(t *testing.T) {
	ix, _, _ := newIndex(t) // Both default native homes are absent.
	rows, err := ix.List(context.Background(), "")
	status := readSourceStatus(t, ix)
	if err != nil || len(rows) != 0 || status.Error != "" || len(status.SourceErrors) != 0 {
		t.Fatalf("missing homes are not normal empty sources: rows=%d status=%+v err=%v", len(rows), status, err)
	}
}

func TestSourceReadRefreshPublishesPartial(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			_, home, cache := newIndex(t)
			bad, good := filepath.Join(home, "bad"), filepath.Join(home, "good")
			opts := Options{CacheDir: cache, ClaudeHomes: []string{filepath.Join(home, "absent-claude")}, CodexHomes: []string{filepath.Join(home, "absent-codex")}}
			if engine == "claude" {
				opts.ClaudeHomes = []string{bad, good}
			} else {
				opts.CodexHomes = []string{bad, good}
			}
			ix := New(opts)
			file := sourceReadRecord(t, engine, bad, "records", "bad-record")
			sourceReadRecord(t, engine, good, "records", "good-record")
			locked := filepath.Dir(filepath.Dir(file))
			if err := os.Chmod(locked, 0); err != nil {
				t.Fatal(err)
			}
			defer os.Chmod(locked, 0700)
			probe, err := os.Open(locked)
			if probe != nil {
				probe.Close()
			}
			if !errors.Is(err, os.ErrPermission) {
				t.Fatalf("fixture did not produce permission denied: %v", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			refresh := func() ([]Session, ScanStatus) {
				t.Helper()
				ix.Refresh(ctx, true)
				tick := time.NewTicker(10 * time.Millisecond)
				defer tick.Stop()
				for {
					rows, status := ix.Snapshot()
					if !status.Scanning {
						return rows, status
					}
					select {
					case <-tick.C:
					case <-ctx.Done():
						t.Fatal("background source scan did not settle")
					}
				}
			}
			rows, status := refresh()
			if len(rows) != 1 || rows[0].ID != "good-record" || status.Error == "" || len(status.SourceErrors) != 1 {
				t.Fatalf("Refresh lost readable publication/source error: rows=%+v status=%+v", rows, status)
			}
			if err := os.Chmod(locked, 0700); err != nil {
				t.Fatal(err)
			}
			rows, status = refresh()
			if len(rows) != 2 || status.Error != "" || len(status.SourceErrors) != 0 {
				t.Fatalf("Refresh recovery retained errors/lost records: rows=%+v status=%+v", rows, status)
			}
		})
	}
}
