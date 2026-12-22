package server

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

func TestQueueSteerSessionSwitch(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			f := newResumeOriginFixture(t, engine)
			m, s := f.old, f.server
			next := m.Transcript + ".other"
			if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: "other", Transcript: next}); err != nil {
				t.Fatal(err)
			}
			var q runQueue
			q.recordSteer(queueItem{ID: "old", Text: "same"}, engine, m.Transcript, statStamp(m.Transcript).size)
			q.recordSteer(queueItem{ID: "new", Text: "same"}, engine, "", 0)
			if err := q.save(m.ID); err != nil {
				t.Fatal(err)
			}
			records := userRecord("one", "same") + "\n"
			if engine == "codex" {
				records = queuePromptRecords("same", "one", time.Time{})
			}
			write(t, next, records)
			s.queue = newQueueHub(s)
			t.Cleanup(s.queue.untext)
			s.queue.seeSteers(m.ID, nil)
			if got := loadSavedQueue(t, m.ID).doc.Steers; got[0].Seen || got[0].Path != m.Transcript || !got[1].Seen {
				t.Fatalf("wrong session claimed a steer: %+v", got)
			}
			appendQueueTranscript(t, m.Transcript, records)
			s.queue.seeSteers(m.ID, nil)
			if !loadSavedQueue(t, m.ID).doc.Steers[0].Seen {
				t.Fatal("lost the late receipt from the original session")
			}
		})
	}
}

func TestQueueTranscriptRewrite(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		for _, change := range []string{"append", "rename", "truncate", "regrow"} {
			t.Run(engine+"/"+change, func(t *testing.T) {
				f := newResumeOriginFixture(t, engine)
				m, s := f.old, f.server
				path := m.Transcript
				if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: m.RootSessionID, Transcript: path}); err != nil {
					t.Fatal(err)
				}
				original := strings.Repeat(`{"old":1}`+"\n", 128)
				write(t, path, original)
				var q runQueue
				for _, it := range []queueItem{{ID: "image", Images: []string{"one.png"}}, {ID: "first", Text: "same"}, {ID: "second", Text: "same"}} {
					in := queueInputOf(m, it.Text, nil, it.Images...)
					q.submitted(time.Now(), q.submissionInput(it.ID, in))
					q.recordSteer(it, engine, path, in.Offset)
				}
				if err := q.save(m.ID); err != nil {
					t.Fatal(err)
				}
				records := `{"type":"user","uuid":"pic","message":{"role":"user","content":[{"type":"image"}]}}` + "\n" + userRecord("one", "same") + "\n"
				if engine == "codex" {
					records = `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"image"}]}}}` + "\n" +
						queueTurnRecord("task_started", "one") + queuePromptRecords("same", "one", time.Time{}) + queueTurnRecord("task_complete", "one")
				}
				switch change {
				case "append":
					appendQueueTranscript(t, path, records)
				case "rename":
					write(t, path+".new", original+records)
					if err := os.Rename(path+".new", path); err != nil {
						t.Fatal(err)
					}
				case "truncate":
					write(t, path, records)
				case "regrow":
					write(t, path, strings.ReplaceAll(original, "old", "new")+records)
				}
				s.queue = newQueueHub(s)
				t.Cleanup(s.queue.untext)
				s.queue.seeSteers(m.ID, nil)
				got := loadSavedQueue(t, m.ID).doc
				want := change == "append"
				if len(got.Steers) != 3 || got.Steers[0].Seen != want || got.Steers[1].Seen != want || got.Steers[2].Seen {
					t.Errorf("wrong steer ownership: %+v", steerViews(got.Steers))
				}
				if engine == "codex" && got.SubmittedInput.codexSubmitEnded() != want {
					t.Errorf("wrong Codex completion after %s", change)
				}
			})
		}
	}
}

func TestQueueDraftAfterTranscriptRewrite(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			m := newResumeOriginFixture(t, engine).old
			if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: m.RootSessionID, Transcript: m.Transcript}); err != nil {
				t.Fatal(err)
			}
			write(t, m.Transcript, `{"old":1}`+"\n")
			mark := pastedMarkOf(target{run: m.ID, engine: engine, manifest: m})
			var q runQueue
			if err := q.keepPasted(m.ID, queueItem{ID: "draft", Text: "same", Submit: true}, mark); err != nil {
				t.Fatal(err)
			}
			records := userRecord("other", "same") + "\n"
			if engine == "codex" {
				records = queueTurnRecord("task_started", "other") + queuePromptRecords("same", "other", time.Time{})
			}
			write(t, m.Transcript, `{"new":1}`+"\n"+records)
			reloaded := loadSavedQueue(t, m.ID)
			if err := reloaded.reconcileResumePaste(m.ID); err != nil {
				t.Fatal(err)
			}
			doc := loadSavedQueue(t, m.ID).doc
			if doc.PastedOut != nil || slices.Contains(doc.Sent, "draft") || len(doc.Items) != 1 || doc.Items[0].Text != "same" {
				t.Fatal("rewritten transcript acknowledged the draft")
			}
		})
	}
}

func TestQueueRewriteEdgeCases(t *testing.T) {
	const prefix = "{\"old\":1}\n"
	const changed = "{\"new\":1}\n"
	const text = "same"

	t.Run("same-tail", func(t *testing.T) {
		path := t.TempDir() + "/log"
		padding := strings.Repeat("{}\n", 4096)
		write(t, path, prefix+padding)
		in := queueInputAt("", path, text)
		write(t, path, changed+padding+queueTurnRecord("task_started", "one")+queuePromptRecords(text, "one", time.Time{})+queueTurnRecord("task_complete", "one"))
		if in.codexSubmitEnded() {
			t.Error("replacement with shared tail confirmed the old submit")
		}
	})

	t.Run("cursor-steer", func(t *testing.T) {
		path := t.TempDir() + "/log"
		write(t, path, prefix)
		var q runQueue
		q.recordSteer(queueItem{ID: "a", Text: text}, "codex", path, int64(len(prefix)))
		appendQueueTranscript(t, path, prefix)
		if err := scanSteers("codex", path, q.doc.Steers, []int{0}); err != nil {
			t.Fatal(err)
		}
		write(t, path, prefix+changed+queuePromptRecords(text, "one", time.Time{}))
		if err := scanSteers("codex", path, q.doc.Steers, []int{0}); err != nil {
			t.Fatal(err)
		}
		if q.doc.Steers[0].Seen {
			t.Error("replacement behind the read cursor confirmed the old steer")
		}
	})

	t.Run("cursor-codex-submit", func(t *testing.T) {
		path := t.TempDir() + "/log"
		write(t, path, prefix)
		in := queueInputAt("", path, text)
		appendQueueTranscript(t, path, prefix)
		if in.codexSubmitEnded() {
			t.Fatal("unexpected completion")
		}
		write(t, path, prefix+changed+queueTurnRecord("task_started", "one")+queuePromptRecords(text, "one", time.Time{})+queueTurnRecord("task_complete", "one"))
		if in.codexSubmitEnded() {
			t.Error("replacement behind the read cursor confirmed the old Codex submit")
		}
	})

	t.Run("cursor-claude-draft", func(t *testing.T) {
		path := t.TempDir() + "/log"
		write(t, path, prefix)
		st := statStamp(path)
		mark := pastedMark{Engine: "claude", Path: path, File: st.transcriptID(), Offset: st.size, Anchor: queueAnchorAt(path, st.size)}
		appendQueueTranscript(t, path, prefix)
		var q runQueue
		var seen, edited bool
		var err error
		mark, seen, edited, err = q.scanPasted(t.Context(), target{}, mark, text, nil)
		if err != nil || seen || edited {
			t.Fatalf("unexpected initial scan: seen=%t edited=%t err=%v", seen, edited, err)
		}
		write(t, path, prefix+changed+userRecord("one", text)+"\n")
		_, seen, edited, err = q.scanPasted(t.Context(), target{}, mark, text, nil)
		if err != nil || seen || edited {
			t.Errorf("replacement behind the read cursor acknowledged the draft: seen=%t edited=%t err=%v", seen, edited, err)
		}
	})

	for _, engine := range []string{"claude", "codex"} {
		t.Run("old-input-after-rewrite/"+engine, func(t *testing.T) {
			path := t.TempDir() + "/log"
			write(t, path, prefix)
			old := queueInputAt("", path, text)
			var q runQueue
			q.doc.inputs = []queueInput{*old}
			write(t, path, changed)
			mark := pastedMark{Engine: engine, Path: path, File: old.File, Offset: old.Offset}
			records := userRecord("one", text) + "\n"
			if engine == "codex" {
				records = queueTurnRecord("task_started", "one") + queuePromptRecords(text, "one", time.Time{})
			}
			appendQueueTranscript(t, path, records)
			if seen, edited, _, err := mark.scanPrompt(text, q.earlierInputs(target{}, mark)); err != nil || edited || !seen {
				t.Error("old submission stole fresh echo after rewrite")
			}
		})
	}

	t.Run("cut", func(t *testing.T) {
		path := t.TempDir() + "/log"
		write(t, path, prefix)
		in := queueInputAt("", path, text)
		var q runQueue
		q.recordSteer(queueItem{ID: "a", Text: text}, "codex", path, in.Offset)
		check := func() {
			if in.codexSubmitEnded() {
				t.Error("submit accepted after observed cut")
			}
			if err := scanSteers("codex", path, q.doc.Steers, []int{0}); err != nil {
				t.Fatal(err)
			}
			if q.doc.Steers[0].Seen {
				t.Error("steer accepted after observed cut")
			}
		}
		write(t, path, "")
		check()
		write(t, path, prefix+queueTurnRecord("task_started", "one")+queuePromptRecords(text, "one", time.Time{})+queueTurnRecord("task_complete", "one"))
		check()
	})

	t.Run("partial", func(t *testing.T) {
		path := t.TempDir() + "/log"
		write(t, path, prefix)
		in := queueInputAt("", path, text)
		old := queueTurnRecord("task_started", "one") + queuePromptRecords(text, "one", time.Time{})
		appendQueueTranscript(t, path, old)
		if in.codexSubmitEnded() {
			t.Fatal("unexpected end before completion")
		}
		write(t, path, prefix+strings.ReplaceAll(old, text, "else")+queueTurnRecord("task_complete", "one"))
		if in.codexSubmitEnded() {
			t.Error("stale match joined replacement turn end")
		}
	})

	t.Run("created", func(t *testing.T) {
		path := t.TempDir() + "/log"
		in := queueInputAt("", path, text)
		write(t, path, prefix)
		if in.codexSubmitEnded() {
			t.Fatal("unexpected completion")
		}
		write(t, path+".new", prefix+queueTurnRecord("task_started", "one")+queuePromptRecords(text, "one", time.Time{})+queueTurnRecord("task_complete", "one"))
		if err := os.Rename(path+".new", path); err != nil {
			t.Fatal(err)
		}
		if in.codexSubmitEnded() {
			t.Error("lazy submit accepted another inode")
		}
	})
}

func TestQueueObservationReadDelta(t *testing.T) {
	readBytes := func() int64 {
		t.Helper()
		raw, err := os.ReadFile("/proc/self/io")
		if errors.Is(err, os.ErrNotExist) {
			t.Skip("no /proc/self/io")
		}
		if err != nil {
			t.Fatal(err)
		}
		var n int64
		if _, err := fmt.Sscanf(string(raw), "rchar: %d", &n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	row := `{"type":"other","body":"` + strings.Repeat("x", 997) + `"}` + "\n"
	history := strings.Repeat(row, 8192)
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			path := t.TempDir() + "/log"
			write(t, path, row)
			in := queueInputAt("", path, "same")
			q := runQueue{}
			q.doc.inputs = []queueInput{*in}
			q.doc.SubmittedInput = in
			mark := pastedMark{Engine: engine, Path: path, File: in.File, Offset: in.Offset, Anchor: in.Anchor}
			for i := 0; i < steerKeep; i++ {
				q.recordSteer(queueItem{ID: fmt.Sprint(i), Text: "same", Submit: true}, engine, path, in.Offset)
			}
			poll := func() {
				t.Helper()
				var err error
				var seen, edited bool
				mark, seen, edited, err = q.scanPasted(t.Context(), target{}, mark, "draft", q.earlierInputs(target{}, mark))
				if seen || edited || err != nil {
					t.Fatal("draft", err)
				}
				if engine == "codex" && in.codexSubmitEnded() {
					t.Fatal("submit")
				}
				if err := scanSteers(engine, path, q.doc.Steers, []int{0, 1, 2, 3, 4}); err != nil {
					t.Fatal(err)
				}
			}
			appendQueueTranscript(t, path, history)
			poll()
			start := readBytes()
			for range 100 {
				poll()
			}
			idle := readBytes() - start
			start = readBytes()
			for range 100 {
				appendQueueTranscript(t, path, row)
				poll()
			}
			delta := readBytes() - start
			t.Logf("history=%d, row=%d, 100 idle polls=%d read bytes, 100 appends=%d read bytes (draft+5 steers+Codex completion where applicable)", len(history), len(row), idle, delta)
			if idle > 2048 || delta > 100*5300 {
				t.Errorf("history reread: idle=%d delta=%d", idle, delta)
			}
		})
	}
}
