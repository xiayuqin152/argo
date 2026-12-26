package sessions

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"loom/internal/agent/providers"
)

func stage61ClaudeDirReadRecorder(t *testing.T) *[]string {
	t.Helper()
	var reads []string
	orig := claudeReadDir
	claudeReadDir = func(ctx context.Context, dir string, visit func(os.DirEntry) error) error {
		reads = append(reads, dir)
		return orig(ctx, dir, visit)
	}
	t.Cleanup(func() { claudeReadDir = orig })
	return &reads
}

func TestStage61ClaudeDirCacheReusesStableProjectDirectories(t *testing.T) {
	codexDirManifests.reset()
	t.Cleanup(codexDirManifests.reset)

	home := t.TempDir()
	native := filepath.Join(home, ".claude")
	root := filepath.Join(native, "projects")
	projA := filepath.Join(root, "-work-a")
	projB := filepath.Join(root, "-work-b")
	aPath := filepath.Join(projA, "a.jsonl")
	bPath := filepath.Join(projB, "b.jsonl")
	writeFile(t, aPath, "{}\n")
	writeFile(t, bPath, "{}\n")
	writeFile(t, filepath.Join(projA, ".ignored.jsonl"), "{}\n")
	writeFile(t, filepath.Join(root, ".hidden", "hidden.jsonl"), "{}\n")
	ageCodexDir(t, root, projA, projB, filepath.Join(root, ".hidden"))

	reads := stage61ClaudeDirReadRecorder(t)
	ctx := context.Background()
	got, err := claudeFiles(ctx, native)
	if err != nil || !slices.Equal(got, []string{aPath, bPath}) {
		t.Fatalf("cold claude scan: files=%v err=%v", got, err)
	}
	if len(*reads) != 3 {
		t.Fatalf("cold scan read %d directories (%v), want 3", len(*reads), *reads)
	}

	*reads = nil
	got, err = claudeFiles(ctx, native)
	if err != nil || !slices.Equal(got, []string{aPath, bPath}) {
		t.Fatalf("warm claude scan: files=%v err=%v", got, err)
	}
	if len(*reads) != 0 {
		t.Fatalf("warm old scan opened %d directories (%v), want 0", len(*reads), *reads)
	}

	// A transcript added below one project changes only that project's stamp.
	cPath := filepath.Join(projA, "c.jsonl")
	writeFile(t, cPath, "{}\n")
	*reads = nil
	got, err = claudeFiles(ctx, native)
	if err != nil || !slices.Equal(got, []string{aPath, cPath, bPath}) {
		t.Fatalf("after add: files=%v err=%v", got, err)
	}
	if !slices.Equal(*reads, []string{projA}) {
		t.Fatalf("after add read %v, want only %s", *reads, projA)
	}
	ageCodexDir(t, projA)
	*reads = nil
	if _, err := claudeFiles(ctx, native); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(*reads, []string{projA}) {
		t.Fatalf("aging project read %v, want only %s", *reads, projA)
	}
	*reads = nil
	if _, err := claudeFiles(ctx, native); err != nil {
		t.Fatal(err)
	}
	if len(*reads) != 0 {
		t.Fatalf("aged project reopened %d directories (%v), want 0", len(*reads), *reads)
	}

	if err := os.Remove(cPath); err != nil {
		t.Fatal(err)
	}
	*reads = nil
	got, err = claudeFiles(ctx, native)
	if err != nil || !slices.Equal(got, []string{aPath, bPath}) {
		t.Fatalf("after remove: files=%v err=%v", got, err)
	}
	if !slices.Equal(*reads, []string{projA}) {
		t.Fatalf("after remove read %v, want only %s", *reads, projA)
	}
	ageCodexDir(t, projA)
	*reads = nil
	if _, err := claudeFiles(ctx, native); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(*reads, []string{projA}) {
		t.Fatalf("re-cache after remove read %v, want only %s", *reads, projA)
	}

	// A new project directory changes the root stamp and is enumerated while
	// unchanged old projects still reuse their manifests.
	projC := filepath.Join(root, "-work-c")
	cNew := filepath.Join(projC, "new.jsonl")
	writeFile(t, cNew, "{}\n")
	*reads = nil
	got, err = claudeFiles(ctx, native)
	if err != nil || !slices.Equal(got, []string{aPath, bPath, cNew}) {
		t.Fatalf("new project: files=%v err=%v", got, err)
	}
	if !slices.Equal(*reads, []string{root, projC}) {
		t.Fatalf("new project read %v, want [%s %s]", *reads, root, projC)
	}
}

func TestStage61ClaudeDirCacheHotProjectAndSymlinks(t *testing.T) {
	codexDirManifests.reset()
	t.Cleanup(codexDirManifests.reset)

	home := t.TempDir()
	native := filepath.Join(home, ".claude")
	root := filepath.Join(native, "projects")
	hot := filepath.Join(root, "-hot")
	aPath := filepath.Join(hot, "a.jsonl")
	writeFile(t, aPath, "{}\n")
	ageCodexDir(t, root)

	reads := stage61ClaudeDirReadRecorder(t)
	ctx := context.Background()
	if got, err := claudeFiles(ctx, native); err != nil || !slices.Equal(got, []string{aPath}) {
		t.Fatalf("initial hot scan: files=%v err=%v", got, err)
	}
	*reads = nil
	if _, err := claudeFiles(ctx, native); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(*reads, []string{hot}) {
		t.Fatalf("hot project scan read %v, want only %s", *reads, hot)
	}

	// A symlinked project directory and a symlinked file are never followed.
	external := t.TempDir()
	extFile := filepath.Join(external, "ext.jsonl")
	writeFile(t, extFile, "{}\n")
	extDir := filepath.Join(external, "proj")
	writeFile(t, filepath.Join(extDir, "nested.jsonl"), "{}\n")
	if err := os.Symlink(extDir, filepath.Join(root, "-linked")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extFile, filepath.Join(hot, "link.jsonl")); err != nil {
		t.Fatal(err)
	}
	ageCodexDir(t, root, hot)
	codexDirManifests.reset()
	if got, err := claudeFiles(ctx, native); err != nil || !slices.Equal(got, []string{aPath}) {
		t.Fatalf("symlink scan: files=%v err=%v", got, err)
	}

	// Replacing a cached project directory with a symlink must not serve the
	// old manifest or follow the replacement.
	aside := filepath.Join(home, "hot-moved")
	if err := os.Rename(hot, aside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extDir, hot); err != nil {
		t.Fatal(err)
	}
	if got, err := claudeFiles(ctx, native); err != nil || len(got) != 0 {
		t.Fatalf("replaced project followed link: files=%v err=%v", got, err)
	}

	aliasHome := t.TempDir()
	aliasClaude := filepath.Join(aliasHome, ".claude")
	if err := os.MkdirAll(aliasClaude, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, filepath.Join(aliasClaude, "projects")); err != nil {
		t.Fatal(err)
	}
	if got, err := claudeFiles(ctx, aliasClaude); err != nil || len(got) != 0 {
		t.Fatalf("symlinked projects root followed: files=%v err=%v", got, err)
	}
}

func TestStage61ReadChatPageAroundIncludesFinalRecordWithoutNewline(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "tail.jsonl")
	only := strings.TrimSuffix(claudeJSONL(t, claudeRecord("assistant", "final answer", "2026-12-01T10:00:00Z")), "\n")
	writeFile(t, path, only)
	p, err := ReadChatPageAround(ctx, "claude", path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Records) == 0 || p.Records[len(p.Records)-1].Chat[0].Text != "final answer" {
		t.Fatalf("unterminated EOF record lost: %+v", p.Records)
	}
	if p.End != 0 || p.Size != 0 {
		t.Fatalf("cursor moved into unterminated tail: end=%d size=%d", p.End, p.Size)
	}

	prefix := claudeJSONL(t, claudeRecord("user", "first", "2026-12-01T10:00:00Z"))
	final := strings.TrimSuffix(claudeJSONL(t, claudeRecord("assistant", "second", "2026-12-01T10:00:01Z")), "\n")
	writeFile(t, path, prefix+final)
	at := int64(len(prefix))
	p, err = ReadChatPageAround(ctx, "claude", path, at)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Records) != 2 || p.Records[1].Offset != at || p.Records[1].Chat[0].Text != "second" {
		t.Fatalf("target EOF record lost: %+v", p.Records)
	}
	if p.End != at || p.Size != at {
		t.Fatalf("around end=%d size=%d, want newline boundary %d", p.End, p.Size, at)
	}
	// Ordinary live forward reads still stop at complete records.
	after, err := ReadChatPageAfter(ctx, "claude", path, at)
	if err != nil || len(after.Records) != 0 || after.End != at {
		t.Fatalf("live forward read consumed unfinished tail: %+v err=%v", after.Records, err)
	}
	// Once the writer terminates the tail and appends another line, the
	// cursor returned by the explicit jump stays valid.
	third := claudeJSONL(t, claudeRecord("user", "third", "2026-12-01T10:00:02Z"))
	appendFile(t, path, "\n"+third)
	next, err := ReadChatPageAfter(ctx, "claude", path, p.End)
	if err != nil {
		t.Fatalf("ReadChatPageAfter(around.End=%d): %v", p.End, err)
	}
	var texts []string
	for _, rec := range next.Records {
		for _, item := range rec.Chat {
			if item.Type == "message" {
				texts = append(texts, item.Text)
			}
		}
	}
	if len(texts) != 2 || texts[0] != "second" || texts[1] != "third" {
		t.Fatalf("continued chat page texts=%q", texts)
	}
	plain, err := ReadPageAfter(ctx, "claude", path, p.End, PageMessages)
	if err != nil || len(pageTexts(plain)) != 2 {
		t.Fatalf("ReadPageAfter(around.End=%d): texts=%q err=%v", p.End, pageTexts(plain), err)
	}

	codexPath := filepath.Join(t.TempDir(), "codex-tail.jsonl")
	codexLine := strings.TrimSuffix(claudeJSONL(t, map[string]any{
		"type": "response_item", "timestamp": "2026-12-01T10:00:00Z",
		"payload": map[string]any{
			"type": "message", "id": "cx-tail", "role": "assistant",
			"content": []any{map[string]any{"type": "output_text", "text": "codex tail"}},
		},
	}), "\n")
	writeFile(t, codexPath, codexLine)
	codexPage, err := ReadChatPageAround(ctx, "codex", codexPath, 0)
	if err != nil || len(codexPage.Records) != 1 || codexPage.Records[0].Chat[0].Text != "codex tail" || codexPage.End != 0 {
		t.Fatalf("codex unterminated EOF record: page=%+v err=%v", codexPage, err)
	}
}

func TestStage61ChatNavigationSearchFindsLongMessageTail(t *testing.T) {
	ctx := context.Background()

	longPrefix := strings.Repeat("a", 70000)
	claudePath := filepath.Join(t.TempDir(), "claude-long.jsonl")
	writeFile(t, claudePath, claudeJSONL(t, claudeRecord("assistant", longPrefix+" DEEP_CLAUDE_NEEDLE "+strings.Repeat("b", 300), "2026-12-01T10:00:00Z")))
	_, hits, err := ReadChatNavigation(ctx, "claude", claudePath, 0, false, "deep_claude_needle", "assistant")
	if err != nil || len(hits) != 1 || !strings.Contains(hits[0].Text, "DEEP_CLAUDE_NEEDLE") {
		t.Fatalf("claude long tail search: hits=%+v err=%v", hits, err)
	}
	if n := utf8.RuneCountInString(hits[0].Text); n > 162 {
		t.Fatalf("claude long search preview runes=%d, want <=162", n)
	}
	browsePath := filepath.Join(t.TempDir(), "claude-browse.jsonl")
	writeFile(t, browsePath, claudeJSONL(t, claudeRecord("assistant", longPrefix, "2026-12-01T10:00:00Z")))
	_, browseItems, err := ReadChatNavigation(ctx, "claude", browsePath, 0, false, "", "assistant")
	if err != nil || len(browseItems) != 1 || utf8.RuneCountInString(browseItems[0].Text) > 162 {
		t.Fatalf("claude browse preview: items=%d err=%v", len(browseItems), err)
	}

	blocks := []any{map[string]any{"type": "text", "text": longPrefix + " DEEP_BLOCK_NEEDLE"}}
	claudeBlocksPath := filepath.Join(t.TempDir(), "claude-block.jsonl")
	writeFile(t, claudeBlocksPath, claudeJSONL(t, claudeBlocks("assistant", "2026-12-01T10:00:00Z", blocks...)))
	_, blockHits, err := ReadChatNavigation(ctx, "claude", claudeBlocksPath, 0, false, "deep_block_needle", "assistant")
	if err != nil || len(blockHits) != 1 || !strings.Contains(blockHits[0].Text, "DEEP_BLOCK_NEEDLE") {
		t.Fatalf("claude long block search: hits=%+v err=%v", blockHits, err)
	}

	codexPath := filepath.Join(t.TempDir(), "codex-long.jsonl")
	writeFile(t, codexPath,
		claudeJSONL(t, map[string]any{
			"type": "response_item", "timestamp": "2026-12-01T10:00:00Z",
			"payload": map[string]any{
				"type": "message", "id": "cx-user", "role": "user", "cwd": "/work/cx",
				"content": []any{map[string]any{"type": "input_text", "text": strings.Repeat("u", 270000) + " DEEP_CODEX_USER_NEEDLE"}},
			},
		})+
			claudeJSONL(t, map[string]any{
				"type": "response_item", "timestamp": "2026-12-01T10:00:01Z",
				"payload": map[string]any{
					"type": "message", "id": "cx-assistant", "role": "assistant", "cwd": "/work/cx",
					"content": []any{map[string]any{"type": "output_text", "text": longPrefix + " DEEP_CODEX_NEEDLE"}},
				},
			}))
	_, codexHits, err := ReadChatNavigation(ctx, "codex", codexPath, 0, false, "deep_codex_needle", "assistant")
	if err != nil || len(codexHits) != 1 || !strings.Contains(codexHits[0].Text, "DEEP_CODEX_NEEDLE") {
		t.Fatalf("codex long assistant search: hits=%+v err=%v", codexHits, err)
	}
	_, codexUserHits, err := ReadChatNavigation(ctx, "codex", codexPath, 0, false, "deep_codex_user_needle", "user")
	if err != nil || len(codexUserHits) != 1 || !strings.Contains(codexUserHits[0].Text, "DEEP_CODEX_USER_NEEDLE") {
		t.Fatalf("codex long user search: hits=%+v err=%v", codexUserHits, err)
	}
}

func TestStage61ChatNavigationSearchCoversAllMessageKinds(t *testing.T) {
	ctx := context.Background()
	at := "2026-12-01T10:00:00Z"
	longPrefix := strings.Repeat("a", 70000)

	// Claude user string and block content beyond the 256 KiB display bound.
	claudeUserPath := filepath.Join(t.TempDir(), "claude-user-long.jsonl")
	writeFile(t, claudeUserPath, claudeJSONL(t, claudeRecord("user", strings.Repeat("u", 270000)+" DEEP_CLAUDE_USER_NEEDLE", at)))
	_, userHits, err := ReadChatNavigation(ctx, "claude", claudeUserPath, 0, false, "deep_claude_user_needle", "user")
	if err != nil || len(userHits) != 1 || !strings.Contains(userHits[0].Text, "DEEP_CLAUDE_USER_NEEDLE") {
		t.Fatalf("claude long user search: hits=%+v err=%v", userHits, err)
	}
	if utf8.RuneCountInString(userHits[0].Text) > 162 {
		t.Fatalf("claude long user preview too long: %d", utf8.RuneCountInString(userHits[0].Text))
	}

	claudeUserBlocksPath := filepath.Join(t.TempDir(), "claude-user-blocks.jsonl")
	writeFile(t, claudeUserBlocksPath, claudeJSONL(t, map[string]any{
		"type": "user", "uuid": "u-blocks", "timestamp": at, "cwd": "/work",
		"message": map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": longPrefix + " DEEP_CLAUDE_USER_BLOCK_NEEDLE"},
		}},
	}))
	_, blockUserHits, err := ReadChatNavigation(ctx, "claude", claudeUserBlocksPath, 0, false, "deep_claude_user_block_needle", "user")
	if err != nil || len(blockUserHits) != 1 || !strings.Contains(blockUserHits[0].Text, "DEEP_CLAUDE_USER_BLOCK_NEEDLE") {
		t.Fatalf("claude long user block search: hits=%+v err=%v", blockUserHits, err)
	}

	// Claude user with an image block still searches the full text.
	claudeImagePath := filepath.Join(t.TempDir(), "claude-image.jsonl")
	writeFile(t, claudeImagePath, claudeJSONL(t, map[string]any{
		"type": "user", "uuid": "u-image", "timestamp": at, "cwd": "/work",
		"message": map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": longPrefix + " DEEP_CLAUDE_IMAGE_NEEDLE"},
			map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "iVBORw0KGgo="}},
		}},
	}))
	_, imageHits, err := ReadChatNavigation(ctx, "claude", claudeImagePath, 0, false, "deep_claude_image_needle", "user")
	if err != nil || len(imageHits) != 1 || !strings.Contains(imageHits[0].Text, "DEEP_CLAUDE_IMAGE_NEEDLE") {
		t.Fatalf("claude long image message search: hits=%+v err=%v", imageHits, err)
	}

	// Claude attachment and peer records keep full searchable text.
	for _, tc := range []struct {
		name   string
		record map[string]any
		needle string
	}{
		{
			name: "attachment-string",
			record: map[string]any{
				"type": "attachment", "uuid": "att-1", "timestamp": at, "cwd": "/work",
				"attachment": map[string]any{
					"type": "queued_command", "commandMode": "prompt",
					"origin": map[string]any{"kind": "human"},
					"prompt": longPrefix + " DEEP_ATTACH_NEEDLE",
				},
			},
			needle: "DEEP_ATTACH_NEEDLE",
		},
		{
			name: "attachment-blocks",
			record: map[string]any{
				"type": "attachment", "uuid": "att-2", "timestamp": at, "cwd": "/work",
				"attachment": map[string]any{
					"type": "queued_command", "commandMode": "prompt",
					"origin": map[string]any{"kind": "human"},
					"prompt": []any{map[string]any{"type": "text", "text": longPrefix + " DEEP_ATTACH_BLOCK_NEEDLE"}},
				},
			},
			needle: "DEEP_ATTACH_BLOCK_NEEDLE",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tc.name+".jsonl")
			writeFile(t, path, claudeJSONL(t, tc.record))
			_, hits, err := ReadChatNavigation(ctx, "claude", path, 0, false, strings.ToLower(tc.needle), "user")
			if err != nil || len(hits) != 1 || !strings.Contains(hits[0].Text, tc.needle) {
				t.Fatalf("%s search: hits=%+v err=%v", tc.name, hits, err)
			}
		})
	}

	peerPath := filepath.Join(t.TempDir(), "claude-peer-long.jsonl")
	peerLine := personaUserLine(t, "peer-long", "s", "/work", at, "", longPrefix+" DEEP_PEER_NEEDLE", false)
	writeFile(t, peerPath, peerLine)
	_, peerHits, err := ReadChatNavigation(ctx, "claude", peerPath, 0, false, "deep_peer_needle", "user")
	if err != nil || len(peerHits) != 1 || !strings.Contains(peerHits[0].Text, "DEEP_PEER_NEEDLE") {
		t.Fatalf("claude long peer search: hits=%+v err=%v", peerHits, err)
	}

	// Codex message carrying an image block still searches its full text.
	codexImagePath := filepath.Join(t.TempDir(), "codex-image.jsonl")
	writeFile(t, codexImagePath, claudeJSONL(t, map[string]any{
		"type": "response_item", "timestamp": at,
		"payload": map[string]any{
			"type": "message", "id": "cx-image", "role": "assistant", "cwd": "/work/cx",
			"content": []any{
				map[string]any{"type": "output_text", "text": longPrefix + " DEEP_CODEX_IMAGE_NEEDLE"},
				map[string]any{"type": "input_image", "image_url": "data:image/png;base64,iVBORw0KGgo="},
			},
		},
	}))
	_, codexImageHits, err := ReadChatNavigation(ctx, "codex", codexImagePath, 0, false, "deep_codex_image_needle", "assistant")
	if err != nil || len(codexImageHits) != 1 || !strings.Contains(codexImageHits[0].Text, "DEEP_CODEX_IMAGE_NEEDLE") {
		t.Fatalf("codex long image message search: hits=%+v err=%v", codexImageHits, err)
	}
}

func TestStage61ChatNavigationLargePreviewStaysBounded(t *testing.T) {
	body := strings.Repeat("z", 3<<20) + " DEEP_MULTI_MIB_NEEDLE " + strings.Repeat("q", 1000)
	page := Page{Records: []PageRecord{{Offset: 0, Chat: []providers.ChatItem{{
		ID: "a1", Type: "message", Role: "assistant", Text: body,
	}}}}}
	hits := page.ChatNavigation("deep_multi_mib_needle", "assistant")
	if len(hits) != 1 || !strings.Contains(hits[0].Text, "DEEP_MULTI_MIB_NEEDLE") {
		t.Fatalf("large preview search: hits=%+v", hits)
	}
	if n := utf8.RuneCountInString(hits[0].Text); n > 162 {
		t.Fatalf("large preview runes=%d, want <=162", n)
	}
}

func TestStage61ClaudeCrossChunkPendingParity(t *testing.T) {
	at := "2026-12-01T10:00:00Z"
	attachment := `{"type":"attachment","uuid":"att","timestamp":"` + at + `","attachment":{"type":"queued_command","commandMode":"prompt","origin":{"kind":"human"},"source_uuid":"X","prompt":"Queued prompt"}}`
	root := `{"type":"system","uuid":"X"}`
	reply := `{"type":"assistant","uuid":"d","parentUuid":"X","message":{"content":"Reply X"}}`
	filler := strings.Repeat("x", 300<<10)
	toolChain := `{"type":"user","uuid":"T","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"ok"}]}}` + "\n" +
		`{"type":"assistant","uuid":"aT","parentUuid":"T","message":{"content":"Answer T"}}` + "\n"

	cases := []struct {
		name      string
		body      string
		wantReply string
	}{
		{
			name: "tools-empty",
			body: attachment + "\n" + root + "\n" +
				`{"type":"user","uuid":"pad","parentUuid":"nope","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t0","content":"` + filler + `"}]}}` + "\n" +
				reply + "\n",
			wantReply: "Reply X",
		},
		{
			name: "tools-populated",
			body: attachment + "\n" + root + "\n" +
				`{"type":"user","uuid":"pad","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t0","content":"` + filler + `"}]}}` + "\n" +
				toolChain + reply + "\n",
			wantReply: "Reply X",
		},
		{
			name: "nil-event-parent-marker",
			body: attachment + "\n" + root + "\n" +
				`{"type":"progress","parentUuid":null,"data":"x"}` + "\n" +
				toolChain + reply + "\n",
			wantReply: "",
		},
		{
			name: "nil-event-escaped-parent-marker",
			body: attachment + "\n" + root + "\n" +
				`{"type":"progress","uuid":"","data":"\"parentUuid\""}` + "\n" +
				toolChain + reply + "\n",
			wantReply: "",
		},
		{
			name: "nil-event-cross-chunk",
			body: attachment + "\n" + root + "\n" +
				`{"type":"progress","parentUuid":null,"data":"` + filler + `"}` + "\n" +
				toolChain + reply + "\n",
			wantReply: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetUserTurnsCacheForTest()
			t.Cleanup(resetUserTurnsCacheForTest)
			path := filepath.Join(t.TempDir(), "cross.jsonl")
			writeFile(t, path, tc.body)
			direct, directSize, err := readChatUserTurnsDirect(context.Background(), "claude", path)
			if err != nil {
				t.Fatal(err)
			}
			cached, cachedSize, err := ReadChatUserTurns(context.Background(), "claude", path)
			if err != nil {
				t.Fatal(err)
			}
			if cachedSize != directSize || !reflect.DeepEqual(cached, direct) {
				t.Fatalf("cross-chunk mismatch:\n cached=%+v size=%d\n direct=%+v size=%d", cached, cachedSize, direct, directSize)
			}
			if len(direct) != 1 || direct[0].Answer != tc.wantReply {
				t.Fatalf("pending answer = %+v, want %q", direct, tc.wantReply)
			}
		})
	}
}

func TestStage61ClaudeCrossChunkIncrementalParity(t *testing.T) {
	resetUserTurnsCacheForTest()
	t.Cleanup(resetUserTurnsCacheForTest)
	path := filepath.Join(t.TempDir(), "incremental.jsonl")
	at := "2026-12-01T10:00:00Z"
	attachment := `{"type":"attachment","uuid":"att","timestamp":"` + at + `","attachment":{"type":"queued_command","commandMode":"prompt","origin":{"kind":"human"},"source_uuid":"X","prompt":"Queued prompt"}}`
	root := `{"type":"system","uuid":"X"}`
	writeFile(t, path, attachment+"\n"+root+"\n")
	assertCachedMatchesDirect(t, "claude", path)

	appendUserTurnsLines(t, path,
		`{"type":"user","uuid":"pad","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t0","content":"`+strings.Repeat("y", 300<<10)+`"}]}}`,
		`{"type":"user","uuid":"T","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"ok"}]}}`,
		`{"type":"assistant","uuid":"aT","parentUuid":"T","message":{"content":"Answer T"}}`,
		`{"type":"assistant","uuid":"d","parentUuid":"X","message":{"content":"Reply X"}}`,
	)
	assertCachedMatchesDirect(t, "claude", path)
}

func TestStage61ClaudeLinkEventParsesType(t *testing.T) {
	line := []byte(`{"type":"progress","uuid":"p1","parentUuid":"a1"}` + "\n")
	ev, err := extractClaudeUserTurnsEvent(nil, 0, int64(len(line)), int64(len(line)), line, line, func(*[]byte) ([]byte, error) {
		return line, nil
	})
	if err != nil || ev == nil {
		t.Fatalf("extract link event: ev=%+v err=%v", ev, err)
	}
	if ev.typ != "progress" || ev.uuid != "p1" || ev.parent != "a1" || !ev.mayParent {
		t.Fatalf("link event fields: %+v", ev)
	}
	if ev.size != int64(len(line)) {
		t.Fatalf("link event size = %d, want %d", ev.size, len(line))
	}
}

func TestStage61ClaudeCacheDifferentialCombos(t *testing.T) {
	at := "2026-12-01T10:00:00Z"
	attachment := `{"type":"attachment","uuid":"att","timestamp":"` + at + `","attachment":{"type":"queued_command","commandMode":"prompt","origin":{"kind":"human"},"source_uuid":"X","prompt":"Queued prompt"}}`
	root := `{"type":"system","uuid":"X"}`
	reply := `{"type":"assistant","uuid":"d","parentUuid":"X","message":{"content":"Reply X"}}`
	nilParent := `{"type":"progress","parentUuid":null,"data":"x"}`
	nilEscaped := `{"type":"progress","uuid":"","data":"\"parentUuid\""}`
	toolResult := `{"type":"user","uuid":"T","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"ok"}]}}`
	assistantT := `{"type":"assistant","uuid":"aT","parentUuid":"T","message":{"content":"Answer T"}}`
	makeFiller := func(n int, parent bool) string {
		parentField := ""
		if parent {
			parentField = `"parentUuid":"F",`
		}
		return `{"type":"progress",` + parentField + `"uuid":"pad","data":"` + strings.Repeat("x", n) + `"}`
	}
	base := []string{attachment, root}
	tails := [][]string{
		{nilParent, toolResult, assistantT, reply},
		{nilEscaped, toolResult, assistantT, reply},
		{makeFiller(300<<10, false), nilParent, toolResult, assistantT, reply},
		{makeFiller(300<<10, true), nilParent, toolResult, assistantT, reply},
		{makeFiller(262144-len(attachment)-len(root)-100, false), nilParent, toolResult, assistantT, reply},
		{makeFiller(262144-len(attachment)-len(root)-100, true), nilParent, toolResult, assistantT, reply},
	}
	for ti, tail := range tails {
		for _, split := range []int{0, 1, 2, 3} {
			if split > len(tail) {
				continue
			}
			resetUserTurnsCacheForTest()
			path := filepath.Join(t.TempDir(), "probe.jsonl")
			part1 := strings.Join(append(append([]string{}, base...), tail[:split]...), "\n") + "\n"
			writeFile(t, path, part1)
			_, _, _ = ReadChatUserTurns(context.Background(), "claude", path)
			appendFile(t, path, strings.Join(tail[split:], "\n")+"\n")
			direct, directSize, err := readChatUserTurnsDirect(context.Background(), "claude", path)
			if err != nil {
				t.Fatal(err)
			}
			cached, cachedSize, err := ReadChatUserTurns(context.Background(), "claude", path)
			if err != nil {
				t.Fatal(err)
			}
			if cachedSize != directSize || !reflect.DeepEqual(cached, direct) {
				t.Fatalf("tail=%d split=%d mismatch:\n cached=%+v\n direct=%+v", ti, split, cached, direct)
			}
		}
	}
}

func TestStage61ClaudeChunkBoundarySweep(t *testing.T) {
	at := "2026-12-01T10:00:00Z"
	attachment := `{"type":"attachment","uuid":"att","timestamp":"` + at + `","attachment":{"type":"queued_command","commandMode":"prompt","origin":{"kind":"human"},"source_uuid":"X","prompt":"Queued prompt"}}`
	root := `{"type":"system","uuid":"X"}`
	reply := `{"type":"assistant","uuid":"d","parentUuid":"X","message":{"content":"Reply X"}}`
	toolResult := `{"type":"user","uuid":"T","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"ok"}]}}`
	assistantT := `{"type":"assistant","uuid":"aT","parentUuid":"T","message":{"content":"Answer T"}}`
	specials := []struct {
		name string
		line string
	}{
		{"nilparent", `{"type":"progress","parentUuid":null,"data":"x"}`},
		{"escaped", `{"type":"progress","uuid":"","data":"\"parentUuid\""}`},
		{"backslash", `{"type":"progress","uuid":"","data":"\"'}`},
		{"partial", `{"type":"progress","uuid":"","data":"\"parentX\""}`},
		{"quotebkslash", `{"type":"progress","uuid":"","data":"\"XXXXXXXXXXXXXXX\\rest"}`},
	}
	for _, sp := range specials {
		t.Run(sp.name, func(t *testing.T) {
			head := attachment + "\n" + root + "\n" + sp.line + "\n" + toolResult + "\n" + assistantT + "\n" + reply + "\n"
			// Sweep the chunk boundary across the special line and a little beyond.
			specialStart := int64(len(attachment) + 1 + len(root) + 1)
			for cut := specialStart - 2; cut <= specialStart+int64(len(sp.line))+80; cut++ {
				total := int64(pageChunk) + cut
				const prefix = `{"type":"progress","uuid":"pad","data":"`
				const suffix = `"}` + "\n"
				dataLen := total - int64(len(head)) - int64(len(prefix)) - int64(len(suffix))
				if dataLen < 1 {
					continue
				}
				filler := prefix + strings.Repeat("f", int(dataLen)) + suffix
				content := head + filler
				if int64(len(content)) != total {
					t.Fatalf("fixture len=%d want %d (cut=%d)", len(content), total, cut)
				}
				path := filepath.Join(t.TempDir(), "sweep.jsonl")
				writeFile(t, path, content)
				resetUserTurnsCacheForTest()
				direct, directSize, err := readChatUserTurnsDirect(context.Background(), "claude", path)
				if err != nil {
					t.Fatal(err)
				}
				cached, cachedSize, err := ReadChatUserTurns(context.Background(), "claude", path)
				if err != nil {
					t.Fatal(err)
				}
				if cachedSize != directSize || !reflect.DeepEqual(cached, direct) {
					rootStart := int64(len(attachment) + 1)
					t.Logf("cut=%d total=%d rootStart=%d rootLen=%d specialStart=%d", cut, total, rootStart, len(root), specialStart)
					t.Logf("root line=%q suffix=%q mayFull=%v maySuffix=%v", root, root[:max(0, cut-rootStart)], mayHaveChatParent([]byte(root)), mayHaveChatParent([]byte(root[:max(0, cut-rootStart)])))
					t.Fatalf("fresh cut=%d mismatch:\n cached=%+v\n direct=%+v", cut, cached, direct)
				}
				// Warm the cache with the head, then append the filler so the
				// boundary moves under the cached events.
				path2 := filepath.Join(t.TempDir(), "sweep-inc.jsonl")
				writeFile(t, path2, head)
				resetUserTurnsCacheForTest()
				if _, _, err := ReadChatUserTurns(context.Background(), "claude", path2); err != nil {
					t.Fatal(err)
				}
				appendFile(t, path2, filler)
				direct2, directSize2, err := readChatUserTurnsDirect(context.Background(), "claude", path2)
				if err != nil {
					t.Fatal(err)
				}
				cached2, cachedSize2, err := ReadChatUserTurns(context.Background(), "claude", path2)
				if err != nil {
					t.Fatal(err)
				}
				if cachedSize2 != directSize2 || !reflect.DeepEqual(cached2, direct2) {
					t.Fatalf("incremental cut=%d mismatch:\n cached=%+v\n direct=%+v", cut, cached2, direct2)
				}
			}
		})
	}
}

func TestStage61ClaudeSpanningEscapeSweep(t *testing.T) {
	at := "2026-12-01T10:00:00Z"
	attachment := `{"type":"attachment","uuid":"att","timestamp":"` + at + `","attachment":{"type":"queued_command","commandMode":"prompt","origin":{"kind":"human"},"source_uuid":"X","prompt":"Queued prompt"}}`
	reply := `{"type":"assistant","uuid":"d","parentUuid":"X","message":{"content":"Reply X"}}`
	toolResult := `{"type":"user","uuid":"T","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"ok"}]}}`
	assistantT := `{"type":"assistant","uuid":"aT","parentUuid":"T","message":{"content":"Answer T"}}`
	roots := []string{
		`{"type":"system","uuid":"X","data":"XXXXXXX\\z"}`,
		`{"type":"system","uuid":"X","data":"XX\"parentUuid\""}`,
		`{"type":"system","uuid":"X","data":"\"parentUuid\"XXXXXXXXXXXX"}`,
	}
	for ri, root := range roots {
		t.Run(fmt.Sprintf("root-%d", ri), func(t *testing.T) {
			head := attachment + "\n" + root + "\n" + toolResult + "\n" + assistantT + "\n" + reply + "\n"
			rootStart := int64(len(attachment) + 1)
			for cut := rootStart + 1; cut <= rootStart+int64(len(root)); cut++ {
				total := int64(pageChunk) + cut
				const prefix = `{"type":"progress","uuid":"pad","data":"`
				const suffix = `"}` + "\n"
				dataLen := total - int64(len(head)) - int64(len(prefix)) - int64(len(suffix))
				if dataLen < 1 {
					continue
				}
				content := head + prefix + strings.Repeat("f", int(dataLen)) + suffix
				if int64(len(content)) != total {
					t.Fatal("bad fixture length")
				}
				path := filepath.Join(t.TempDir(), "r.jsonl")
				writeFile(t, path, content)
				resetUserTurnsCacheForTest()
				direct, ds, err := readChatUserTurnsDirect(context.Background(), "claude", path)
				if err != nil {
					t.Fatal(err)
				}
				cached, cs, err := ReadChatUserTurns(context.Background(), "claude", path)
				if err != nil {
					t.Fatal(err)
				}
				if cs != ds || !reflect.DeepEqual(cached, direct) {
					t.Fatalf("root=%d cut=%d fresh mismatch:\n cached=%+v\n direct=%+v\n root=%q prefix=%q", ri, cut, cached, direct, root, root[:cut-rootStart])
				}
				path2 := filepath.Join(t.TempDir(), "r2.jsonl")
				writeFile(t, path2, head)
				resetUserTurnsCacheForTest()
				if _, _, err := ReadChatUserTurns(context.Background(), "claude", path2); err != nil {
					t.Fatal(err)
				}
				appendFile(t, path2, prefix+strings.Repeat("f", int(dataLen))+suffix)
				direct2, ds2, err := readChatUserTurnsDirect(context.Background(), "claude", path2)
				if err != nil {
					t.Fatal(err)
				}
				cached2, cs2, err := ReadChatUserTurns(context.Background(), "claude", path2)
				if err != nil {
					t.Fatal(err)
				}
				if cs2 != ds2 || !reflect.DeepEqual(cached2, direct2) {
					t.Fatalf("root=%d cut=%d inc mismatch:\n cached=%+v\n direct=%+v\n root=%q prefix=%q", ri, cut, cached2, direct2, root, root[:cut-rootStart])
				}
			}
		})
	}
}

func TestStage61ClaudeCacheRandomDifferential(t *testing.T) {
	at := "2026-12-01T10:00:00Z"
	pool := []string{
		`{"type":"attachment","uuid":"att","timestamp":"` + at + `","attachment":{"type":"queued_command","commandMode":"prompt","origin":{"kind":"human"},"source_uuid":"X","prompt":"Queued prompt"}}`,
		`{"type":"system","uuid":"X"}`,
		`{"type":"progress","parentUuid":null,"data":"x"}`,
		`{"type":"progress","uuid":"","data":"\"parentUuid\""}`,
		`{"type":"progress","uuid":"","data":"XXXXXXX\\z"}`,
		`{"type":"progress","uuid":"p1","data":"x"}`,
		`{"type":"progress","data":"x"}`,
		`{"type":"user","uuid":"T","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"ok"}]}}`,
		`{"type":"assistant","uuid":"aT","parentUuid":"T","message":{"content":"Answer T"}}`,
		`{"type":"assistant","uuid":"d","parentUuid":"X","message":{"content":"Reply X"}}`,
		`{"type":"assistant","uuid":"a2","message":{"content":"Unlinked answer"}}`,
		`{"type":"user","uuid":"u1","message":{"role":"user","content":"Prompt one"}}`,
		`{"type":"user","uuid":"u2","message":{"role":"user","content":"Prompt two"}}`,
	}
	makePad := func(n int, parent bool) string {
		pf := ""
		if parent {
			pf = `"parentUuid":"P",`
		}
		return `{"type":"progress",` + pf + `"uuid":"pad","data":"` + strings.Repeat("p", n) + `"}`
	}
	seed := uint64(1)
	next := func(n int) int {
		seed = seed*6364136223846793005 + 1442695040888963407
		return int((seed >> 33) % uint64(n))
	}
	for iter := 0; iter < 120; iter++ {
		var lines []string
		count := 4 + next(6)
		for i := 0; i < count; i++ {
			if next(5) == 0 {
				size := 100 + next(200<<10)
				lines = append(lines, makePad(size, next(2) == 0))
			} else {
				lines = append(lines, pool[next(len(pool))])
			}
		}
		body := strings.Join(lines, "\n") + "\n"
		if next(3) == 0 {
			// Add trailing filler near a chunk boundary to move cuts.
			body += makePad(262144-2000+next(4000), next(2) == 0) + "\n"
		}
		resetUserTurnsCacheForTest()
		path := filepath.Join(t.TempDir(), "rand.jsonl")
		writeFile(t, path, body)
		direct, ds, err := readChatUserTurnsDirect(context.Background(), "claude", path)
		if err != nil {
			t.Fatal(err)
		}
		cached, cs, err := ReadChatUserTurns(context.Background(), "claude", path)
		if err != nil {
			t.Fatal(err)
		}
		if cs != ds || !reflect.DeepEqual(cached, direct) {
			t.Fatalf("iter=%d fresh mismatch:\n lines=%q\n cached=%+v\n direct=%+v", iter, lines, cached, direct)
		}
		// Incremental: prewarm with half the lines, append the rest.
		resetUserTurnsCacheForTest()
		split := 1 + next(max(1, len(lines)-1))
		path2 := filepath.Join(t.TempDir(), "rand2.jsonl")
		head := strings.Join(lines[:split], "\n") + "\n"
		writeFile(t, path2, head)
		if _, _, err := ReadChatUserTurns(context.Background(), "claude", path2); err != nil {
			t.Fatal(err)
		}
		appendFile(t, path2, strings.Join(lines[split:], "\n")+"\n")
		direct2, ds2, err := readChatUserTurnsDirect(context.Background(), "claude", path2)
		if err != nil {
			t.Fatal(err)
		}
		cached2, cs2, err := ReadChatUserTurns(context.Background(), "claude", path2)
		if err != nil {
			t.Fatal(err)
		}
		if cs2 != ds2 || !reflect.DeepEqual(cached2, direct2) {
			t.Fatalf("iter=%d inc split=%d mismatch:\n lines=%q\n cached=%+v\n direct=%+v", iter, split, lines, cached2, direct2)
		}
	}
}
