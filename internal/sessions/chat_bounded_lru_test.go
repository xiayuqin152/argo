package sessions

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/perfmode"
)

func lruChatRecord(id, text string) string {
	prefix := `{"type":"user","uuid":"` + id + `","message":{"content":[{"type":"text","text":"` + text +
		`"},{"type":"text","text":"second-` + id + `"},{"type":"text","text":"third-` + id + `"}]},"pad":"`
	const suffix = `"}` + "\n"
	pad := pageChunk + 2048 - len(prefix) - len(suffix)
	if pad < 0 {
		panic("lru chat fixture prefix too long")
	}
	return prefix + strings.Repeat("x", pad) + suffix
}

func resetBoundedChatCache() {
	boundedChatCache.mu.Lock()
	defer boundedChatCache.mu.Unlock()
	clear(boundedChatCache.entries)
	boundedChatCache.head, boundedChatCache.tail = nil, nil
	boundedChatCache.totalBytes = 0
}

func boundedChatCacheEntryCount() int {
	boundedChatCache.mu.Lock()
	defer boundedChatCache.mu.Unlock()
	return len(boundedChatCache.entries)
}

func boundedChatCacheHas(path string) bool {
	boundedChatCache.mu.Lock()
	defer boundedChatCache.mu.Unlock()
	_, ok := boundedChatCache.entries[boundedChatCacheKeyFor("claude", path)]
	return ok
}

// Four concurrent panes or tabs read four transcripts in turn: each path keeps
// its own compact projection, so alternating reads hit the cache instead of
// evicting each other the way the previous single-slot cache did.
func TestBoundedChatCacheMultiSessionLRU(t *testing.T) {
	resetBoundedChatCache()
	t.Cleanup(resetBoundedChatCache)

	dir := t.TempDir()
	paths := make([]string, 4)
	lines := make([]string, 4)
	for i := range paths {
		paths[i] = filepath.Join(dir, fmt.Sprintf("session-%d.jsonl", i))
		lines[i] = lruChatRecord(fmt.Sprintf("s%d", i), fmt.Sprintf("payload-%04d", i))
		writeFile(t, paths[i], lines[i])
	}

	cold := make([]BoundedChatPage, len(paths))
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := range paths {
		cold[i] = boundedPage(t, "claude", paths[i], "", "before")
		if len(cold[i].Items) != 3 || cold[i].Items[0].Text != fmt.Sprintf("payload-%04d", i) || cold[i].Size != int64(len(lines[i])) {
			t.Fatalf("cold session %d: %+v", i, cold[i])
		}
	}
	runtime.ReadMemStats(&after)
	coldAlloc := after.TotalAlloc - before.TotalAlloc
	if n := boundedChatCacheEntryCount(); n != len(paths) {
		t.Fatalf("cache holds %d sessions after cold reads, want %d", n, len(paths))
	}

	runtime.GC()
	runtime.ReadMemStats(&before)
	for round := range 4 {
		for i := range paths {
			j := i
			if round%2 == 1 {
				j = len(paths) - 1 - i
			}
			got := boundedPage(t, "claude", paths[j], "", "before")
			if !reflect.DeepEqual(got, cold[j]) {
				t.Fatalf("round %d session %d changed: %+v", round, j, got)
			}
		}
	}
	runtime.ReadMemStats(&after)
	warmAlloc := after.TotalAlloc - before.TotalAlloc
	t.Logf("cold alloc=%d bytes, 16 alternating warm reads alloc=%d bytes", coldAlloc, warmAlloc)
	for i, path := range paths {
		if !boundedChatCacheHas(path) {
			t.Fatalf("session %d was evicted by alternating reads", i)
		}
	}
	if warmAlloc >= coldAlloc/2 {
		t.Fatalf("alternating reads allocated %d bytes; cold reads %d; cache misses possible", warmAlloc, coldAlloc)
	}
}

// In-place same-size edits with a restored mtime, appends and truncation still
// invalidate only the changed session while the other sessions stay cached.
func TestBoundedChatCacheMultiSessionInvalidation(t *testing.T) {
	resetBoundedChatCache()
	t.Cleanup(resetBoundedChatCache)

	dir := t.TempDir()
	paths := make([]string, 4)
	lines := make([]string, 4)
	cold := make([]BoundedChatPage, 4)
	for i := range paths {
		paths[i] = filepath.Join(dir, fmt.Sprintf("invalidate-%d.jsonl", i))
		lines[i] = lruChatRecord(fmt.Sprintf("i%d", i), fmt.Sprintf("payload-%04d", i))
		writeFile(t, paths[i], lines[i])
		cold[i] = boundedPage(t, "claude", paths[i], "", "before")
	}

	// Same-size in-place rewrite of session 1 with mtime restored.
	info, err := os.Stat(paths[1])
	if err != nil {
		t.Fatal(err)
	}
	edited := []byte(strings.Replace(lines[1], "payload-0001", "rewrite-0001", 1))
	if len(edited) != len(lines[1]) {
		t.Fatal("rewrite changed the record size")
	}
	if err := os.WriteFile(paths[1], edited, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(paths[1], info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	rewritten := boundedPage(t, "claude", paths[1], "", "before")
	if len(rewritten.Items) != 3 || rewritten.Items[0].Text != "rewrite-0001" {
		t.Fatalf("same-size rewrite reused stale blocks: %+v", rewritten.Items)
	}
	for _, i := range []int{0, 2, 3} {
		if !boundedChatCacheHas(paths[i]) {
			t.Fatalf("session %d lost from cache after session 1 rewrite", i)
		}
		if got := boundedPage(t, "claude", paths[i], "", "before"); !reflect.DeepEqual(got, cold[i]) {
			t.Fatalf("session %d changed after session 1 rewrite", i)
		}
	}

	// Append a new complete record; the cached old record must still connect.
	extra := `{"type":"assistant","uuid":"extra","message":{"content":[{"type":"text","text":"appended-text"}]}}` + "\n"
	appendFile(t, paths[1], extra)
	appended := boundedPage(t, "claude", paths[1], "", "before")
	if appended.Size != int64(len(edited)+len(extra)) || len(appended.Items) != 4 || appended.Items[3].Text != "appended-text" || appended.Items[0].Text != "rewrite-0001" {
		t.Fatalf("append reread = %+v", appended)
	}

	// Truncate to a shorter record: stale blocks must disappear and the
	// truncated session must leave the cache.
	short := `{"type":"user","uuid":"short","message":{"content":[{"type":"text","text":"truncated-text"}]}}` + "\n"
	if err := os.WriteFile(paths[1], []byte(short), 0600); err != nil {
		t.Fatal(err)
	}
	truncated := boundedPage(t, "claude", paths[1], "", "before")
	if truncated.Size != int64(len(short)) || len(truncated.Items) != 1 || truncated.Items[0].Text != "truncated-text" {
		t.Fatalf("truncated reread = %+v", truncated)
	}
	if boundedChatCacheHas(paths[1]) {
		t.Fatal("truncated transcript kept a stale cache entry")
	}
	for _, i := range []int{0, 2, 3} {
		if !boundedChatCacheHas(paths[i]) {
			t.Fatalf("session %d lost from cache after session 1 truncation", i)
		}
	}
}

func setBoundedChatPerfMode(t *testing.T, mode string) {
	t.Helper()
	prev := perfmode.Current()
	t.Cleanup(func() {
		if prev == perfmode.Eco {
			_ = os.Setenv(perfmode.EnvVar, string(perfmode.Eco))
		} else {
			_ = os.Unsetenv(perfmode.EnvVar)
		}
		perfmode.Refresh()
	})
	if mode == "" {
		_ = os.Unsetenv(perfmode.EnvVar)
	} else {
		_ = os.Setenv(perfmode.EnvVar, mode)
	}
	perfmode.Refresh()
}

func TestBoundedChatCacheLimits(t *testing.T) {
	resetBoundedChatCache()
	t.Cleanup(resetBoundedChatCache)
	setBoundedChatPerfMode(t, "")

	record := func(i int) *boundedChatCachedRecord {
		return &boundedChatCachedRecord{start: int64(i), end: int64(i + 1)}
	}
	key := func(i int) boundedChatCacheKey {
		return boundedChatCacheKeyFor("claude", fmt.Sprintf("/sessions/lru-%d.jsonl", i))
	}

	// Normal mode keeps at most 32 sessions.
	for i := 0; i < boundedChatCacheMaxEntries+1; i++ {
		boundedChatCache.put(key(i), record(i), 1)
	}
	if n := boundedChatCacheEntryCount(); n != boundedChatCacheMaxEntries {
		t.Fatalf("normal capacity = %d, want %d", n, boundedChatCacheMaxEntries)
	}
	if _, ok := boundedChatCache.entries[key(0)]; ok {
		t.Fatal("oldest session was not evicted at capacity")
	}
	if _, ok := boundedChatCache.entries[key(boundedChatCacheMaxEntries)]; !ok {
		t.Fatal("newest session missing at capacity")
	}

	// Normal mode keeps at most 32 MiB of retained cache weight.
	resetBoundedChatCache()
	const fourMiB = 4 << 20
	for i := 0; i < 9; i++ {
		boundedChatCache.put(key(i), record(i), fourMiB)
	}
	if n := boundedChatCacheEntryCount(); n != 8 {
		t.Fatalf("normal byte budget kept %d entries, want 8 (32 MiB / 4 MiB)", n)
	}
	if _, ok := boundedChatCache.entries[key(0)]; ok {
		t.Fatal("oldest session was not evicted by the byte budget")
	}

	// Eco mode keeps at most 8 sessions and 8 MiB.
	setBoundedChatPerfMode(t, string(perfmode.Eco))
	resetBoundedChatCache()
	for i := 0; i < boundedChatCacheEcoEntries+1; i++ {
		boundedChatCache.put(key(i), record(i), 1)
	}
	if n := boundedChatCacheEntryCount(); n != boundedChatCacheEcoEntries {
		t.Fatalf("eco capacity = %d, want %d", n, boundedChatCacheEcoEntries)
	}
	if _, ok := boundedChatCache.entries[key(0)]; ok {
		t.Fatal("oldest session was not evicted at eco capacity")
	}
	resetBoundedChatCache()
	for i := 0; i < 3; i++ {
		boundedChatCache.put(key(i), record(i), fourMiB)
	}
	if n := boundedChatCacheEntryCount(); n != 2 {
		t.Fatalf("eco byte budget kept %d entries, want 2 (8 MiB / 4 MiB)", n)
	}
	if _, ok := boundedChatCache.entries[key(0)]; ok {
		t.Fatal("oldest session was not evicted by the eco byte budget")
	}
}

// The envelope helper replaces the provider probe that cloned each record; it
// must agree with providers.ChatRecord on every Claude envelope filter.
func TestBoundedClaudeEnvelopeWantedMatchesProviderFilter(t *testing.T) {
	reference := func(object map[string]any) bool {
		probe := maps.Clone(object)
		probe["uuid"], probe["timestamp"], probe["cwd"] = "", "", ""
		probe["message"] = map[string]any{"content": "bounded envelope probe"}
		return len(providers.ChatRecord("claude", probe)) > 0
	}
	content := []any{map[string]any{"type": "text", "text": "visible"}}
	cases := []map[string]any{
		{"type": "user", "uuid": "u1", "message": map[string]any{"content": content}},
		{"type": "assistant", "uuid": "a1", "message": map[string]any{"content": content}},
		{"type": "user", "isSidechain": true, "message": map[string]any{"content": content}},
		{"type": "assistant", "isCompactSummary": true, "message": map[string]any{"content": content}},
		{"type": "user", "isMeta": true, "message": map[string]any{"content": content}},
		{"type": "user", "origin": map[string]any{"kind": "task-notification"}, "promptSource": "system", "turnOrigin": "task_notification", "message": map[string]any{"content": content}},
		{"type": "user", "origin": map[string]any{"kind": "task-notification"}, "promptSource": "system", "message": map[string]any{"content": content}},
		{"type": "user", "origin": map[string]any{"kind": "task-notification"}, "promptSource": "typed", "turnOrigin": "task_notification", "message": map[string]any{"content": content}},
		{"type": "system", "subtype": "compact_boundary", "compactMetadata": map[string]any{"trigger": "manual", "preTokens": float64(64000)}},
		{"type": "system", "subtype": "local_command", "content": "<local-command-stdout>done</local-command-stdout>"},
		{"type": "system", "subtype": "local_command", "content": "plain text"},
		{"type": "system", "subtype": "other"},
		{"type": "progress", "data": "ignored"},
		{"type": "summary", "summary": "ignored"},
	}
	for i, object := range cases {
		got := boundedClaudeEnvelopeWanted(str(object["type"]), object)
		if want := reference(object); got != want {
			t.Errorf("case %d %+v: envelope = %v, provider filter = %v", i, object, got, want)
		}
	}
}
