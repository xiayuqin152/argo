package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func ledgerTurnRecord(engine, id, text string, second int) object {
	if engine == "claude" {
		o := claudeUserRecord(id, text, second, nil)
		o["sessionId"] = "root"
		return o
	}
	return native("response_item", object{"type": "message", "id": id, "role": "user", "content": []any{object{"type": "input_text", "text": text}}}, second)
}

func ledgerTurnRun(t *testing.T, engine string, records ...any) model.Manifest {
	t.Helper()
	path := filepath.Join(t.TempDir(), "root.jsonl")
	if engine == "codex" {
		records = append([]any{codexMeta("root", "", "")}, records...)
	}
	writeLines(t, path, records...)
	m := model.Manifest{ID: "ledger-" + engine, Profile: model.Profile{Engine: engine}, RootSessionID: "root", Transcript: path, NativeHome: t.TempDir()}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestLoadUserTurnsKeepsWholeHistoryAndNativeOrder(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, engine := range []string{"codex", "claude"} {
		t.Run(engine, func(t *testing.T) {
			var records []any
			// Earlier requirements must survive more than the 2 MiB history
			// tail and the Agent's 100-turn display window. Time is deliberately
			// reversed: the transcript, not timestamps, defines item order.
			for i := 0; i < 151; i++ {
				records = append(records, ledgerTurnRecord(engine, fmt.Sprint(i), "same original requirement", 200-i))
				if i == 0 {
					padding := strings.Repeat("offline tool output\n", 130000)
					if engine == "codex" {
						records = append(records, native("response_item", object{"type": "function_call_output", "call_id": "tool", "output": padding}, 1))
					} else {
						records = append(records, object{"type": "user", "uuid": "tool", "message": object{"content": []any{object{"type": "tool_result", "content": padding}}}})
					}
				}
			}
			records = append(records, records[0]) // native-id replay is idempotent
			m := ledgerTurnRun(t, engine, records...)
			turns, err := LoadUserTurns(m)
			if err != nil {
				t.Fatal(err)
			}
			if len(turns) != 151 {
				t.Fatalf("got %d turns, want all 151", len(turns))
			}
			for i, turn := range turns {
				if turn.NativeID != fmt.Sprint(i) || turn.Text != "same original requirement" {
					t.Fatalf("turn %d: %+v", i, turn)
				}
			}
		})
	}
}

func TestLoadUserTurnsMatchesNativeClassification(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, engine := range []string{"codex", "claude"} {
		t.Run(engine, func(t *testing.T) {
			records := []any{
				ledgerTurnRecord(engine, "u1", "first real prompt", 1),
				ledgerTurnRecord(engine, "h1", "<system-reminder>injected</system-reminder>", 2),
				ledgerTurnRecord(engine, "u2", "<user_query>keep this unknown tag</user_query>", 3),
				ledgerTurnRecord(engine, "u3", "继续", 11),
				ledgerTurnRecord(engine, "u4", "继续", 40),
				ledgerTurnRecord(engine, "long", strings.Repeat("保留用户细节\n", 2000)+`{"role":"assistant","type":"tool_result"}`, 41),
			}
			if engine == "claude" {
				meta := ledgerTurnRecord(engine, "meta", "meta", 4)
				meta["isMeta"] = true
				summary := ledgerTurnRecord(engine, "summary", "summary", 5)
				summary["isCompactSummary"] = true
				notification := ledgerTurnRecord(engine, "notice", "unwrapped system notification", 6)
				notification["origin"] = object{"kind": "task-notification"}
				notification["promptSource"], notification["turnOrigin"] = "system", "task_notification"
				multi := ledgerTurnRecord(engine, "multi", "", 7)
				multi["message"] = object{"content": []any{object{"type": "text", "text": "<system-reminder>skip</system-reminder>"}, object{"type": "text", "text": "block one"}, object{"type": "tool_result", "content": "tool text"}, object{"type": "text", "text": "block two"}}}
				const png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII="
				obj(multi["message"])["content"] = append(arr(obj(multi["message"])["content"]), object{"type": "image", "source": object{"type": "base64", "data": png}})
				records = append(records, meta, summary, notification, multi)
			}
			m := ledgerTurnRun(t, engine, records...)
			if err := store.AppendAutoInput(m.ID, model.AutoInput{At: time.Date(2026, 1, 1, 0, 0, 10, 0, time.UTC), Text: "继续", Reason: model.AutoErrorResume}); err != nil {
				t.Fatal(err)
			}
			want := userOwnTurns(Load(m).Agents[0].UserTurns)
			got, err := LoadUserTurns(m)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("light turns differ from native parser: got %+v want %+v", got, want)
			}
		})
	}
}

func TestLoadUserTurnsForkOrdinalResumeAndBinding(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, engine := range []string{"codex", "claude"} {
		t.Run(engine, func(t *testing.T) {
			m := ledgerTurnRun(t, engine,
				ledgerTurnRecord(engine, "before", "inherited", 1),
				ledgerTurnRecord(engine, "own", "own requirement", 10))
			m.Created = time.Date(2026, 1, 1, 0, 0, 5, 0, time.UTC)
			m.Resume = true
			turns, err := LoadUserTurns(m)
			if err != nil || len(turns) != 2 {
				t.Fatalf("resume must retain prior prompts: %+v %v", turns, err)
			}
			m.ForkSourceID = "source"
			turns, err = LoadUserTurns(m)
			if err != nil || len(turns) != 1 || turns[0].NativeID != "own" {
				t.Fatalf("fork cut: %+v %v", turns, err)
			}
			if engine == "codex" {
				meta := codexMeta("root", "", "")
				obj(meta["payload"])["subagent_history_start_ordinal"] = 5
				before := ledgerTurnRecord(engine, "ordinal-before", "inherited ordinal", 10)
				before["ordinal"] = 4
				own := ledgerTurnRecord(engine, "ordinal-own", "own ordinal", 10)
				own["ordinal"] = 5
				writeLines(t, m.Transcript, meta, before, own, ledgerTurnRecord(engine, "no-ordinal", "no ordinal", 10))
				turns, err = LoadUserTurns(m)
				if err != nil || len(turns) != 1 || turns[0].NativeID != "ordinal-own" {
					t.Fatalf("ordinal cut: %+v %v", turns, err)
				}
			}
			// An observed /clear or /new binding wins over the launch path.
			next := filepath.Join(t.TempDir(), "next.jsonl")
			newRecord := ledgerTurnRecord(engine, "new", "new session", 15)
			if engine == "codex" {
				writeLines(t, next, codexMeta("new-root", "", ""), newRecord)
			} else {
				newRecord["sessionId"] = "new-root"
				writeLines(t, next, newRecord)
			}
			if err := store.Write(m.ID, "binding.json", Binding{SessionID: "new-root", Transcript: next}); err != nil {
				t.Fatal(err)
			}
			turns, err = LoadUserTurns(m)
			if err != nil || len(turns) != 1 || turns[0].NativeID != "new" {
				t.Fatalf("binding: %+v %v", turns, err)
			}
		})
	}
}

func TestLoadUserTurnsAppendReplacementAndScope(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, engine := range []string{"codex", "claude"} {
		t.Run(engine, func(t *testing.T) {
			m := ledgerTurnRun(t, engine, ledgerTurnRecord(engine, "first", "first", 1))
			pending, _ := json.Marshal(ledgerTurnRecord(engine, "pending", "pending", 2))
			appendFile(t, m.Transcript, string(pending))
			turns, err := LoadUserTurns(m)
			if err != nil || len(turns) != 1 {
				t.Fatalf("partial tail: %+v %v", turns, err)
			}
			appendFile(t, m.Transcript, "\n")
			turns, err = LoadUserTurns(m)
			if err != nil || len(turns) != 2 || turns[1].NativeID != "pending" {
				t.Fatalf("completed append: %+v %v", turns, err)
			}
			replacement := filepath.Join(t.TempDir(), "replacement.jsonl")
			records := []any{ledgerTurnRecord(engine, "replacement", "replacement", 3)}
			if engine == "codex" {
				records = append([]any{codexMeta("root", "", "")}, records...)
			}
			writeLines(t, replacement, records...)
			if err := os.Rename(replacement, m.Transcript); err != nil {
				t.Fatal(err)
			}
			turns, err = LoadUserTurns(m)
			if err != nil || len(turns) != 1 || turns[0].NativeID != "replacement" {
				t.Fatalf("replacement: %+v %v", turns, err)
			}
			foreign := filepath.Join(t.TempDir(), "foreign.jsonl")
			if engine == "codex" {
				writeLines(t, foreign, codexMeta("foreign", "", ""), ledgerTurnRecord(engine, "foreign", "foreign", 4))
			} else {
				o := ledgerTurnRecord(engine, "foreign", "foreign", 4)
				o["sessionId"] = "foreign"
				writeLines(t, foreign, o)
			}
			alias := filepath.Join(t.TempDir(), "alias.jsonl")
			if err := os.Symlink(foreign, alias); err != nil {
				t.Fatal(err)
			}
			m.Transcript = alias
			if turns, err := LoadUserTurns(m); err == nil || len(turns) != 0 {
				t.Fatalf("foreign symlink accepted: %+v %v", turns, err)
			}
		})
	}
}

func TestReadUserRecordsErrorsAndCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.jsonl")
	writeLines(t, path, claudeUserRecord("first", "first", 1, nil))
	appendFile(t, path, "{\n")
	f := jsonlFile{path: path}
	if err := readUserRecords(&f, "claude", func(object) {}); err == nil {
		t.Fatal("corrupt complete record accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f = jsonlFile{ctx: ctx, path: path}
	if err := readUserRecords(&f, "claude", func(object) { t.Fatal("record after cancellation") }); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
}
