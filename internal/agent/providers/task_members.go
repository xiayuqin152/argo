package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
)

// taskRunDirIndex indexes background task directories by meta.Run for one
// TasksDir() so multiple Loaders share a single directory scan instead of
// repeating full 4,000+ file ReadTask walks per Loader or per team change.
type taskRunDirIndex struct {
	mu       sync.Mutex
	dirStamp string
	dirValid bool
	dirGen   uint64

	known   map[string]string              // taskID -> meta.Run
	byRun   map[string]map[string]struct{} // meta.Run -> set of taskIDs
	pending map[string]struct{}            // unreadable / mid-creation taskIDs to re-probe
}

type taskRunIndex struct {
	mu   sync.Mutex
	dirs map[string]*taskRunDirIndex
}

var (
	taskRunIdx     taskRunIndex
	readTaskRunDir = os.ReadDir
)

func (x *taskRunIndex) dir(path string, create bool) *taskRunDirIndex {
	x.mu.Lock()
	defer x.mu.Unlock()
	if d, ok := x.dirs[path]; ok {
		return d
	}
	if !create {
		return nil
	}
	if x.dirs == nil {
		x.dirs = map[string]*taskRunDirIndex{}
	}
	d := &taskRunDirIndex{
		known:   map[string]string{},
		byRun:   map[string]map[string]struct{}{},
		pending: map[string]struct{}{},
	}
	x.dirs[path] = d
	return d
}

func (x *taskRunIndex) clear() {
	x.mu.Lock()
	clear(x.dirs)
	x.mu.Unlock()
}

func (x *taskRunIndex) forgetDir(path string) {
	x.mu.Lock()
	delete(x.dirs, path)
	x.mu.Unlock()
}

func (d *taskRunDirIndex) setRunLocked(id, run string) {
	if prev, ok := d.known[id]; ok {
		if prev == run {
			delete(d.pending, id)
			return
		}
		if set := d.byRun[prev]; set != nil {
			delete(set, id)
			if len(set) == 0 {
				delete(d.byRun, prev)
			}
		}
	}
	d.known[id] = run
	set := d.byRun[run]
	if set == nil {
		set = map[string]struct{}{}
		d.byRun[run] = set
	}
	set[id] = struct{}{}
	delete(d.pending, id)
}

func (d *taskRunDirIndex) removeLocked(id string) {
	if prev, ok := d.known[id]; ok {
		if set := d.byRun[prev]; set != nil {
			delete(set, id)
			if len(set) == 0 {
				delete(d.byRun, prev)
			}
		}
		delete(d.known, id)
	}
	delete(d.pending, id)
}

func (x *taskRunIndex) updateRun(dir, id, run string) {
	if dir == "" || id == "" {
		return
	}
	d := x.dir(dir, false)
	if d == nil {
		return
	}
	d.mu.Lock()
	d.setRunLocked(id, run)
	d.mu.Unlock()
}

func (x *taskRunIndex) markPending(dir, id string) {
	if dir == "" || id == "" {
		return
	}
	d := x.dir(dir, false)
	if d == nil {
		return
	}
	d.mu.Lock()
	d.removeLocked(id)
	d.pending[id] = struct{}{}
	d.mu.Unlock()
}

func (x *taskRunIndex) refreshDir(ctx context.Context, dir string, info os.FileInfo) (*taskRunDirIndex, bool, error) {
	d := x.dir(dir, true)
	curDirStamp := taskFileStamp(info)
	now := time.Now()
	outsideDirTick := now.Sub(info.ModTime()) >= taskDirMtimeGuard && now.Sub(taskMetaCtime(info)) >= taskDirMtimeGuard

	d.mu.Lock()
	startGen := d.dirGen
	needReadDir := !d.dirValid || d.dirStamp != curDirStamp || !outsideDirTick
	pendingSnap := make([]string, 0, len(d.pending))
	for id := range d.pending {
		pendingSnap = append(pendingSnap, id)
	}
	var knownSnap map[string]struct{}
	if needReadDir {
		knownSnap = make(map[string]struct{}, len(d.known))
		for id := range d.known {
			knownSnap[id] = struct{}{}
		}
	}
	d.mu.Unlock()

	var allPresent map[string]struct{}
	probeSet := make(map[string]struct{}, len(pendingSnap))
	if needReadDir {
		entries, err := readTaskRunDir(dir)
		if err != nil {
			return nil, false, err
		}
		allPresent = make(map[string]struct{}, len(entries))
		for _, e := range entries {
			if !e.IsDir() && e.Type()&os.ModeSymlink == 0 {
				continue
			}
			id := e.Name()
			allPresent[id] = struct{}{}
			if _, ok := knownSnap[id]; !ok {
				probeSet[id] = struct{}{}
			}
		}
		for _, id := range pendingSnap {
			if _, ok := allPresent[id]; ok {
				probeSet[id] = struct{}{}
			}
		}
	} else {
		for _, id := range pendingSnap {
			probeSet[id] = struct{}{}
		}
	}

	probedRun := make(map[string]string, len(probeSet))
	stillPending := map[string]struct{}{}
	cancelled := false
	for id := range probeSet {
		if ctx != nil && ctx.Err() != nil {
			cancelled = true
			stillPending[id] = struct{}{}
			continue
		}
		metaPath := filepath.Join(dir, id, "meta.json")
		if info, statErr := os.Lstat(metaPath); statErr == nil && info.Mode().IsRegular() {
			if cached, ok := taskListedCache.get(metaPath, taskFileStamp(info)); ok {
				probedRun[id] = cached.Run
				continue
			}
		}
		meta, _, _, err := taskReadPath(metaPath, true, 0)
		if err != nil {
			stillPending[id] = struct{}{}
			continue
		}
		probedRun[id] = meta.Run
	}

	d.mu.Lock()
	if needReadDir && d.dirGen == startGen {
		for id := range d.known {
			if _, ok := allPresent[id]; !ok {
				d.removeLocked(id)
			}
		}
		for id := range d.pending {
			if _, ok := allPresent[id]; !ok {
				delete(d.pending, id)
			}
		}
		if !cancelled {
			if outsideDirTick {
				d.dirStamp = curDirStamp
				d.dirValid = true
			} else {
				d.dirStamp = ""
				d.dirValid = false
			}
			d.dirGen++
		}
	}
	for id, run := range probedRun {
		if allPresent != nil {
			if _, ok := allPresent[id]; !ok {
				continue
			}
		}
		d.setRunLocked(id, run)
	}
	for id := range stillPending {
		if allPresent != nil {
			if _, ok := allPresent[id]; !ok {
				continue
			}
		}
		if _, ok := d.known[id]; !ok {
			d.pending[id] = struct{}{}
		}
	}
	empty := len(d.known) == 0 && len(d.pending) == 0
	d.mu.Unlock()
	return d, empty, nil
}

func (d *taskRunDirIndex) candidatesFor(runs map[string]bool, existing map[string]*taskMember) ([]string, []string) {
	d.mu.Lock()
	candSet := map[string]struct{}{}
	for r := range runs {
		for id := range d.byRun[r] {
			candSet[id] = struct{}{}
		}
	}
	var gone []string
	for id := range existing {
		_, inKnown := d.known[id]
		_, inPending := d.pending[id]
		if inKnown || inPending {
			candSet[id] = struct{}{}
		} else {
			gone = append(gone, id)
		}
	}
	d.mu.Unlock()

	if len(candSet) == 0 {
		return nil, gone
	}
	out := make([]string, 0, len(candSet))
	for id := range candSet {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, gone
}

// taskMembers keeps the background tasks of one run between polls.
type taskMembers struct {
	tasks map[string]*taskMember
	// teams, when set, is a reading shared with other runs' loads
	// (SharedTeams); else each load reads the current records.
	teams func(model.Manifest) (map[string]bool, error)
	// detail limits heavy task reads to this member for LoadMember. Empty
	// means a complete team read; every member's metadata is checked.
	detail string
	// ctx belongs only to the current private LoadMember, under the Loader lock.
	ctx context.Context
}

type taskMember struct {
	meta            TaskMeta
	metaRead        bool   // this refresh verified meta under the generation lock
	stamp           string // successfully read meta.json identity, size, mtime and ctime
	settledStamp    string // meta.json stamp after a clean locked pass on an ended task
	settledDetail   bool   // whether settledStamp already included detail (events/prompt/output)
	outputReadStamp string // meta.json stamp when output.md was already probed
	promptRead      bool
	prompt          string
	claude                  *claudeFile // a Claude-engine task's own transcript
	events                  *jsonlFile  // this execution only, for either engine
	claudeUsageSeen         map[uint64]*ClaudeMessage
	claudeSawAssistantUsage bool
	generation              int
	agent           model.Agent
	missingSince    time.Time
	// readOnly skips reconcileTask: a query must not converge anything
	// (TaskAgents, FT129-02).
	readOnly bool
}

// TaskMemberID is the team member ID of a background task.
func TaskMemberID(id string) string { return "task:" + id }

// CachedTaskMember returns a task pruned from the roster only if the loader
// still holds the generation paired with the published metadata.
func (loader *Loader) CachedTaskMember(meta TaskMeta) (model.Agent, bool) {
	loader.state.Lock()
	defer loader.state.Unlock()
	t := loader.state.tasks.tasks[meta.ID]
	if t == nil || !reflect.DeepEqual(t.meta, meta) {
		return model.Agent{}, false
	}
	return t.agent.Clone(), true
}

// loadTasks adds the run's background tasks to its team.
func loadTasks(m model.Manifest, s *model.Snapshot, members *taskMembers) {
	// A native-only transcript has no Argo run to own background tasks.
	// Do not load or reconcile unrelated task metadata during its handoff.
	if m.ID == "" {
		return
	}
	if members.ctx != nil && members.ctx.Err() != nil {
		return
	}
	dir, err := TasksDir()
	if err != nil {
		return
	}
	// The directory changes only when a task is created; between creations
	// only the known tasks' own files can change.
	info, err := os.Stat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			taskRunIdx.forgetDir(dir)
		} else {
			s.Warnings = append(s.Warnings, "后台任务："+err.Error())
		}
		return
	}
	if members.tasks == nil {
		members.tasks = map[string]*taskMember{}
	}
	dirIdx, empty, err := taskRunIdx.refreshDir(members.ctx, dir, info)
	if err != nil {
		s.Warnings = append(s.Warnings, "后台任务："+err.Error())
		return
	}
	if empty {
		clear(members.tasks)
		return
	}
	team := teamRuns
	if members.teams != nil {
		team = members.teams
	}
	runs, err := team(m)
	if err != nil {
		s.Warnings = append(s.Warnings, "后台任务团队："+err.Error())
		return
	}
	candidates, gone := dirIdx.candidatesFor(runs, members.tasks)
	for _, id := range gone {
		delete(members.tasks, id)
	}
	if len(candidates) == 0 {
		return
	}
	indices := make(map[string]int, len(s.Agents)+len(candidates))
	for i := range s.Agents {
		indices[s.Agents[i].ID] = i
	}
	for _, id := range candidates {
		if members.ctx != nil && members.ctx.Err() != nil {
			return
		}
		t := members.tasks[id]
		if t == nil {
			meta, err := ReadTaskReadOnly(id)
			if err != nil {
				taskRunIdx.markPending(dir, id)
				continue // being created
			}
			taskRunIdx.updateRun(dir, id, meta.Run)
			if !runs[meta.Run] {
				continue
			}
			t = &taskMember{meta: meta}
			members.tasks[id] = t
		}
		// A private detail read observes the whole team's published metadata.
		// Only a full team refresh owns reconciliation.
		t.readOnly = members.detail != ""
		if err := t.refreshContents(members.ctx, id, s.Agents[0].ID, members.detail == "" || members.detail == TaskMemberID(id)); err != nil {
			if members.ctx != nil && members.ctx.Err() != nil {
				return
			}
			s.Warnings = append(s.Warnings, "后台任务 "+id+"："+err.Error())
		}
		if t.metaRead {
			taskRunIdx.updateRun(dir, id, t.meta.Run)
		}
		if !runs[t.meta.Run] {
			delete(members.tasks, id)
			continue
		}
		a := t.agent.Clone()
		if i, ok := indices[a.ID]; ok {
			s.Agents[i] = a
		} else {
			indices[a.ID] = len(s.Agents)
			s.Agents = append(s.Agents, a)
		}
	}
}

func taskStatus(status string) model.Status {
	switch status {
	case TaskStarting, TaskQueued:
		return model.Pending
	case TaskRunning:
		return model.Active
	case TaskDone:
		return model.Complete
	case TaskFailed, TaskCrashed:
		return model.Failed
	case TaskCancelled:
		return model.Stopped
	}
	return model.Unknown
}

var (
	thinkingPrefix   = []byte(`{"type":"system","subtype":"thinking_tokens","estimated_tokens":`)
	thinkingDeltaSep = []byte(`,"estimated_tokens_delta":`)
	thinkingSessSep  = []byte(`,"session_id":"`)
	thinkingUUIDSep  = []byte(`","uuid":"`)
	thinkingSuffix   = []byte("\"}\n")
)

func isThinkingNumber(b []byte) bool {
	if len(b) == 0 || len(b) > 18 || (len(b) > 1 && b[0] == '0') {
		return false
	}
	for _, c := range b {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func isThinkingID(b []byte) bool {
	if len(b) != 36 {
		return false
	}
	for _, c := range b {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || c == '-') {
			return false
		}
	}
	return true
}

func cutThinkingNumber(b, sep []byte) ([]byte, bool) {
	i := 0
	for i < len(b) && i <= 18 && b[i] >= '0' && b[i] <= '9' {
		i++
	}
	if !isThinkingNumber(b[:i]) {
		return nil, false
	}
	return bytes.CutPrefix(b[i:], sep)
}

// taskThinkingTelemetry matches one exact, bounded native wire shape.
// Every match is valid JSON with finite numbers and has neither a timestamp
// nor parent scope; applyRecord has no state to update. Different encodings,
// added fields and malformed records still use the full JSON/size checks.
func taskThinkingTelemetry(line []byte) bool {
	rest, ok := bytes.CutPrefix(line, thinkingPrefix)
	if !ok {
		return false
	}
	rest, ok = cutThinkingNumber(rest, thinkingDeltaSep)
	if !ok {
		return false
	}
	rest, ok = cutThinkingNumber(rest, thinkingSessSep)
	if !ok {
		return false
	}
	return len(rest) == 85 &&
		isThinkingID(rest[:36]) &&
		bytes.Equal(rest[36:46], thinkingUUIDSep) &&
		isThinkingID(rest[46:82]) &&
		bytes.Equal(rest[82:], thinkingSuffix)
}

func (t *taskMember) refresh(id, parent string) error {
	return t.refreshContents(nil, id, parent, true)
}

// readMeta reuses this member's decoded metadata only while its file is
// unchanged. A pre-lock read is checked again under the generation lock
// before it may be paired with transcript offsets or published by TaskMetadata.
func (t *taskMember) readMeta(id, path string) error {
	info, err := os.Stat(path)
	if err != nil {
		t.stamp = ""
		return err
	}
	stamp := taskMetaStamp(info)
	if stamp == t.stamp {
		return nil
	}
	t.stamp = "" // a failed or changing read must be retried, never cached
	meta, _, err := readTask(id, t.readOnly, 0)
	if err != nil {
		return err
	}
	after, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !t.missingSince.IsZero() && !sameTaskOwner(&t.meta, &meta) {
		t.missingSince = time.Time{}
	}
	t.meta = meta
	if stamp == taskMetaStamp(after) {
		t.stamp = stamp
	}
	return nil
}

func (t *taskMember) resetAgent(id, parent string) {
	parentID, unrecorded := parent, t.meta.ParentTaskID == nil
	if t.meta.ParentTaskID != nil && *t.meta.ParentTaskID != "" {
		parentID = TaskMemberID(*t.meta.ParentTaskID)
	}
	name := t.meta.Name + " · " + t.meta.CLI
	if t.meta.Role != "" {
		name = t.meta.Name + " · " + t.meta.Role + " · " + t.meta.CLI
	}
	t.agent = model.Agent{
		ID:               TaskMemberID(id),
		ParentID:         parentID,
		ParentUnrecorded: unrecorded,
		Name:             name,
		Kind:             "task:" + t.meta.CLI,
		Profile:          t.meta.Profile,
		Status:           model.Active,
		StatusAt:         t.meta.Created,
		Task:             t.prompt,
		Usage:            model.Usage{Model: t.meta.Model},
	}
	t.claudeUsageSeen = nil
	t.claudeSawAssistantUsage = false
}

func addTaskTelemetryTokens(u *model.Usage, modelName string, inTok, outTok, readTok, writeTok int64, countReq bool) {
	if inTok == 0 && outTok == 0 && readTok == 0 && writeTok == 0 {
		return
	}
	if u.Telemetry == nil {
		u.Telemetry = &model.TelemetryUsage{}
	}
	if countReq {
		u.Telemetry.Requests++
	}
	u.Telemetry.InputTokens += inTok
	u.Telemetry.OutputTokens += outTok
	u.Telemetry.CacheReadTokens += readTok
	u.Telemetry.CacheCreationTokens += writeTok
	if totalIn := u.Telemetry.InputTokens + u.Telemetry.CacheReadTokens + u.Telemetry.CacheCreationTokens; totalIn > 0 {
		u.Telemetry.CacheHitRate = float64(u.Telemetry.CacheReadTokens) / float64(totalIn)
	}
	if modelName != "" && u.Model == "" {
		u.Model = modelName
	}
	u.ByModel.Add(model.ModelTokens{
		Model:      modelName,
		Input:      inTok,
		Output:     outTok,
		CacheRead:  readTok,
		CacheWrite: writeTok,
	})
}

func (t *taskMember) observeClaudeTaskUsage(o object, a *model.Agent) {
	switch str(o["type"]) {
	case "assistant":
		if isErr, _ := o["isApiErrorMessage"].(bool); isErr {
			return
		}
		msg := obj(o["message"])
		if msg == nil {
			return
		}
		msgModel := strings.TrimSpace(str(msg["model"]))
		if msgModel == "<synthetic>" {
			return
		}
		u := obj(msg["usage"])
		if u == nil {
			return
		}
		inTok := tokenCount(u["input_tokens"])
		outTok := tokenCount(u["output_tokens"])
		readTok := tokenCount(u["cache_read_input_tokens"])
		writeTok := tokenCount(u["cache_creation_input_tokens"])
		if inTok == 0 && outTok == 0 && readTok == 0 && writeTok == 0 {
			return
		}
		key := firstNonEmpty(str(msg["id"]), str(o["requestId"]), str(o["uuid"]))
		if key != "" {
			if t.claudeUsageSeen == nil {
				t.claudeUsageSeen = map[uint64]*ClaudeMessage{}
			}
			hash := usageHash('m', key)
			if prev := t.claudeUsageSeen[hash]; prev != nil {
				dIn := grow(&prev.Input, inTok)
				dOut := grow(&prev.Output, outTok)
				dRead := grow(&prev.CacheRead, readTok)
				dWrite := grow(&prev.CacheWrite, writeTok)
				if msgModel != "" && prev.Model == "" {
					prev.Model = msgModel
				}
				effModel := firstNonEmpty(msgModel, prev.Model, a.Usage.Model, t.meta.Model)
				addTaskTelemetryTokens(&a.Usage, effModel, dIn, dOut, dRead, dWrite, false)
				return
			}
			t.claudeUsageSeen[hash] = &ClaudeMessage{
				Hash:       hash,
				Model:      msgModel,
				Input:      inTok,
				Output:     outTok,
				CacheRead:  readTok,
				CacheWrite: writeTok,
			}
		}
		t.claudeSawAssistantUsage = true
		effModel := firstNonEmpty(msgModel, a.Usage.Model, t.meta.Model)
		addTaskTelemetryTokens(&a.Usage, effModel, inTok, outTok, readTok, writeTok, true)
	case "result":
		if t.claudeSawAssistantUsage {
			return
		}
		if isErr, _ := o["is_error"].(bool); isErr {
			return
		}
		if mu := obj(o["modelUsage"]); len(mu) > 0 {
			names := make([]string, 0, len(mu))
			for name := range mu {
				names = append(names, name)
			}
			sort.Strings(names)
			first := true
			for _, name := range names {
				if name == "<synthetic>" {
					continue
				}
				entry := obj(mu[name])
				inTok := tokenCount(entry["inputTokens"])
				outTok := tokenCount(entry["outputTokens"])
				readTok := tokenCount(entry["cacheReadInputTokens"])
				writeTok := tokenCount(entry["cacheCreationInputTokens"])
				effModel := firstNonEmpty(strings.TrimSpace(name), a.Usage.Model, t.meta.Model)
				addTaskTelemetryTokens(&a.Usage, effModel, inTok, outTok, readTok, writeTok, first)
				first = false
			}
			return
		}
		if u := obj(o["usage"]); len(u) > 0 {
			inTok := tokenCount(u["input_tokens"])
			outTok := tokenCount(u["output_tokens"])
			readTok := tokenCount(u["cache_read_input_tokens"])
			writeTok := tokenCount(u["cache_creation_input_tokens"])
			effModel := firstNonEmpty(a.Usage.Model, t.meta.Model)
			addTaskTelemetryTokens(&a.Usage, effModel, inTok, outTok, readTok, writeTok, true)
		}
	}
}

func (t *taskMember) refreshContents(ctx context.Context, id, parent string, detail bool) error {
	taskCtx := ctx
	if taskCtx == nil {
		taskCtx = context.Background()
	}
	if err := taskCtx.Err(); err != nil {
		return err
	}
	t.metaRead = false
	path, err := TaskFile(id, "meta.json")
	if err != nil {
		return err
	}
	// When detail is false (non-selected historical tasks in LoadMember),
	// events.jsonl is not read or paired with meta.json; an already-ended task
	// with an unchanged meta.json stamp needs only a single stat and zero flock.
	if !detail && t.stamp != "" && t.meta.Ended() && t.settledStamp == t.stamp {
		if info, statErr := os.Stat(path); statErr == nil && taskMetaStamp(info) == t.stamp {
			a := &t.agent
			a.ParentID, a.ParentUnrecorded = parent, t.meta.ParentTaskID == nil
			if t.meta.ParentTaskID != nil && *t.meta.ParentTaskID != "" {
				a.ParentID = TaskMemberID(*t.meta.ParentTaskID)
			}
			t.metaRead = true
			return nil
		}
		t.settledStamp = ""
		t.settledDetail = false
	}
	if !t.readOnly || t.stamp == "" {
		if err := t.readMeta(id, path); err != nil {
			return err
		}
	}
	if !t.readOnly {
		if err := taskCtx.Err(); err != nil {
			return err
		}
		if t.meta.Ended() || t.meta.Status == TaskQueued {
			t.missingSince = time.Time{}
		} else {
			meta, err := reconcileTaskContext(taskCtx, t.meta, &t.missingSince)
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(meta, t.meta) {
				t.meta = meta
				// The next poll must read again: a newer mtime could belong to a
				// concurrent write rather than the metadata we just reconciled.
				t.stamp = ""
			}
		}
	}
	a := &t.agent
	parseErr := withTaskReadLockContext(taskCtx, id, func() error {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		// A retry/archive may have changed the file while this reader waited
		// for the lock. Revalidate the cached identity before using its generation.
		if err := t.readMeta(id, path); err != nil {
			return err
		}
		t.metaRead = true
		if a.ID == "" {
			t.resetAgent(id, parent)
		} else {
			a.ParentID, a.ParentUnrecorded = parent, t.meta.ParentTaskID == nil
			if t.meta.ParentTaskID != nil && *t.meta.ParentTaskID != "" {
				a.ParentID = TaskMemberID(*t.meta.ParentTaskID)
			}
			a.Name = t.meta.Name + " · " + t.meta.CLI
			a.Profile = t.meta.Profile
			if t.meta.Role != "" {
				a.Name = t.meta.Name + " · " + t.meta.Role + " · " + t.meta.CLI
			}
		}
		// The runner record determines known task lifecycles, including the
		// ended-member retention order. Unknown legacy states still need their
		// native records; never guess a state to avoid reading them.
		if !detail && taskStatus(t.meta.Status) != model.Unknown {
			if t.generation != t.meta.Attempts {
				t.resetAgent(id, parent)
				t.events = nil
				t.claude = nil
				t.outputReadStamp = ""
			}
			return nil
		}
		if t.events == nil || t.generation != t.meta.Attempts {
			t.resetAgent(id, parent)
			t.outputReadStamp = ""
			events, _ := TaskFile(id, "events.jsonl")
			t.events = &jsonlFile{path: events, maxSize: 32 << 20}
			if t.meta.Engine == "claude" {
				t.claude = newClaudeFile(events)
			} else {
				t.claude = nil
			}
			t.generation = t.meta.Attempts
			a.Source = events
		}
		// Scratch belongs to this scan. Codex exec retains model values;
		// Claude records retain the map except for ignored telemetry.
		var scratch object
		t.events.ctx = ctx
		defer func() { t.events.ctx = nil }()
		return t.events.readRecords(nil, func(line []byte) error {
			if t.meta.Engine == "claude" && taskThinkingTelemetry(line) {
				return nil
			}
			o := scratch
			scratch = nil
			clear(o)
			if err := json.Unmarshal(line, &o); err != nil {
				return err
			}
			if len(line) > maxRecord && !claudeImageRecord(o) {
				return fmt.Errorf("native task record exceeds size limit")
			}
			if t.meta.Engine == "claude" && str(o["type"]) == "system" && str(o["subtype"]) == "thinking_tokens" && o["timestamp"] == nil {
				// applyRecord ignores this subtype; without a timestamp it
				// does not even change created/Seen. Decode and size checks
				// above still report malformed or oversized native records.
				scratch = o
				return nil
			}
			recordID := taskRecordID(t.meta.Attempts, t.events.offset-int64(len(line)))
			if t.meta.Engine == "claude" {
				t.observeClaudeTaskUsage(o, a)
				if str(o["parent_tool_use_id"]) != "" {
					return nil
				}
				o["uuid"] = recordID
				t.claude.applyRecord(o, a, nil, nil, time.Time{})
			} else if t.meta.Engine == "codex" {
				if item := obj(o["item"]); str(item["type"]) == "agent_message" {
					item["id"] = recordID
				}
				applyCodexExecEvent(a, o)
				scratch = o
			}
			return nil
		})
	})
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if !t.metaRead {
		t.stamp = ""
		return parseErr
	}
	if detail && !t.promptRead {
		t.promptRead = true
		if b, err := os.ReadFile(filepath.Join(filepath.Dir(path), "prompt.md")); err == nil {
			t.prompt = strings.TrimSpace(string(b))
		}
	}
	a.Task = t.prompt
	if errors.Is(parseErr, os.ErrNotExist) {
		parseErr = nil
	}

	// The runner's own record decides the lifecycle.
	if status := taskStatus(t.meta.Status); status != model.Unknown {
		// Creation records entry into the queue, not the first CLI launch.
		a.Started = time.Time{}
		at := t.meta.Created
		if t.meta.Started != nil {
			at = *t.meta.Started
			a.Started = at
		}
		if t.meta.Finished != nil {
			at = *t.meta.Finished
		}
		a.Status, a.StatusAt = status, at
		if status.Ended() {
			a.Ask = nil
		}
	}
	if detail && t.meta.Ended() && lastAssistant(*a) == "" && (t.stamp == "" || t.outputReadStamp != t.stamp) {
		// A transcript-less answer: the runner saved what the CLI printed.
		b, err := os.ReadFile(filepath.Join(filepath.Dir(path), "output.md"))
		if err == nil || errors.Is(err, os.ErrNotExist) {
			t.outputReadStamp = t.stamp
		}
		if err == nil && strings.TrimSpace(string(b)) != "" {
			a.Entries = model.AddEntry(a.Entries, model.Entry{Time: a.StatusAt, Role: "assistant", Text: string(b)})
		}
	}
	if (t.meta.Status == TaskFailed || t.meta.Status == TaskCrashed) && t.meta.Error != "" && !hasEntry(*a, "error", t.meta.Error) {
		a.Entries = model.AddEntry(a.Entries, model.Entry{Time: a.StatusAt, Role: "error", Text: t.meta.Error})
	}
	if t.stamp != "" && t.meta.Ended() && parseErr == nil && (!detail || t.outputReadStamp == t.stamp || lastAssistant(*a) != "") {
		t.settledStamp = t.stamp
		t.settledDetail = detail
	} else {
		t.settledStamp = ""
		t.settledDetail = false
	}
	return parseErr
}

func lastAssistant(a model.Agent) string {
	for i := len(a.Entries) - 1; i >= 0; i-- {
		if a.Entries[i].Role == "assistant" {
			return a.Entries[i].Text
		}
	}
	return ""
}

func hasEntry(a model.Agent, role, text string) bool {
	var want string
	computed := false
	for i := range a.Entries {
		if a.Entries[i].Role != role {
			continue
		}
		if !computed {
			want = model.ClipMasked(model.Clean(text), 12000)
			computed = true
		}
		if a.Entries[i].Text == want {
			return true
		}
	}
	return false
}

// applyCodexExecEvent applies one `codex exec --json` event to a task.
func applyCodexExecEvent(a *model.Agent, o object) {
	at := time.Now().UTC()
	a.Note(at)
	if m := strings.TrimSpace(str(o["model"])); m != "" {
		a.Usage.Model = m
	}
	switch str(o["type"]) {
	case "item.started", "item.completed":
		item := obj(o["item"])
		switch str(item["type"]) {
		case "command_execution":
			what := describeCommand(commandText(item["command"]))
			a.Act(what, at)
			noteCommandEffect(a, str(item["id"]), commandText(item["command"]), at)
			// How it ended, as Claude's tool_result does: 卡住检测 counts a
			// command that keeps failing (FT129-02).
			if str(o["type"]) == "item.completed" {
				var code *int
				if v, ok := item["exit_code"].(float64); ok {
					n := int(v)
					code = &n
				}
				failed := str(item["status"]) == "failed" || code != nil && *code != 0
				result := commandResult(codexScript(item["command"]), at, commandEnd{Code: code, Failed: failed, Silent: commandSilent(item)})
				if result.Failed {
					result.Error = failureLine(str(item["aggregated_output"]))
				}
				a.Result(result)
				if failed {
					a.FailEffect(str(item["id"]))
				}
			}
		case "file_change":
			if str(o["type"]) != "item.completed" || str(item["status"]) == "failed" {
				return
			}
			var names []string
			for _, c := range arr(item["changes"]) {
				change := obj(c)
				kind := str(change["kind"])
				if kind == "" {
					kind = "update"
				}
				a.Changes = model.AddChange(a.Changes, model.Change{Path: str(change["path"]), Kind: kind, At: at})
				names = append(names, filepath.Base(str(change["path"])))
			}
			if len(names) > 0 {
				a.Act("改 "+countMore(names[0], len(names)), at)
			}
		case "agent_message":
			if str(o["type"]) == "item.completed" {
				a.Entries = model.AddEntry(a.Entries, model.Entry{Time: at, Role: "assistant", Text: str(item["text"]), NativeID: str(item["id"])})
			}
		case "error":
			if str(o["type"]) == "item.completed" {
				a.Entries = model.AddEntry(a.Entries, model.Entry{Time: at, Role: "error", Text: str(item["message"])})
			}
		case "web_search":
			a.Act("搜索 "+str(item["query"]), at)
		}
	case "turn.completed":
		usage := obj(o["usage"])
		if n, _ := usage["input_tokens"].(float64); n > 0 {
			out, _ := usage["output_tokens"].(float64)
			a.Usage.Context, a.Usage.At = int(n+out), at
		}
		tok := codexTokensOf(usage).normalized()
		if tok.Input > 0 || tok.Output > 0 {
			effModel := firstNonEmpty(strings.TrimSpace(str(o["model"])), a.Usage.Model)
			addTaskTelemetryTokens(&a.Usage, effModel, tok.uncached(), tok.Output, tok.Read, tok.Write, true)
		}
	case "turn.failed":
		a.Entries = model.AddEntry(a.Entries, model.Entry{Time: at, Role: "error", Text: str(nested(o["error"], "message"))})
	case "error":
		a.Entries = model.AddEntry(a.Entries, model.Entry{Time: at, Role: "error", Text: str(o["message"])})
	}
}

// taskRevision fingerprints the run's background tasks.
func taskRevision(b *strings.Builder, members taskMembers) {
	ids := make([]string, 0, len(members.tasks))
	for id := range members.tasks {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		t := members.tasks[id]
		offset := int64(0)
		if t.events != nil {
			offset = t.events.offset
		}
		fmt.Fprintf(b, "%s:%s/%d;", id, t.stamp, offset)
	}
}
