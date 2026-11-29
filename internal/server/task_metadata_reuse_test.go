package server

import (
	"encoding/json"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

func metadataReuseServer(t *testing.T, workers int) (*Server, string) {
	t.Helper()
	run, _, _, _ := initialOpenFixture(t, workers, 16)
	s := &Server{}
	s.loadEvery.Store(int64(time.Hour))
	s.agents = newAgentHub(s)
	s.continues = newContinueEngine(s)
	s.trust = newTrustNotices()
	return s, run
}

func metadataReuseWrite(t *testing.T, id string, change func(*providers.TaskMeta)) {
	t.Helper()
	meta, err := providers.ReadTask(id)
	if err != nil {
		t.Fatal(err)
	}
	change(&meta)
	data, err := json.Marshal(struct {
		Version int `json:"version"`
		providers.TaskMeta
	}{Version: 2, TaskMeta: meta})
	if err != nil {
		t.Fatal(err)
	}
	path, err := providers.TaskFile(id, "meta.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".new", data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
}

func metadataReuseCompare(t *testing.T, e *agentRun) {
	t.Helper()
	snapshot := metadataReuseSnapshot(reflect.ValueOf(e.snap))
	now := time.Date(2026, 11, 14, 3, 0, 0, 0, time.UTC)
	metadata := e.loader.TaskMetadata()
	before := taskCards(e.snap)
	after := taskCardsWithMetadata(e.snap, metadata)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("complete task card projection differs: before=%+v after=%+v", before, after)
	}
	// Both projections consume the very same full snapshot, including all
	// histories and the existing 128-ended-member pruning result.
	oldView := buildTeam(e.manifest, "", e.snap, now, "")
	newView := buildTeamWithMetadata(e.manifest, "", e.snap, now, "", metadata)
	if !reflect.DeepEqual(oldView, newView) {
		t.Fatal("complete team projection changed")
	}
	oldSummary, newSummary := summarizeMembers(summarize(oldView)), summarizeMembers(summarize(newView))
	if !reflect.DeepEqual(oldSummary, newSummary) {
		t.Fatal("complete R5 member summary projection changed")
	}
	for _, member := range newSummary.Members {
		if member.Task == nil {
			continue
		}
		data, err := json.Marshal(member.Task)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}
		if fields["engine"] != nil || fields["profile"] != nil {
			t.Fatal("R5 summary regained deferred handoff fields")
		}
	}
	if !reflect.DeepEqual(snapshot, metadataReuseSnapshot(reflect.ValueOf(e.snap))) {
		t.Fatal("view construction mutated the complete snapshot")
	}
}

// Capture every exported field, including snapshot fields tagged json:"-";
// preserve nil/empty distinctions and avoid aliases to its slices and maps.
func metadataReuseSnapshot(v reflect.Value) any {
	if v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return nil
		}
		return metadataReuseSnapshot(v.Elem())
	}
	if v.Type() == reflect.TypeOf(time.Time{}) {
		return v.Interface()
	}
	switch v.Kind() {
	case reflect.Struct:
		out := map[string]any{}
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).PkgPath == "" {
				out[v.Type().Field(i).Name] = metadataReuseSnapshot(v.Field(i))
			}
		}
		return out
	case reflect.Slice, reflect.Array:
		if v.Kind() == reflect.Slice && v.IsNil() {
			return nil
		}
		out := make([]any, v.Len())
		for i := range out {
			out[i] = metadataReuseSnapshot(v.Index(i))
		}
		return out
	case reflect.Map:
		if v.IsNil() {
			return nil
		}
		out := map[string]any{}
		for _, key := range v.MapKeys() {
			out[key.String()] = metadataReuseSnapshot(v.MapIndex(key))
		}
		return out
	default:
		return v.Interface()
	}
}

func TestTeamMetadataReuseProjectionAndFreshness(t *testing.T) {
	for _, n := range []int{20, 300} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			s, run := metadataReuseServer(t, n)
			metadataReuseWrite(t, "t0001", func(meta *providers.TaskMeta) {
				// Keep all three rounds in this metadata-equivalence fixture via
				// real ancestry; history no longer takes priority over latest families.
				parent, level := "t0000", 2
				meta.TaskID, meta.Prev, meta.ParentTaskID, meta.Level = "family-t0000", "t0000", &parent, &level
			})
			metadataReuseWrite(t, "t0002", func(meta *providers.TaskMeta) {
				parent, level := "t0001", 3
				meta.TaskID, meta.Again, meta.ParentTaskID, meta.Level = "family-t0000", "t0000", &parent, &level
				meta.Attempts, meta.Status, meta.Error, meta.ReportError = 2, providers.TaskFailed, "fixture error", "fixture report error"
				meta.Report.Status, meta.Report.Blockers = "partial", []string{"fixture blocker"}
				meta.Coordination = &providers.TaskCoordination{Sequence: 2, Progress: &providers.TaskMessage{TaskFrame: providers.TaskFrame{Kind: "progress", Summary: "checking"}},
					Messages: []providers.TaskMessage{{ID: "t0002:r2:2", Seq: 2, Source: providers.TaskSource{Retry: 2}, TaskFrame: providers.TaskFrame{Kind: "question", Summary: "fixture question", Question: &providers.TaskQuestion{Text: "format?", Blocking: true}, Artifacts: []providers.TaskArtifact{{Path: "result.md", Label: "result"}}}}}}
			})
			if _, err := s.agents.team(run, ""); err != nil {
				t.Fatal(err)
			}
			e, err := s.agents.entry(run)
			if err != nil {
				t.Fatal(err)
			}
			metadataReuseCompare(t, e)
			oldMeta := e.loader.TaskMetadata()
			metadataReuseWrite(t, "t0002", func(meta *providers.TaskMeta) {
				meta.Status, meta.Error, meta.ReportError, meta.Report.Summary = providers.TaskDone, "", "", "new result"
				meta.Coordination.AckedThrough = 2
			})
			e.mu.Lock()
			e.loadedAt = time.Now().Add(-2 * time.Hour)
			e.mu.Unlock()
			view, err := s.agents.team(run, "")
			if err != nil {
				t.Fatal(err)
			}
			metadataReuseCompare(t, e)
			if oldMeta["t0002"].Status != providers.TaskFailed || oldMeta["t0002"].Report.Summary == "new result" {
				t.Fatal("later refresh mutated an earlier metadata value")
			}
			cards := taskCardsWithMetadata(e.snap, e.loader.TaskMetadata())
			card := cards["t0002"]
			// Ack confirms receipt of the question, not its answer. This latest
			// done/blocked round and its two ancestors stay outside the 128 budget.
			if card.State != providers.TaskDone || card.Report.Summary != "new result" || card.Unacked != 0 || len(view.Members) != min(n, 128+3) {
				t.Fatalf("qualifying refresh lost latest metadata or tombstone projection: state=%s report=%q unacked=%d members=%d", card.State, card.Report.Summary, card.Unacked, len(view.Members))
			}
			if card.Round != 3 || card.Rounds != 3 || card.Latest != "t0002" || !reflect.DeepEqual(cards["t0000"].Next, []string{"t0001"}) || !reflect.DeepEqual(cards["t0000"].Retries, []string{"t0002"}) {
				t.Fatal("family Prev/Again/Next/Retries/Round/Rounds/Latest changed")
			}
		})
	}
}

func TestTeamMetadataReuseFailedReadPreservesMember(t *testing.T) {
	s, run := metadataReuseServer(t, 20)
	if _, err := s.agents.team(run, ""); err != nil {
		t.Fatal(err)
	}
	e, _ := s.agents.entry(run)
	path, _ := providers.TaskFile("t0000", "meta.json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Repeat("!", int(info.Size()))), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.loadedAt, e.viewAt = time.Now().Add(-2*time.Hour), time.Time{}
	e.mu.Unlock()
	view, err := s.agents.team(run, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := e.loader.TaskMetadata()["t0000"]; ok {
		t.Fatal("failed metadata read substituted an earlier value")
	}
	if len(view.Warnings) == 0 || !strings.Contains(view.Warnings[0], "后台任务 t0000") {
		t.Fatal("failed locked read lost its warning")
	}
	for _, a := range view.Members {
		if a.ID == "task:t0000" {
			if a.Task != nil {
				t.Fatal("invalid metadata produced a stale card")
			}
			metadataReuseCompare(t, e)
			return
		}
	}
	t.Fatal("read failure hid the original member")
}

func TestTeamMetadataReuseSnapshotPairing(t *testing.T) {
	s, run := metadataReuseServer(t, 20)
	if _, err := s.agents.team(run, ""); err != nil {
		t.Fatal(err)
	}
	e, _ := s.agents.entry(run)
	old := e.loader.TaskMetadata()
	metadataReuseWrite(t, "t0000", func(meta *providers.TaskMeta) { meta.Attempts, meta.Status = 1, providers.TaskFailed })
	// A rebuild of this exact snapshot remains in its generation, even when
	// a retry was published on disk after the snapshot was installed.
	cards := taskCardsWithMetadata(e.snap, old)
	if cards["t0000"].State != providers.TaskDone {
		t.Fatal("view combined old events with newer metadata")
	}
	// Unpaired and manual snapshots retain the existing disk semantics.
	if taskCards(model.Snapshot{Agents: []model.Agent{{ID: "task:t0000"}}})["t0000"].State != providers.TaskFailed {
		t.Fatal("unpaired snapshot stopped reading current task state")
	}
	// A separate run/Loader has no metadata map from this run.
	m, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	m.ID = "foreign-run"
	var foreign providers.Loader
	foreign.Load(m)
	if len(foreign.TaskMetadata()) != 0 {
		t.Fatal("metadata escaped team ownership")
	}
}
