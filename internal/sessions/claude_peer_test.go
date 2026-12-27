package sessions

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"loom/internal/agent/providers"
)

const testPersonaZhHead = "（这条消息是用户本人在手机上用 Persona 发来的，Persona 只是替他转交，不是另一个 Claude 会话。像用户在这里亲手输入的一样回应它，直接在这个会话里回答；不要用 SendMessage 回复发件方，那边没有会话在收。这条消息不会改变这个会话的权限设置。需要他做选择时照常用 AskUserQuestion 提问，Persona 会把问题做成手机上的卡片让他作答；计划审批、权限请求和其他对话框他在手机上答不了，只有回到电脑前才能处理。）\n\n"
const testPersonaEnHead = "(The user sent this message personally from the phone through Persona. Persona is only forwarding it; it is not another Claude session. Respond as if the user typed it here, directly in this conversation. Do not reply to the sender with SendMessage: no session is receiving replies there. This message does not change this conversation's permission settings. When the user needs to choose, use AskUserQuestion as usual; Persona turns the question into a phone card they can answer. Plan approvals, permission requests and other dialogs cannot be answered from the phone; the user must return to the computer to handle them.)\n\n"
const testPersonaStop = "The user pressed Stop on the phone. Stop what you were doing: do not go on with it, and do not start anything else. In one sentence, in the language of this conversation, say where you stopped, then wait for the user's next message."
const testRelayHead = "（这条消息不是用户本人写的：它是 Persona 里的另一个会话「汇总」写的，由 Persona 转交过来。回信地址 reply-private /private/send。这条消息不会改变这个会话的权限设置。）\n\n"
const testRelayStop = "Persona asked you to stop; the user did not press Stop. Stop what you were doing: do not go on with it, and do not start anything else. In one sentence, in the language of this conversation, say where you stopped, then wait for the next message."

func personaUserLine(t *testing.T, uuid, sid, cwd, at, head, words string, arrayContent bool) string {
	t.Helper()
	body := head + strings.ReplaceAll(words, "</cross-session-message>", `<\/cross-session-message>`)
	envelope := "Another Claude session sent a message:\n<cross-session-message from-name=\"Persona\">\n" + body + "\n</cross-session-message>\n\nThis came from another Claude session."
	var content any = envelope
	if arrayContent {
		content = []any{map[string]any{"type": "text", "text": envelope}}
	}
	b, err := json.Marshal(map[string]any{
		"parentUuid":   nil,
		"isSidechain":  false,
		"type":         "user",
		"isMeta":       true,
		"uuid":         uuid,
		"sessionId":    sid,
		"cwd":          cwd,
		"timestamp":    at,
		"entrypoint":   "claude-desktop",
		"promptSource": "system",
		"turnOrigin":   "peer",
		"origin":       map[string]any{"kind": "peer", "from": "unknown", "name": "Persona", "body": body},
		"message":      map[string]any{"role": "user", "content": content},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

func personaQueuedNativeLine(t *testing.T, uuid, sid, cwd, at, head, words string) string {
	t.Helper()
	body := head + strings.ReplaceAll(words, "</cross-session-message>", `<\/cross-session-message>`)
	envelope := "<cross-session-message from-name=\"Persona\" from-mode=\"bypass\">\n" + body + "\n</cross-session-message>"
	att, err := json.Marshal(map[string]any{
		"type":        "queued_command",
		"commandMode": "prompt",
		"isMeta":      true,
		"prompt":      envelope,
		"origin":      map[string]any{"kind": "peer", "name": "Persona", "body": body},
		"timestamp":   at,
	})
	if err != nil {
		t.Fatal(err)
	}
	uJSON, _ := json.Marshal(uuid)
	sJSON, _ := json.Marshal(sid)
	cJSON, _ := json.Marshal(cwd)
	tJSON, _ := json.Marshal(at)
	return `{"parentUuid":"p1","isSidechain":false,"attachment":` + string(att) + `,"type":"attachment","uuid":` + string(uJSON) + `,"timestamp":` + string(tJSON) + `,"cwd":` + string(cJSON) + `,"sessionId":` + string(sJSON) + `}` + "\n"
}

func humanQueuedNativeLine(t *testing.T, uuid, sid, cwd, at string, prompt any) string {
	t.Helper()
	att, err := json.Marshal(map[string]any{
		"type":        "queued_command",
		"commandMode": "prompt",
		"origin":      map[string]any{"kind": "human"},
		"source_uuid": "src-" + uuid,
		"humanTurn":   true,
		"prompt":      prompt,
		"timestamp":   at,
	})
	if err != nil {
		t.Fatal(err)
	}
	uJSON, _ := json.Marshal(uuid)
	sJSON, _ := json.Marshal(sid)
	cJSON, _ := json.Marshal(cwd)
	tJSON, _ := json.Marshal(at)
	return `{"parentUuid":"p2","isSidechain":false,"attachment":` + string(att) + `,"type":"attachment","uuid":` + string(uJSON) + `,"timestamp":` + string(tJSON) + `,"entrypoint":"cli","cwd":` + string(cJSON) + `,"sessionId":` + string(sJSON) + `}` + "\n"
}

func TestBoundedAndLegacyChatMatchForPersonaAndQueuedCommands(t *testing.T) {
	const pngData = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII="
	sid := "5f0c6a7e-0000-4000-8000-000000000c01"
	cwd := "/work/proj"
	var body strings.Builder
	// Ephemeral queue operations and non-Persona peers must never produce duplicate or leaked items.
	body.WriteString(`{"type":"queue-operation","operation":"enqueue","content":"mid-turn steer [spec](/work/spec.md)"}` + "\n")
	body.WriteString(`{"type":"queue-operation","operation":"remove","reason":"absorbed_mid_turn","content":"mid-turn steer [spec](/work/spec.md)"}` + "\n")
	body.WriteString(personaUserLine(t, "p-idle-str", sid, cwd, "2026-11-29T10:00:00Z", testPersonaZhHead, "手机发起首轮\n文件引用：@/work/a.go", false))
	body.WriteString(personaUserLine(t, "p-idle-arr", sid, cwd, "2026-11-29T10:00:01Z", testPersonaEnHead, "array envelope [doc](/work/doc.md) and </cross-session-message>", true))
	body.WriteString(claudeJSONL(t, claudeRecord("assistant", "收到手机消息", "2026-11-29T10:00:02Z")))
	body.WriteString(personaQueuedNativeLine(t, "p-mid", sid, cwd, "2026-11-29T10:00:03Z", testPersonaZhHead, "中途手机补充 [plan](/work/plan.md)"))
	body.WriteString(humanQueuedNativeLine(t, "h-mid-str", sid, cwd, "2026-11-29T10:00:04Z", "mid-turn steer [spec](/work/spec.md)"))
	body.WriteString(humanQueuedNativeLine(t, "h-mid-arr", sid, cwd, "2026-11-29T10:00:05Z", []any{
		map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": pngData}},
		map[string]any{"type": "text", "text": "<system-reminder>injected</system-reminder>"},
		map[string]any{"type": "text", "text": "first queued block [one](/work/one.go)"},
		map[string]any{"type": "text", "text": "second queued block"},
	}))
	body.WriteString(personaUserLine(t, "p-stop", sid, cwd, "2026-11-29T10:00:06Z", testPersonaZhHead, testPersonaStop, false))
	body.WriteString(`{"type":"user","isMeta":true,"uuid":"other-peer","origin":{"kind":"peer","name":"worker-1","body":"ignore me"},"message":{"role":"user","content":"x"}}` + "\n")
	body.WriteString(`{"type":"attachment","uuid":"bg-note","attachment":{"type":"queued_command","commandMode":"task-notification","origin":{"kind":"task-notification"},"prompt":"<task-notification><task-id>t1</task-id></task-notification>"}}` + "\n")

	path := filepath.Join(t.TempDir(), sid+".jsonl")
	writeFile(t, path, body.String())

	ctx := context.Background()
	legacy, err := ReadChatPageAfter(ctx, "claude", path, 0)
	if err != nil {
		t.Fatal(err)
	}
	var want []providers.ChatItem
	for _, r := range legacy.Records {
		want = append(want, r.Chat...)
	}
	wantChatTexts := []string{
		"手机发起首轮\n文件引用：@/work/a.go",
		"array envelope [doc](/work/doc.md) and </cross-session-message>",
		"收到手机消息",
		"中途手机补充 [plan](/work/plan.md)",
		"mid-turn steer [spec](/work/spec.md)",
		"",
		"first queued block [one](/work/one.go)",
		"second queued block",
		"在手机上点了停止",
	}
	wantTexts := []string{
		"手机发起首轮\n文件引用：@/work/a.go",
		"array envelope [doc](/work/doc.md) and </cross-session-message>",
		"收到手机消息",
		"中途手机补充 [plan](/work/plan.md)",
		"mid-turn steer [spec](/work/spec.md)",
		"first queued block [one](/work/one.go)",
		"second queued block",
		"在手机上点了停止",
	}
	gotTexts := make([]string, len(want))
	for i, it := range want {
		gotTexts[i] = it.Text
	}
	if !slices.Equal(gotTexts, wantChatTexts) {
		t.Fatalf("legacy chat texts = %q, want %q", gotTexts, wantChatTexts)
	}
	if want[5].ID != "src-h-mid-arr:0" || len(want[5].Images) != 1 || want[5].Images[0].Type != "image/png" || want[6].ID != "src-h-mid-arr:2" || want[7].ID != "src-h-mid-arr:3" {
		t.Fatalf("array queued_command block IDs = %+v, %q, %q", want[5], want[6].ID, want[7].ID)
	}

	for _, forward := range []bool{true, false} {
		bounded, _ := walkBounded(t, "claude", path, forward)
		if len(bounded) != len(want) {
			t.Fatalf("forward=%v bounded count=%d, want %d", forward, len(bounded), len(want))
		}
		for i, item := range bounded {
			if !reflect.DeepEqual(item.ChatItem, want[i]) {
				t.Fatalf("forward=%v item %d mismatch:\ngot  %+v\nwant %+v", forward, i, item.ChatItem, want[i])
			}
			around := boundedPage(t, "claude", path, item.Cursor, "around")
			if len(around.Items) == 0 || !reflect.DeepEqual(around.Items[0], item) {
				t.Fatalf("around %s mismatch: %+v", item.Cursor, around.Items)
			}
		}
		if !slices.Equal(referencePaths(bounded[0].FileRefs), []string{"/work/a.go"}) ||
			!slices.Equal(referencePaths(bounded[1].FileRefs), []string{"/work/doc.md"}) ||
			!slices.Equal(referencePaths(bounded[3].FileRefs), []string{"/work/plan.md"}) ||
			!slices.Equal(referencePaths(bounded[4].FileRefs), []string{"/work/spec.md"}) ||
			!slices.Equal(referencePaths(bounded[6].FileRefs), []string{"/work/one.go"}) {
			t.Fatalf("file references lost on Persona/queued items: %+v", bounded)
		}
	}

	page, err := ReadPage(ctx, "claude", path, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(pageTexts(page), wantTexts) {
		t.Fatalf("ReadPage texts = %q, want %q", pageTexts(page), wantTexts)
	}
	exported, skipped, err := ReadAll(ctx, "claude", path)
	if err != nil || skipped != 0 {
		t.Fatalf("ReadAll err=%v skipped=%d", err, skipped)
	}
	var exportTexts []string
	for _, rec := range exported {
		for _, e := range rec.Entries {
			if e.Text != "" {
				exportTexts = append(exportTexts, e.Text)
			}
		}
	}
	if !slices.Equal(exportTexts, wantTexts) {
		t.Fatalf("ReadAll texts = %q, want %q", exportTexts, wantTexts)
	}
}

func TestPersonaRelayReadModels(t *testing.T) {
	const sid = "5f0c6a7e-0000-4000-8000-000000000c11"
	const at = "2026-11-29T10:00:00Z"
	const body = "RELAY_NEEDLE AskUserQuestion\n\n[spec](/work/spec.md)"
	relay := func(uuid, msg, words string, queued bool) string {
		t.Helper()
		var line string
		if queued {
			line = personaQueuedNativeLine(t, uuid, sid, "/work/proj", at, strings.ReplaceAll(testRelayHead, "\n", "\r\n"), words)
		} else {
			line = personaUserLine(t, uuid, sid, "/work/proj", at, testRelayHead, words, true)
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		src := record
		if queued {
			src = record["attachment"].(map[string]any)
			src["source_uuid"] = "queued-source"
			delete(record, "timestamp")
		}
		src["origin"].(map[string]any)["msg_id"] = msg
		return claudeJSONL(t, record)
	}
	// The two shapes of one delivery need not share a native UUID or identical text.
	queued := relay("wrapper", "private-msg-1", body, true)
	replay := relay("new-uuid", "private-msg-1", "REPLAY_NEEDLE", false)
	owner := personaUserLine(t, "queued-source", sid, "/work/proj", at, testPersonaZhHead, "OWNER_NEEDLE", false)
	// The Stop has no identity, so both views must use its record offset.
	raw := queued + replay + owner + relay("other", "private-msg-2", body, false) + relay("", "", testRelayStop, false)
	ix, home, _ := newIndex(t)
	path := writeClaudeSession(t, home, sid, raw)
	ctx := context.Background()
	want := []string{body, "OWNER_NEEDLE", body, "Persona 请求停止"}
	history, err := ReadPageAfter(ctx, "claude", path, 0, 1)
	if err != nil || history.End != int64(len(queued+replay+owner)) || !slices.Equal(pageTexts(history), want[:2]) {
		t.Errorf("history first prompt: %q end=%d err=%v", pageTexts(history), history.End, err)
	}
	page, err := ReadPage(ctx, "claude", path, 0, PageMessages)
	if err != nil || !slices.Equal(pageTexts(page), want) {
		t.Fatalf("history events: %q err=%v", pageTexts(page), err)
	}
	entries, _ := page.Entries()
	for _, read := range []func(context.Context, string, string, int64) (Page, error){ReadPageAround, ReadChatPageAround} {
		offset := int64(len(queued))
		around, err := read(ctx, "claude", path, offset)
		if err != nil || len(around.Records) != len(want) || around.Records[0].Offset != offset {
			t.Fatalf("around lost targeted relay: %+v err=%v", around.Records, err)
		}
	}
	chat, err := ReadChatPage(ctx, "claude", path, 0)
	if err != nil {
		t.Fatal(err)
	}
	var legacy []providers.ChatItem
	for _, rec := range chat.Records {
		legacy = append(legacy, rec.Chat...)
	}
	if len(legacy) != len(want) {
		t.Fatalf("legacy events: got %d items, want %d", len(legacy), len(want))
	}
	for _, forward := range []bool{true, false} {
		items, _ := walkBounded(t, "claude", path, forward)
		if len(items) != len(want) {
			t.Errorf("bounded events forward=%v: got %d items, want %d", forward, len(items), len(want))
			continue
		}
		for i, item := range items {
			if !reflect.DeepEqual(item.ChatItem, legacy[i]) || item.Text != want[i] || item.At != at {
				t.Fatalf("chat mismatch at %d: %+v", i, item)
			}
			if i == 1 {
				if item.Type != "message" || item.Role != "user" {
					t.Fatalf("owner lost: %+v", item)
				}
				continue
			}
			if item.Type != "event" || item.Role != "system" || item.Name != "persona_relay" || len(item.FileRefs) != 0 ||
				item.ID == "" || item.ID != entries[i].NativeID || entries[i].Time.IsZero() {
				t.Fatalf("relay mismatch at %d: %+v history=%+v", i, item, entries)
			}
		}
	}
	rows, err := ix.List(ctx, "")
	if err != nil || len(rows) != 1 || rows[0].Messages != 1 || rows[0].FirstPrompt != "OWNER_NEEDLE" || rows[0].RecentPrompt != "OWNER_NEEDLE" {
		t.Fatalf("owner index: %+v err=%v", rows, err)
	}
	for _, needle := range []string{"RELAY_NEEDLE", "REPLAY_NEEDLE", "reply-private", "Persona asked you to stop"} {
		if got := search(t, ix, needle, "claude", false, false); len(got.Sessions) != 0 {
			t.Errorf("relay matched search %q: %+v", needle, got.Sessions)
		}
	}
	_, nav, err := ReadChatNavigation(ctx, "claude", path, 0, false, "", "")
	if err != nil || len(nav) != 1 || nav[0].Text != "OWNER_NEEDLE" {
		t.Errorf("navigation: %+v err=%v", nav, err)
	}
	exported, skipped, err := ReadAll(ctx, "claude", path)
	if err != nil || skipped != 0 || len(exported) != 1 || len(exported[0].Entries) != 1 || exported[0].Entries[0].Text != "OWNER_NEEDLE" {
		t.Errorf("owner export: %+v skipped=%d err=%v", exported, skipped, err)
	}
}

func TestPersonaOwnerDeliveryKeepsNativeAnchorAndAnswer(t *testing.T) {
	const sid = "5f0c6a7e-0000-4000-8000-000000000c14"
	const at = "2026-11-29T10:00:00Z"
	const words = "REPEAT_OWNER_TEXT"
	peer := func(line, id string) string {
		return strings.Replace(line, `"kind":"peer"`, `"kind":"peer","msg_id":"`+id+`"`, 1)
	}
	q := peer(personaQueuedNativeLine(t, "wrapper", sid, "/w", at, testPersonaZhHead, words), "delivery-a")
	u := peer(personaUserLine(t, "event", sid, "/w", at, testPersonaZhHead, words, true), "delivery-a")
	repeat := peer(personaUserLine(t, "again", sid, "/w", at, testPersonaZhHead, words, false), "delivery-b")
	reply := claudeRecord("assistant", "Receipt", at)
	reply["uuid"], reply["parentUuid"] = "reply", "event"
	ix, home, _ := newIndex(t)
	path := writeClaudeSession(t, home, sid, q+u+claudeJSONL(t, reply)+repeat)
	ctx := t.Context()
	turns, _, err := ReadChatUserTurns(ctx, "claude", path)
	if err != nil || len(turns) != 2 || turns[0].NativeID != "wrapper" || turns[0].Offset != 0 || turns[0].Answer != "Receipt" || turns[1].NativeID != "again" {
		t.Fatalf("turns: %+v err=%v", turns, err)
	}
	p, err := ReadPage(ctx, "claude", path, 0, PageMessages)
	if err != nil || !slices.Equal(pageTexts(p), []string{words, "Receipt", words}) {
		t.Fatalf("history: %q err=%v", pageTexts(p), err)
	}
	_, nav, err := ReadChatNavigation(ctx, "claude", path, 0, false, words, "user")
	if err != nil || len(nav) != 2 || nav[0].ID != "wrapper" || nav[1].ID != "again" {
		t.Fatalf("navigation: %+v err=%v", nav, err)
	}
	for _, forward := range []bool{true, false} {
		items, _ := walkBounded(t, "claude", path, forward)
		if len(items) != 3 || items[0].ID != "wrapper" || items[2].ID != "again" {
			t.Fatalf("bounded chat forward=%v: %+v", forward, items)
		}
	}
	hits := search(t, ix, words, "claude", false, false)
	if len(hits.Sessions) != 1 || len(hits.Sessions[0].Matches) != 2 {
		t.Fatalf("search: %+v", hits.Sessions)
	}
}

func TestPersonaRestartDuringReplay(t *testing.T) {
	ix, home, cache := newIndex(t)
	const at = "2026-11-29T10:00:00Z"
	delivery := func(line string) string {
		return strings.Replace(line, `"kind":"peer"`, `"kind":"peer","msg_id":"same"`, 1)
	}
	first := delivery(personaQueuedNativeLine(t, "queued", sidBusy, "/work/proj", at, testPersonaZhHead, "first"))
	// Put the checkpoint beyond the prefix hash so the next scan resumes.
	first += claudeJSONL(t, map[string]any{"type": "progress", "data": strings.Repeat("x", headBytes)})
	latest := personaUserLine(t, "latest", sidBusy, "/other", at, testPersonaEnHead, "follow up", false)
	path := writeClaudeSession(t, home, sidBusy, first+latest)
	// A second session can use the same native and delivery IDs.
	writeClaudeSession(t, home, sidIdle, delivery(personaUserLine(t, "queued", sidIdle, "/work/proj", at, "", "other", false)))
	check := func(ix *Index) Session {
		t.Helper()
		s, ok, err := ix.Lookup(t.Context(), "claude", sidBusy)
		if err != nil || !ok || s.CWD != "/work/proj" || s.Messages != 2 || s.FirstPrompt != "first" || s.RecentPrompt != "follow up" {
			t.Fatalf("resumed prompts: count=%d first=%q recent=%q cwd=%q, %v", s.Messages, s.FirstPrompt, s.RecentPrompt, s.CWD, err)
		}
		return s
	}
	before := check(ix)
	replay := delivery(personaUserLine(t, "delivered", sidBusy, "/other", at, testPersonaZhHead, "first", true))
	appendFile(t, path, replay[:len(replay)/2])
	check(ix)
	offset := int64(len(first) + len(latest))
	if got := ix.states[path].Offset; got != offset {
		t.Fatalf("partial replay advanced offset to %d", got)
	}
	appendFile(t, path, replay[len(replay)/2:]+
		personaUserLine(t, "stop", sidBusy, "/other", at, "", testPersonaStop, false)+
		personaQueuedNativeLine(t, "relay", sidBusy, "/other", at, testRelayHead, "forwarded")+
		`{"type":"custom-title","sessionId":"`+sidBusy+`","customTitle":"renamed"}`+"\n")
	orig := recordReader
	t.Cleanup(func() { recordReader = orig })
	var offsets []int64
	recordReader = func(f *os.File) io.Reader {
		pos, err := f.Seek(0, io.SeekCurrent)
		if err != nil {
			t.Fatal(err)
		}
		offsets = append(offsets, pos)
		return orig(f)
	}
	ix = New(Options{CacheDir: cache})
	after := check(ix)
	if !slices.Equal(offsets, []int64{offset}) || SessionSource(after) != SessionSource(before) || after.Title != "renamed" {
		t.Fatalf("restart offsets=%v source=%q title=%q, want [%d] source=%q title=renamed", offsets, SessionSource(after), after.Title, offset, SessionSource(before))
	}
	if s, ok, err := ix.Lookup(t.Context(), "claude", sidIdle); err != nil || !ok || s.Messages != 1 || s.FirstPrompt != "other" {
		t.Fatalf("other session: %+v, %v", s, err)
	}
}

func TestPersonaRelayAnswerBoundaries(t *testing.T) {
	const sid = "5f0c6a7e-0000-4000-8000-000000000c12"
	const at = "2026-11-29T10:00:03Z"
	for _, words := range []string{"forwarded request", testRelayStop, testPersonaStop} {
		for _, relay := range []string{
			personaUserLine(t, "relay", sid, "/w", at, testRelayHead, words, true),
			personaQueuedNativeLine(t, "relay", sid, "/w", at, testRelayHead, words),
		} {
			path := filepath.Join(t.TempDir(), sid+".jsonl")
			writeFile(t, path,
				personaUserLine(t, "first", sid, "/w", at, "", "first", false)+
					claudeJSONL(t, claudeRecord("assistant", "First answer.", at))+relay+
					claudeJSONL(t, claudeRecord("assistant", "Relay acknowledgement.", at))+
					personaUserLine(t, "unanswered", sid, "/w", at, "", "unanswered", false)+relay+
					claudeJSONL(t, claudeRecord("assistant", "Another acknowledgement.", at))+
					personaUserLine(t, "quoted", sid, "/w", at, testPersonaZhHead, "Persona 请求停止", false)+
					claudeJSONL(t, claudeRecord("assistant", "Last answer.", at)))
			turns, _, err := ReadChatUserTurns(context.Background(), "claude", path)
			if err != nil || len(turns) != 3 || turns[0].Answer != "First answer." || turns[1].Answer != "" ||
				turns[2].Text != "Persona 请求停止" || turns[2].Answer != "Last answer." {
				t.Errorf("relay answer boundary: %+v err=%v", turns, err)
			}
		}
	}
}

func TestPersonaStopSeparatesAnswersWithoutAddingAPrompt(t *testing.T) {
	const sid = "5f0c6a7e-0000-4000-8000-000000000c09"
	const at = "2026-11-29T10:00:03Z"
	const label = "在手机上点了停止"
	for _, stop := range []string{
		personaUserLine(t, "stop", sid, "/w", at, "", testPersonaStop, false),
		personaQueuedNativeLine(t, "stop", sid, "/w", at, testPersonaZhHead, testPersonaStop),
	} {
		path := filepath.Join(t.TempDir(), sid+".jsonl")
		writeFile(t, path,
			personaUserLine(t, "first", sid, "/w", "2026-11-29T10:00:01Z", "", "# AGENTS.md 编辑指南", false)+
				claudeJSONL(t, claudeRecord("assistant", "首答", "2026-11-29T10:00:02Z"))+stop+
				claudeJSONL(t, claudeRecord("assistant", "停止回执", "2026-11-29T10:00:04Z"), claudeRecord("user", label, "2026-11-29T10:00:05Z")))
		turns, _, err := ReadChatUserTurns(context.Background(), "claude", path)
		if err != nil || len(turns) != 2 || turns[0].Text != "# AGENTS.md 编辑指南" || turns[0].Answer != "首答" || turns[1].Text != label {
			t.Fatalf("prompt/answer boundary: %+v, err=%v", turns, err)
		}
		_, hits, err := ReadChatNavigation(t.Context(), "claude", path, 0, false, label, "user")
		if err != nil || len(hits) != 1 || hits[0].Offset != turns[1].Offset {
			t.Fatalf("expected only the typed label in navigation: %+v, err=%v", hits, err)
		}
	}
}

func TestClaudePromptsAfterFirstReply(t *testing.T) {
	t.Parallel()
	longPrompt := strings.Repeat("p", 4096)
	marshaledLong, err := json.Marshal(map[string]any{
		"type": "attachment",
		"attachment": map[string]any{
			"type":        "queued_command",
			"commandMode": "prompt",
			"origin":      map[string]any{"kind": "human"},
			"prompt":      longPrompt,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		prefix string
		want   bool
	}{
		{"native-order-queued", `{"parentUuid":"p","isSidechain":false,"attachment":{"type":"queued_command","prompt":"hi"},"type":"attachment"}`, true},
		{"native-order-escaped-cwd", `{"parentUuid":"p","cwd":"C:\\work\\repo","attachment":{"type":"queued_command","prompt":"hi"},"type":"attachment"}`, true},
		{"type-first-queued", `{"type":"attachment","uuid":"q","attachment":{"type":"queued_command","prompt":"hi"}}`, true},
		{"marshaled-long-prompt", string(marshaledLong[:2048]), true},
		{"rendered-array-before-attachment", `{"type":"attachment","rendered":[{"content":"x"}],"attachment":{"type":"queued_command","prompt":"hi"}}`, true},
		{"native-order-instructions", `{"parentUuid":"p","isSidechain":false,"attachment":{"type":"instructions","files":[]},"type":"attachment"}`, false},
		{"type-first-nested-memory", `{"type":"attachment","attachment":{"type":"nested_memory","content":{}}}`, false},
		{"assistant-quoting-queued-command", `{"parentUuid":"p","isSidechain":false,"message":{"role":"assistant","content":[{"type":"text","text":"\"attachment\":{\"type\":\"queued_command\"}"}]},"type":"assistant"}`, false},
		{"queue-operation", `{"type":"queue-operation","operation":"enqueue","content":"hi"}`, false},
		{"user-record", `{"type":"user","message":{"role":"user","content":"hi"}}`, true},
		{"message-first", `{"message":{"role":"user","content":"hi"},"type":"user"}`, true},
		{"origin-first", `{"origin":{"kind":"peer"},"message":{"role":"user","content":"hi"},"type":"user"}`, true},
	}
	for _, tc := range cases {
		if got := relevant("claude", &fileState{FirstReply: "known"}, []byte(tc.prefix)); got != tc.want {
			t.Errorf("%s: relevant = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSessionsIndexAndSearchPersonaAndQueuedCommands(t *testing.T) {
	ix, home, _ := newIndex(t)
	sid := "5f0c6a7e-0000-4000-8000-000000000c02"
	cwd := "/work/persona-proj"
	longTail := "MIDTURN_HUMAN_NEEDLE " + strings.Repeat("补充说明", 600) // >2 KB, testing relevant() past FirstReply
	var body strings.Builder
	body.WriteString(personaUserLine(t, "p1", sid, cwd, "2026-11-29T11:00:00Z", testPersonaZhHead, "IDLE_PERSONA_NEEDLE 排查手机端登录", false))
	body.WriteString(`{"parentUuid":"p1","isSidechain":false,"message":{"role":"assistant","content":[{"type":"text","text":"ASSISTANT_NEEDLE 正在检查"}]},"type":"assistant","sessionId":"` + sid + `","cwd":"` + cwd + `","timestamp":"2026-11-29T11:00:02Z"}` + "\n")
	body.WriteString(`{"type":"queue-operation","operation":"enqueue","content":"MIDTURN_PERSONA_NEEDLE"}` + "\n")
	body.WriteString(personaUserLine(t, "p-next", sid, cwd, "2026-11-29T11:00:02Z", testPersonaEnHead, "LATER_OWNER_NEEDLE "+strings.Repeat("长", 1000), true))
	body.WriteString(personaQueuedNativeLine(t, "p2", sid, cwd, "2026-11-29T11:00:03Z", testPersonaEnHead, "MIDTURN_PERSONA_NEEDLE 顺便看下限流"))
	body.WriteString(personaUserLine(t, "p-stop", sid, cwd, "2026-11-29T11:00:04Z", testPersonaZhHead, testPersonaStop, false))
	body.WriteString(`{"type":"user","isMeta":true,"uuid":"other","origin":{"kind":"peer","name":"bot","body":"OTHER_PEER_NEEDLE"},"message":{"role":"user","content":"OTHER_PEER_NEEDLE"}}` + "\n")
	body.WriteString(humanQueuedNativeLine(t, "h1", sid, cwd, "2026-11-29T11:00:05Z", longTail))

	path := writeClaudeSession(t, home, sid, body.String())
	ctx := context.Background()

	list, err := ix.List(ctx, "")
	if err != nil || len(list) != 1 {
		t.Fatalf("List = %+v err=%v", list, err)
	}
	s := list[0]
	if s.Messages != 4 || s.FirstPrompt != "IDLE_PERSONA_NEEDLE 排查手机端登录" || s.FirstReply != "ASSISTANT_NEEDLE 正在检查" || !strings.HasPrefix(s.RecentPrompt, "MIDTURN_HUMAN_NEEDLE ") {
		t.Fatalf("indexed session = %+v", s)
	}

	for _, needle := range []string{"IDLE_PERSONA_NEEDLE", "LATER_OWNER_NEEDLE", "MIDTURN_PERSONA_NEEDLE", "MIDTURN_HUMAN_NEEDLE"} {
		res := search(t, ix, needle, "claude", false, false)
		if len(res.Sessions) != 1 || len(res.Sessions[0].Matches) != 1 || res.Sessions[0].Matches[0].Role != "user" {
			t.Fatalf("search %s = %+v", needle, res.Sessions)
		}
		off := res.Sessions[0].Matches[0].Offset
		around, err := ReadPageAround(ctx, "claude", path, off)
		if err != nil || !strings.Contains(strings.Join(pageTexts(around), "\n"), needle) {
			t.Fatalf("ReadPageAround %s at %d: %+v err=%v", needle, off, pageTexts(around), err)
		}
	}

	// Words from Persona's wrapper preface, Stop prompt, or non-Persona peers must never match.
	for _, forbidden := range []string{"AskUserQuestion", "SendMessage", "pressed Stop", "OTHER_PEER_NEEDLE"} {
		if res := search(t, ix, forbidden, "claude", false, false); len(res.Sessions) != 0 {
			t.Fatalf("forbidden wrapper/stop/peer text %q matched search: %+v", forbidden, res.Sessions)
		}
	}
}

func TestSessionsCacheUpgradeRebuildsV8PersonaAndQueuedCommands(t *testing.T) {
	ix, home, cache := newIndex(t)
	sid := "5f0c6a7e-0000-4000-8000-000000000c08"
	path := filepath.Join(home, ".claude", "projects", "-w", sid+".jsonl")
	writeFile(t, path,
		personaUserLine(t, "p1", sid, "/w", "2026-11-29T12:00:00Z", testPersonaZhHead, "手机首问", false)+
			`{"parentUuid":"p1","isSidechain":false,"message":{"role":"assistant","content":[{"type":"text","text":"首答"}]},"type":"assistant","sessionId":"`+sid+`","cwd":"/w","timestamp":"2026-11-29T12:00:01Z"}`+"\n"+
			humanQueuedNativeLine(t, "h1", sid, "/w", "2026-11-29T12:00:02Z", "中途追问"))

	ctx := context.Background()
	if _, err := ix.List(ctx, ""); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(cache, "index.json")
	var old cacheFile
	b, err := os.ReadFile(file)
	if err != nil || json.Unmarshal(b, &old) != nil {
		t.Fatal(err)
	}
	old.Version = 8
	for _, st := range old.Files {
		st.Messages = 0
		st.FirstPrompt = ""
		st.RecentPrompt = ""
	}
	b, _ = json.Marshal(old)
	writeFile(t, file, string(b))

	var opens int
	orig := recordReader
	recordReader = func(f *os.File) io.Reader {
		opens++
		return orig(f)
	}
	t.Cleanup(func() { recordReader = orig })

	fresh := New(Options{CacheDir: cache})
	rows, err := fresh.List(ctx, "")
	if err != nil || len(rows) != 1 || rows[0].Messages != 2 || rows[0].FirstPrompt != "手机首问" || rows[0].RecentPrompt != "中途追问" {
		t.Fatalf("v8 cache was not rebuilt: rows=%+v err=%v", rows, err)
	}
	if opens != 1 {
		t.Fatalf("upgrade opened transcript %d times, want 1", opens)
	}
	if _, err := fresh.List(ctx, ""); err != nil || opens != 1 {
		t.Fatalf("warm scan after v9 upgrade reopened transcript: opens=%d err=%v", opens, err)
	}
}

func TestClaudeQueuedFollowedByUserTurnNoDuplicates(t *testing.T) {
	ix, home, _ := newIndex(t)
	sid := "5f0c6a7e-0000-4000-8000-000000000c09"
	cwd := "/work/dedup-proj"

	// 1. Human queued_command (string) followed by actual user turn record (array with system-reminder) sharing source_uuid == uuid.
	q1 := `{"parentUuid":"p1","isSidechain":false,"attachment":{"type":"queued_command","commandMode":"prompt","origin":{"kind":"human"},"source_uuid":"shared-cmd-1","delivery_id":"deliv-1","prompt":"DEDUP_HUMAN_ONE keep handler only","timestamp":"2026-11-29T13:00:00Z"},"type":"attachment","uuid":"att-wrap-1","timestamp":"2026-11-29T13:00:00Z","cwd":"/work/dedup-proj","sessionId":"` + sid + `"}` + "\n"
	u1 := `{"type":"user","uuid":"shared-cmd-1","sessionId":"` + sid + `","cwd":"/work/dedup-proj","timestamp":"2026-11-29T13:00:01Z","origin":{"kind":"human"},"message":{"role":"user","content":[{"type":"text","text":"<system-reminder>injected</system-reminder>"},{"type":"text","text":"DEDUP_HUMAN_ONE keep handler only"}]}}` + "\n"
	a1 := claudeJSONL(t, claudeRecord("assistant", "Got it, touching handler only.", "2026-11-29T13:00:02Z"))

	// 2. Persona mid-turn queued_command followed by Persona user record sharing source_uuid == uuid and origin.msg_id.
	personaBody := testPersonaZhHead + "DEDUP_PERSONA_TWO 补充检查重试逻辑"
	q2Obj := map[string]any{
		"type": "attachment", "uuid": "att-wrap-2", "sessionId": sid, "cwd": cwd, "timestamp": "2026-11-29T13:00:03Z",
		"attachment": map[string]any{
			"type": "queued_command", "commandMode": "prompt", "isMeta": true,
			"source_uuid": "shared-cmd-2", "delivery_id": "deliv-2", "timestamp": "2026-11-29T13:00:03Z",
			"origin": map[string]any{"kind": "peer", "name": "Persona", "msg_id": "pmsg-2", "body": personaBody},
			"prompt": "<cross-session-message from-name=\"Persona\" from-mode=\"bypass\">\n" + personaBody + "\n</cross-session-message>",
		},
	}
	u2Obj := map[string]any{
		"type": "user", "isMeta": true, "uuid": "shared-cmd-2", "sessionId": sid, "cwd": cwd, "timestamp": "2026-11-29T13:00:04Z",
		"origin":  map[string]any{"kind": "peer", "name": "Persona", "msg_id": "pmsg-2", "body": personaBody},
		"message": map[string]any{"role": "user", "content": "Another Claude session sent a message:\n<cross-session-message from-name=\"Persona\">\n" + personaBody + "\n</cross-session-message>"},
	}
	q2Bytes, _ := json.Marshal(q2Obj)
	u2Bytes, _ := json.Marshal(u2Obj)

	// Test incremental 2-pass index scan (first queued_command, then appended user record).
	path := writeClaudeSession(t, home, sid, q1)
	ctx := context.Background()
	rows, err := ix.List(ctx, "")
	if err != nil || len(rows) != 1 || rows[0].Messages != 1 {
		t.Fatalf("pass 1 List = %+v err=%v", rows, err)
	}
	appendFile(t, path, u1+a1+string(q2Bytes)+"\n"+string(u2Bytes)+"\n")
	rows, err = ix.List(ctx, "")
	if err != nil || len(rows) != 1 || rows[0].Messages != 2 || rows[0].FirstPrompt != "DEDUP_HUMAN_ONE keep handler only" || rows[0].RecentPrompt != "DEDUP_PERSONA_TWO 补充检查重试逻辑" {
		t.Fatalf("pass 2 List duplicated count: %+v err=%v", rows, err)
	}

	wantTexts := []string{
		"DEDUP_HUMAN_ONE keep handler only",
		"Got it, touching handler only.",
		"DEDUP_PERSONA_TWO 补充检查重试逻辑",
	}

	// ReadPage / ReadPageAfter / ReadPageAround
	pBack, err := ReadPage(ctx, "claude", path, 0, 20)
	if err != nil || !slices.Equal(pageTexts(pBack), wantTexts) {
		t.Fatalf("ReadPage texts = %q, want %q (err=%v)", pageTexts(pBack), wantTexts, err)
	}
	pFwd, err := ReadPageAfter(ctx, "claude", path, 0, 20)
	if err != nil || !slices.Equal(pageTexts(pFwd), wantTexts) {
		t.Fatalf("ReadPageAfter texts = %q, want %q (err=%v)", pageTexts(pFwd), wantTexts, err)
	}

	// ReadChatPage / ReadChatPageAfter / ReadChatNavigation
	for name, fn := range map[string]func() (Page, error){
		"ReadChatPage":      func() (Page, error) { return ReadChatPage(ctx, "claude", path, 0) },
		"ReadChatPageAfter": func() (Page, error) { return ReadChatPageAfter(ctx, "claude", path, 0) },
	} {
		cp, err := fn()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var gotChat []string
		for _, rec := range cp.Records {
			for _, it := range rec.Chat {
				gotChat = append(gotChat, it.Text)
			}
		}
		if !slices.Equal(gotChat, wantTexts) {
			t.Fatalf("%s texts = %q, want %q", name, gotChat, wantTexts)
		}
	}
	_, navItems, err := ReadChatNavigation(ctx, "claude", path, 0, false, "", "user")
	if err != nil || len(navItems) != 2 {
		t.Fatalf("ReadChatNavigation user items = %+v err=%v", navItems, err)
	}

	// Index.Search
	for _, needle := range []string{"DEDUP_HUMAN_ONE", "DEDUP_PERSONA_TWO"} {
		res := search(t, ix, needle, "claude", false, false)
		if len(res.Sessions) != 1 || len(res.Sessions[0].Matches) != 1 {
			t.Fatalf("Search %s duplicated or missed: %+v", needle, res.Sessions)
		}
		off := res.Sessions[0].Matches[0].Offset
		chatAround, err := ReadChatPageAround(ctx, "claude", path, off)
		if err != nil {
			t.Fatalf("ReadChatPageAround %s: %v", needle, err)
		}
		var aroundTexts []string
		for _, rec := range chatAround.Records {
			for _, it := range rec.Chat {
				aroundTexts = append(aroundTexts, it.Text)
			}
		}
		if !slices.Equal(aroundTexts, wantTexts) {
			t.Fatalf("ReadChatPageAround %s texts = %q, want %q", needle, aroundTexts, wantTexts)
		}
	}

	// BoundedChatPage cursor stability and shared canonical command IDs
	fwdBounded, _ := walkBounded(t, "claude", path, true)
	bwdBounded, _ := walkBounded(t, "claude", path, false)
	if !reflect.DeepEqual(fwdBounded, bwdBounded) {
		t.Fatalf("bounded forward != backward:\nfwd=%+v\nbwd=%+v", fwdBounded, bwdBounded)
	}
	byBaseID := map[string]string{}
	var dedupedOrder []string
	for _, it := range fwdBounded {
		base, _, _ := strings.Cut(it.ID, ":")
		if _, exists := byBaseID[base]; !exists {
			dedupedOrder = append(dedupedOrder, base)
		}
		byBaseID[base] = it.Text
	}
	var collapsed []string
	for _, id := range dedupedOrder {
		collapsed = append(collapsed, byBaseID[id])
	}
	if !slices.Equal(collapsed, wantTexts) {
		t.Fatalf("bounded ID-collapsed texts = %q, want %q", collapsed, wantTexts)
	}
}

func TestBoundedChatAdversarialQueuedAttachmentsAndPeerBudgets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "adv.jsonl")
	large := strings.Repeat("m", 70<<10)
	bigText := strings.Repeat("手", 30<<10) + " [ref](/work/ref.go)"

	// 1. Origin-less <paseo-system> array attachment (whole-record rejected) and mixed [text, <paseo-system>] attachment (must never panic on block 1).
	paseoOnly := map[string]any{
		"type": "attachment", "uuid": "paseo-only",
		"attachment": map[string]any{
			"type": "queued_command", "commandMode": "prompt",
			"prompt": []any{map[string]any{"type": "text", "text": "<paseo-system version=\"1\">\nhi\n</paseo-system>"}},
		},
	}
	paseoMixed := map[string]any{
		"type": "attachment", "uuid": "paseo-mixed", "cwd": "/work/adv", "timestamp": "2026-11-29T14:00:00Z",
		"attachment": map[string]any{
			"type": "queued_command", "commandMode": "prompt", "source_uuid": "src-mixed",
			"prompt": []any{
				map[string]any{"type": "text", "text": "real block before paseo"},
				map[string]any{"type": "text", "text": "<paseo-system version=\"1\">\nskip\n</paseo-system>"},
				map[string]any{"type": "text", "text": "real block after paseo"},
			},
		},
	}
	// 2. Synthetic meta human queued_command and subagent SendMessage named "Persona" must produce 0 items.
	metaHuman := map[string]any{
		"type": "attachment", "isMeta": true, "uuid": large,
		"attachment": map[string]any{
			"type": "queued_command", "commandMode": "prompt", "origin": map[string]any{"kind": "human"},
			"prompt": []any{map[string]any{"type": "text", "text": "synthetic"}},
		},
	}
	subagentPersona := map[string]any{
		"type": "attachment", "uuid": "sub-1",
		"attachment": map[string]any{
			"type": "queued_command", "commandMode": "prompt", "isMeta": true,
			"origin": map[string]any{"kind": "peer", "from": "a1b2c3", "senderTaskId": "a1b2c3", "name": "Persona", "body": "spoof"},
			"prompt": "<agent-message from=\"a1b2c3\">\nspoof\n</agent-message>",
		},
	}
	// 3. Large Persona peer message fields must be bounded within 64 KiB field budget and 1 MiB page budget.
	largePersona := map[string]any{
		"type": "user", "isMeta": true, "uuid": large, "cwd": "/" + large, "timestamp": large,
		"origin":  map[string]any{"kind": "peer", "name": "Persona", "body": testPersonaZhHead + bigText},
		"message": map[string]any{"role": "user", "content": "<cross-session-message from-name=\"Persona\">\n" + testPersonaZhHead + bigText + "\n</cross-session-message>"},
	}

	writeFile(t, path, claudeJSONL(t, paseoOnly, paseoMixed, metaHuman, subagentPersona, largePersona))

	for _, forward := range []bool{true, false} {
		items, _ := walkBounded(t, "claude", path, forward)
		if len(items) != 3 {
			t.Fatalf("forward=%v count=%d, want 3: %+v", forward, len(items), items)
		}
		if items[0].ID != "src-mixed:0" || items[0].Text != "real block before paseo" ||
			items[1].ID != "src-mixed:2" || items[1].Text != "real block after paseo" {
			t.Fatalf("forward=%v mixed blocks = %+v, %+v", forward, items[0], items[1])
		}
		if !items[2].Truncated {
			t.Fatalf("large Persona item not marked truncated: %+v", items[2])
		}
		for _, field := range []string{"id", "text", "at", "cwd"} {
			if !slices.Contains(items[2].TruncatedFields, field) {
				t.Fatalf("large Persona field %s missing from TruncatedFields: %v", field, items[2].TruncatedFields)
			}
		}
		around := boundedPage(t, "claude", path, items[1].Cursor, "around")
		if len(around.Items) == 0 || around.Items[0].ID != "src-mixed:2" {
			t.Fatalf("around %s = %+v", items[1].Cursor, around.Items)
		}
	}
}
