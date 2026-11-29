package sessions

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// FT90-01: every rendering the CLIs write (measured on this host's records
// and the claude/codex binaries) maps to its kind; a missing one is the user's.
func TestSessionOriginAndKind(t *testing.T) {
	ix, home, _ := newIndex(t)
	claude := func(n, entry string) string {
		id := "5f0c6a7e-0000-4000-8000-0000000009" + n
		field := ""
		if entry != "" {
			field = `"entrypoint":"` + entry + `",`
		}
		writeFile(t, filepath.Join(home, ".claude", "projects", "-w", id+".jsonl"),
			`{"type":"user",`+field+`"sessionId":"`+id+`","cwd":"/w","timestamp":"2026-11-05T10:00:`+n+`Z","message":{"role":"user","content":"p`+n+`"}}`+"\n")
		return id
	}
	codex := func(n, meta string) string {
		id := "0199aaaa-0000-7000-8000-0000000009" + n
		writeFile(t, filepath.Join(home, ".codex", "sessions", "2026", "11", "05", "rollout-"+id+".jsonl"),
			`{"type":"session_meta","timestamp":"2026-11-05T10:00:`+n+`Z","payload":{"id":"`+id+`","cwd":"/w"`+meta+`}}`+"\n"+
				`{"type":"response_item","timestamp":"2026-11-05T10:01:`+n+`Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"p`+n+`"}]}}`+"\n")
		return id
	}
	cases := []struct{ id, origin, kind string }{
		{claude("10", "cli"), "cli", KindInteractive},
		{claude("11", "sdk-cli"), "sdk-cli", KindHeadless},
		{claude("12", "sdk-ts"), "sdk-ts", KindHeadless},
		{claude("13", "claude-vscode"), "claude-vscode", KindInteractive},
		{claude("14", ""), "", KindInteractive},
		{codex("20", `,"originator":"codex-tui","source":"cli"`), "codex-tui", KindInteractive},
		{codex("21", `,"originator":"codex_exec","source":"exec"`), "codex_exec", KindHeadless},
		{codex("22", `,"source":"exec"`), "exec", KindHeadless},
		{codex("23", `,"originator":"codex_sdk_ts"`), "codex_sdk_ts", KindHeadless},
		{codex("24", `,"originator":"orca_desktop","source":"vscode"`), "orca_desktop", KindInteractive},
		{codex("25", ``), "", KindInteractive},
	}
	// BG120-01: any record a person typed makes the session theirs; the
	// origin stays the first record's. Shapes measured with the real CLIs
	// (resume_probe.py): Claude writes entrypoint cli on the resumed TUI's
	// records, Codex writes no new session_meta but task_started
	// turn_attribution.turn_trigger "user" (codex exec turns are "exec").
	claudeLine := func(id, entry, text string) string {
		return `{"type":"user","entrypoint":"` + entry + `","sessionId":"` + id + `","cwd":"/w","timestamp":"2026-11-05T11:00:00Z","message":{"role":"user","content":"` + text + `"}}` + "\n"
	}
	codexTurn := func(trigger string) string {
		return `{"type":"event_msg","timestamp":"2026-11-05T11:00:00Z","payload":{"type":"task_started","turn_attribution":{"turn_id":"t","turn_trigger":"` + trigger + `"},"turn_id":"t"}}` + "\n"
	}
	claudeFile := func(id string) string { return filepath.Join(home, ".claude", "projects", "-w", id+".jsonl") }
	codexFile := func(id string) string {
		return filepath.Join(home, ".codex", "sessions", "2026", "11", "05", "rollout-"+id+".jsonl")
	}
	for _, c := range []struct {
		id, origin, kind string
		path, add        string
	}{
		{claude("15", "cli"), "cli", KindInteractive, "", claudeLine("", "sdk-cli", "claude -p 续接")},
		{claude("16", "sdk-cli"), "sdk-cli", KindInteractive, "", claudeLine("", "cli", "恢复后亲手聊")},
		{claude("17", "sdk-cli"), "sdk-cli", KindHeadless, "", claudeLine("", "sdk-cli", "task send 续接")},
		{codex("26", `,"originator":"codex_exec","source":"exec"`), "codex_exec", KindInteractive, "codex", codexTurn("exec") + codexTurn("user")},
		{codex("27", `,"originator":"codex_exec","source":"exec"`), "codex_exec", KindHeadless, "codex", codexTurn("exec") + codexTurn("queue")},
	} {
		path := claudeFile(c.id)
		add := strings.Replace(c.add, `"sessionId":""`, `"sessionId":"`+c.id+`"`, 1)
		if c.path == "codex" {
			path = codexFile(c.id)
		}
		appendFile(t, path, add)
		cases = append(cases, struct{ id, origin, kind string }{c.id, c.origin, c.kind})
	}

	list, err := ix.List(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Session{}
	for _, s := range list {
		got[s.ID] = s
	}
	for _, c := range cases {
		if s := got[c.id]; s.Origin != c.origin || s.Kind != c.kind {
			t.Errorf("%s: origin %q kind %q, want %q %q", c.id, s.Origin, s.Kind, c.origin, c.kind)
		}
	}
}

// D68: the origin index is cache state. A cache older than the compatible
// floor is dropped and rebuilt from the transcripts, and a rebuild whose save
// failed is saved by the next scan even though no transcript changed since.
// (Caches from minCacheVersion onward are reused; see
// TestFirstReplyCacheUpgradeRebuildsOldIndex for the reply-field upgrade.)
func TestOldCacheIsRebuiltAndItsSaveRetried(t *testing.T) {
	ix, home, cache := newIndex(t)
	sid := "5f0c6a7e-0000-4000-8000-000000000801"
	writeFile(t, filepath.Join(home, ".claude", "projects", "-w", sid+".jsonl"),
		`{"type":"user","entrypoint":"sdk-cli","sessionId":"`+sid+`","cwd":"/w","timestamp":"2026-11-05T10:00:00Z","message":{"role":"user","content":"你在为 Argo 开发"}}`+"\n")
	ctx := context.Background()
	if _, err := ix.List(ctx, ""); err != nil {
		t.Fatal(err)
	}
	// A cache below the compatible floor, with a marker a rebuild replaces.
	file := filepath.Join(cache, "index.json")
	var c map[string]any
	b, err := os.ReadFile(file)
	if err != nil || json.Unmarshal(b, &c) != nil {
		t.Fatal(err)
	}
	c["version"] = minCacheVersion - 1
	for _, st := range c["files"].(map[string]any) {
		delete(st.(map[string]any), "origin")
		st.(map[string]any)["first_prompt"] = "CACHED"
	}
	b, _ = json.Marshal(c)
	writeFile(t, file, string(b))

	if err := os.Chmod(cache, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(cache, 0700) })
	ix2 := New(Options{CacheDir: cache})
	list, err := ix2.List(ctx, "")
	if err != nil || len(list) != 1 || list[0].FirstPrompt != "你在为 Argo 开发" || list[0].Kind != KindHeadless {
		t.Fatalf("rebuilt list: %+v err=%v", list, err)
	}
	if b, _ := os.ReadFile(file); !strings.Contains(string(b), "CACHED") {
		t.Fatal("cache was written into a read-only directory")
	}
	if err := os.Chmod(cache, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := ix2.List(ctx, ""); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(file)
	if err := json.Unmarshal(b, &c); err != nil || c["version"] != float64(cacheVersion) || strings.Contains(string(b), "CACHED") || !strings.Contains(string(b), `"origin":"sdk-cli"`) {
		t.Fatalf("rebuilt cache not saved on retry: %.300s", b)
	}
}
