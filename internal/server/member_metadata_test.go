package server

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

func memberMetadataRead(t *testing.T, s *Server, run, id string) memberDetail {
	t.Helper()
	v, ok, err := s.agents.member(context.Background(), run, "task:"+id)
	if err != nil || !ok {
		t.Fatalf("member %s: found=%t err=%v", id, ok, err)
	}
	return v
}

func memberMetadataExpire(t *testing.T, s *Server, run string) *agentRun {
	t.Helper()
	e, err := s.agents.entry(run)
	if err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.loadedAt = time.Now().Add(-2 * time.Hour)
	e.mu.Unlock()
	return e
}

func memberMetadataRetry(t *testing.T, id string, attempt int) string {
	t.Helper()
	text := fmt.Sprintf("synthetic retry %d", attempt)
	path, err := providers.TaskFile(id, "events.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, fmt.Sprintf("%s.%d", path, attempt-1)); err != nil {
		t.Fatal(err)
	}
	data := fmt.Sprintf(`{"type":"item.completed","item":{"type":"agent_message","text":%q}}`+"\n", text)
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	metadataReuseWrite(t, id, func(meta *providers.TaskMeta) {
		meta.Attempts, meta.Status, meta.Report.Summary = attempt, providers.TaskFailed, text
	})
	return text
}

func TestMemberMetadataSnapshotPairing(t *testing.T) {
	s, run := metadataReuseServer(t, 3)
	metadataReuseWrite(t, "t0001", func(m *providers.TaskMeta) {
		m.TaskID, m.Status, m.Started, m.Finished, m.Report = "", providers.TaskQueued, nil, nil, nil
	})
	if _, err := s.agents.team(run, ""); err != nil {
		t.Fatal(err)
	}
	queued := memberMetadataRead(t, s, run, "t0001")
	if queued.Status != model.Pending || !queued.Started.IsZero() || !queued.Ended.IsZero() || queued.Task == nil || queued.Task.TaskID != "t0001" {
		t.Errorf("queued member: %s started=%v ended=%v task=%+v", queued.Status, queued.Started, queued.Ended, queued.Task)
	}
	before := memberMetadataRead(t, s, run, "t0000")
	if meta, err := providers.ReadTask("t0000"); err != nil || !before.Started.Equal(*meta.Started) || !before.Ended.Equal(*meta.Finished) {
		t.Errorf("runner timestamps: %v - %v, %v", before.Started, before.Ended, err)
	}
	text := memberMetadataRetry(t, "t0000", 1)
	after := memberMetadataRead(t, s, run, "t0000")
	if before.Task == nil || before.Task.State != providers.TaskDone || len(before.Process) != 14 {
		t.Fatal("initial member did not contain the complete generation 0")
	}
	if !reflect.DeepEqual(before.Task, after.Task) || !reflect.DeepEqual(before.Process, after.Process) || after.Status != model.Complete {
		t.Fatalf("cached snapshot mixed with a later retry: %+v", after)
	}
	memberMetadataExpire(t, s, run)
	fresh := memberMetadataRead(t, s, run, "t0000")
	if fresh.Status != model.Failed || fresh.Task == nil || fresh.Task.State != providers.TaskFailed || fresh.Task.Report.Summary != text || len(fresh.Process) != 1 || fresh.Process[0].Text != text {
		t.Fatalf("refresh did not publish generation 1 together: %+v", fresh)
	}
	if before.Task.State != providers.TaskDone || len(before.Process) != 14 {
		t.Fatal("refresh mutated an earlier response")
	}
}

func TestMemberMetadataPrivateReadDoesNotReconcile(t *testing.T) {
	s, run := metadataReuseServer(t, 2)
	metadataReuseWrite(t, "t0001", func(m *providers.TaskMeta) {
		m.Status, m.Started, m.Finished, m.Report = providers.TaskStarting, nil, nil, nil
		m.Created = time.Now().Add(-providers.StartTimeout - time.Second)
	})
	// Neither browsing a peer nor opening the task itself owns its timeout.
	memberMetadataRead(t, s, run, "t0000")
	got := memberMetadataRead(t, s, run, "t0001")
	m, err := providers.ReadTaskReadOnly("t0001")
	if err != nil || m.Status != providers.TaskStarting || got.Task == nil || got.Task.State != m.Status {
		t.Fatalf("private read changed startup state: %s/%s, %v", m.Status, m.ErrorCode, err)
	}
	if _, err := s.agents.team(run, ""); err != nil {
		t.Fatal(err)
	}
	if m, err := providers.ReadTaskReadOnly("t0001"); err != nil || m.ErrorCode != "cli_start_timeout" {
		t.Fatalf("full load did not reconcile startup: %s, %v", m.ErrorCode, err)
	}
}

func TestMemberMetadataPrivateReadAndFamily(t *testing.T) {
	// A full load will prune all three of the oldest family's rounds.
	s, run := metadataReuseServer(t, 132)
	metadataReuseWrite(t, "t0131", func(meta *providers.TaskMeta) { meta.Run = "other-run" })
	metadataReuseWrite(t, "t0001", func(meta *providers.TaskMeta) { meta.TaskID, meta.Prev = "family-t0000", "t0000" })
	metadataReuseWrite(t, "t0002", func(meta *providers.TaskMeta) {
		meta.TaskID, meta.Again, meta.Attempts = "family-t0000", "t0000", 2
		meta.Coordination = &providers.TaskCoordination{AckedThrough: 1, Messages: []providers.TaskMessage{
			{Seq: 2, Source: providers.TaskSource{Retry: 1}, TaskFrame: providers.TaskFrame{Kind: "question", Question: &providers.TaskQuestion{Text: "old retry"}}},
			{Seq: 3, Source: providers.TaskSource{Retry: 2}, TaskFrame: providers.TaskFrame{Kind: "question", Question: &providers.TaskQuestion{Text: "current retry"}, Artifacts: []providers.TaskArtifact{{Path: "retry2.md"}}}},
			{Seq: 4, Source: providers.TaskSource{Retry: 2}, TaskFrame: providers.TaskFrame{Kind: "blocked", Blockers: []string{"current blocker"}}},
		}}
	})
	first := memberMetadataRead(t, s, run, "t0000")
	if first.Task == nil || first.Task.Round != 1 || first.Task.Rounds != 3 || first.Task.Latest != "t0002" || !reflect.DeepEqual(first.Task.Next, []string{"t0001"}) || !reflect.DeepEqual(first.Task.Retries, []string{"t0002"}) || len(first.Process) != 14 {
		t.Fatalf("first private read lost complete contents or family links: %+v", first)
	}
	second := memberMetadataRead(t, s, run, "t0001")
	if second.Task == nil || second.Task.Prev != "t0000" || second.Task.Round != 2 || second.Task.Rounds != 3 || second.Task.Latest != "t0002" || len(second.Process) != 14 {
		t.Fatalf("private continuation round: %+v", second)
	}
	third := memberMetadataRead(t, s, run, "t0002")
	if third.Task == nil || third.Task.Again != "t0000" || third.Task.Round != 3 || third.Task.Rounds != 3 || third.Task.Latest != "t0002" || third.Task.Question == nil || third.Task.Question.Question.Text != "current retry" || third.Task.Unacked != 3 || !reflect.DeepEqual(third.Task.Blockers, []string{"current blocker"}) || !reflect.DeepEqual(third.Task.Artifacts, []providers.TaskArtifact{{Path: "retry2.md"}}) {
		t.Fatalf("private retry mixed family or protocol rounds: %+v", third.Task)
	}
	text := memberMetadataRetry(t, "t0002", 3)
	fresh := memberMetadataRead(t, s, run, "t0002")
	if fresh.Status != model.Failed || fresh.Task == nil || fresh.Task.State != providers.TaskFailed || fresh.Task.Report.Summary != text || fresh.Task.Question != nil || len(fresh.Task.Blockers) != 0 || len(fresh.Task.Artifacts) != 0 || len(fresh.Process) != 1 || fresh.Process[0].Text != text {
		t.Fatalf("private retry did not advance together: %+v", fresh)
	}
	e, _ := s.agents.entry(run)
	if e.loaded() || len(e.snap.Agents) != 0 {
		t.Fatal("private member read installed a partial team snapshot")
	}
	view, err := s.agents.team(run, "")
	if err != nil || view.MemberRetention == nil || len(view.Members) != 128 {
		t.Fatalf("bounded roster: %v, members=%d", err, len(view.Members))
	}
	for _, member := range view.Members {
		if member.ID == first.ID || member.ID == second.ID || member.ID == third.ID {
			t.Fatalf("expected %s outside the retained roster", member.ID)
		}
	}
	if _, found, err := s.agents.member(t.Context(), run, "task:t0131"); err != nil || found {
		t.Fatalf("foreign task: found=%t err=%v", found, err)
	}
	if got := memberMetadataRead(t, s, run, "t0000"); !reflect.DeepEqual(got.Task, first.Task) || len(got.Process) != 14 {
		t.Fatalf("pruned execution lost its links or transcript: %+v", got.Task)
	}
	complete := memberMetadataRead(t, s, run, "t0002")
	// codex exec records have no timestamps; a whole reread stamps messages
	// when parsed. The execution, protocol round and message must stay the same.
	if !reflect.DeepEqual(fresh.Task, complete.Task) || complete.Status != fresh.Status || len(complete.Process) != 1 || complete.Process[0].Text != text || complete.Process[0].Role != "assistant" {
		t.Fatalf("complete handoff changed the private member generation: %+v", complete)
	}
	if after, err := s.agents.team(run, ""); err != nil || !reflect.DeepEqual(after.Members, view.Members) {
		t.Fatalf("private history changed the roster: %v", err)
	}
}

func TestMemberMetadataPrivatePairSurvivesNextLoad(t *testing.T) {
	s, run := metadataReuseServer(t, 2)
	e, err := s.agents.entry(run)
	if err != nil {
		t.Fatal(err)
	}
	snap, metadata, err := e.loader.LoadMember(context.Background(), e.manifest, "task:t0000")
	if err != nil {
		t.Fatal(err)
	}
	before, ok := buildMemberWithMetadata(e.manifest, snap, "task:t0000", metadata)
	if !ok || before.Task == nil || before.Task.State != providers.TaskDone {
		t.Fatal("first private load lost its paired metadata")
	}
	memberMetadataRetry(t, "t0000", 1)
	_, next, err := e.loader.LoadMember(context.Background(), e.manifest, "task:t0001")
	if err != nil || next["t0000"].Attempts != 1 || metadata["t0000"].Attempts != 0 {
		t.Fatalf("next private load mutated the previous pair: %v", err)
	}
	if _, ok := e.loader.CachedTaskMember(metadata["t0000"]); ok {
		t.Fatal("old metadata retrieved a newer retry from the loader")
	}
	after, ok := buildMemberWithMetadata(e.manifest, snap, "task:t0000", metadata)
	if !ok || !reflect.DeepEqual(before.Task, after.Task) || !reflect.DeepEqual(before.Process, after.Process) {
		t.Fatal("a private response combined its snapshot with the next load's metadata")
	}
}

func TestMemberMetadataMissingRecords(t *testing.T) {
	for _, mode := range []string{"missing", "empty", "corrupt"} {
		t.Run(mode, func(t *testing.T) {
			s, run := metadataReuseServer(t, 2)
			if _, err := s.agents.team(run, ""); err != nil {
				t.Fatal(err)
			}
			path, _ := providers.TaskFile("t0000", "meta.json")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "missing" {
				err = os.Remove(path)
			} else if mode == "empty" {
				err = os.WriteFile(path, nil, 0600)
			} else {
				err = os.WriteFile(path, []byte("{invalid"), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			memberMetadataExpire(t, s, run)
			failed := memberMetadataRead(t, s, run, "t0000")
			if failed.Task != nil || len(failed.Process) != 14 {
				t.Fatal("failed metadata read lost the original member or retained a stale card")
			}
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			text := memberMetadataRetry(t, "t0000", 1)
			if got := memberMetadataRead(t, s, run, "t0000"); got.Task != nil || !reflect.DeepEqual(got.Process, failed.Process) {
				t.Fatal("missing paired metadata was replaced by a later disk read")
			}
			memberMetadataExpire(t, s, run)
			if got := memberMetadataRead(t, s, run, "t0000"); got.Task == nil || got.Task.Report.Summary != text || got.Process[0].Text != text {
				t.Fatal("valid metadata did not recover on refresh")
			}
		})
	}
}

func TestMemberMetadataEmptyProjection(t *testing.T) {
	s, run := metadataReuseServer(t, 1)
	e, err := s.agents.entry(run)
	if err != nil {
		t.Fatal(err)
	}
	snap := model.Snapshot{Agents: []model.Agent{{ID: "task:t0000"}}}
	paired, ok := buildMemberWithMetadata(e.manifest, snap, "task:t0000", map[string]providers.TaskMeta{})
	if !ok || paired.Task != nil {
		t.Fatal("an explicitly empty metadata generation read from disk")
	}
	unpaired, ok := buildMember(e.manifest, snap, "task:t0000")
	if !ok || unpaired.Task == nil || unpaired.Task.State != providers.TaskDone {
		t.Fatal("manual unpaired snapshots lost disk semantics")
	}
	if _, ok, err := s.agents.member(context.Background(), run, "task:absent"); err != nil || ok {
		t.Fatalf("missing first private member: found=%t err=%v", ok, err)
	}
	if _, ok := buildMemberWithMetadata(e.manifest, model.Snapshot{}, "task:t0000", nil); ok {
		t.Fatal("empty snapshot invented a member")
	}
}

func TestMemberMetadataRetainedDuringRebuild(t *testing.T) {
	s, run := metadataReuseServer(t, 2)
	if _, err := s.agents.team(run, ""); err != nil {
		t.Fatal(err)
	}
	<-s.agents.wake // discard the first complete load's notification
	before := memberMetadataRead(t, s, run, "t0000")
	e := memberMetadataExpire(t, s, run)
	text := memberMetadataRetry(t, "t0000", 1)
	if err := os.Truncate(e.manifest.Transcript, 0); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	old := wholeLoad.Load()
	held := func(l *providers.Loader, m model.Manifest) model.Snapshot {
		close(entered)
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		}
		return defaultWholeLoad(l, m)
	}
	wholeLoad.Store(&held)
	defer wholeLoad.Store(old)
	defer func() {
		close(release)
		select {
		case <-s.agents.wake:
		case <-time.After(5 * time.Second):
			t.Error("replacement load was not joined")
		}
	}()
	retained := memberMetadataRead(t, s, run, "t0000")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("truncated transcript did not start a replacement load")
	}
	if !reflect.DeepEqual(retained.Task, before.Task) || !reflect.DeepEqual(retained.Process, before.Process) {
		t.Fatal("failed refresh changed the retained snapshot's metadata")
	}
	e.mu.Lock()
	e.viewAt = time.Time{}
	e.mu.Unlock()
	view, err := s.agents.team(run, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, member := range view.Members {
		if member.ID == "task:t0000" {
			if member.Task == nil || member.Task.State != providers.TaskDone || strings.Contains(member.Task.Report.Summary, text) {
				t.Fatal("team rebuild lost the same snapshot/metadata pairing")
			}
			return
		}
	}
	t.Fatal("retained team lost its member")
}
