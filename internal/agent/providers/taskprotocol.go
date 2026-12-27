package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"loom/internal/agent/model"
	"loom/internal/redact"
)

const TaskProtocolVersion = 1

const (
	OutcomeRunning       = "running"
	OutcomeBlocked       = "blocked"
	OutcomeReportedDone  = "reported_done"
	OutcomePartial       = "partial"
	OutcomeUnreported    = "unreported"
	OutcomeProtocolError = "protocol_error"
	OutcomeFailed        = "failed"
	OutcomeCancelled     = "cancelled"
	OutcomeUnsupported   = "unsupported"
	maxTaskMessages      = 128
	maxTaskFrame         = 64 << 10
	maxTaskMeta          = 1 << 20
)

type TaskArtifact struct {
	Path  string `json:"path"`
	Label string `json:"label"`
}

type TaskQuestion struct {
	Text     string `json:"text"`
	Blocking bool   `json:"blocking"`
}

type TaskSource struct {
	Retry    int    `json:"retry"`
	Offset   int64  `json:"offset"`
	Part     int    `json:"part"`
	NativeID string `json:"native_id,omitempty"`
}

// TaskFrame is the only worker-authored wire shape. Identity and delivery
// metadata are supplied by the native runner, never trusted from model text.
type TaskFrame struct {
	Version   int            `json:"v"`
	Kind      string         `json:"kind"`
	Summary   string         `json:"summary,omitempty"`
	Question  *TaskQuestion  `json:"question,omitempty"`
	Blockers  []string       `json:"blockers,omitempty"`
	Report    *TaskReport    `json:"report,omitempty"`
	Artifacts []TaskArtifact `json:"artifacts,omitempty"`
	// ReportFile points a progress or result frame at a long report the
	// worker writes as it goes (UT-08), relative to its workdir or absolute.
	ReportFile string `json:"report_file,omitempty"`
}

type TaskMessage struct {
	TaskFrame
	ID     string     `json:"id"`
	Seq    uint64     `json:"seq"`
	At     time.Time  `json:"at"`
	Source TaskSource `json:"source"`
}

// TaskCoordination is a bounded snapshot inside meta.json, committed with the
// existing task lock. Progress is coalesced; important messages are retained.
// After Error, valid progress/result messages are receipt evidence only:
// TaskMeta.Report is not populated and the error still decides the outcome.
type TaskCoordination struct {
	Sequence       uint64        `json:"sequence"`
	AckedThrough   uint64        `json:"acked_through"`
	Progress       *TaskMessage  `json:"progress,omitempty"`
	Messages       []TaskMessage `json:"messages"`
	Error          string        `json:"error,omitempty"`
	NativeComplete bool          `json:"native_complete"`
}

func strictJSON(text string, target any) error {
	d := json.NewDecoder(strings.NewReader(text))
	d.DisallowUnknownFields()
	if err := d.Decode(target); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return errors.New("expected one JSON object")
	}
	return nil
}

// Keep the decoder cause for structured diagnostics, while exposing only
// schema-owned field names and fixed examples in task status/events.
type taskFrameDecodeError struct {
	cause   error
	message string
}

func (e *taskFrameDecodeError) Error() string { return e.message }
func (e *taskFrameDecodeError) Unwrap() error { return e.cause }

func taskFrameJSONError(err error) error {
	message := model.Clip(model.OneLine(redact.Text(err.Error())), 400)
	var typeError *json.UnmarshalTypeError
	switch {
	case errors.As(err, &typeError):
		message = "JSON 类型不匹配"
		if field := taskFrameDiagnosticField(typeError.Field); field != "" {
			message = "字段 " + field + " 类型不匹配"
			if field == "report.changed" || strings.HasPrefix(field, "report.changed.") {
				message += `；report.changed 必须是字符串路径数组，例如 "changed":["research/report.md"]`
			}
		}
	case err.Error() == `json: unknown field "evidence"`:
		message = `unknown field "evidence"；report.verified 每项只含 cmd（字符串）和 ok（布尔值），例如 "verified":[{"cmd":"go test ./...","ok":true}]`
	case strings.HasPrefix(err.Error(), "json: unknown field "):
		message = "json: unknown field ***"
	}
	return &taskFrameDecodeError{cause: err, message: "argo-task JSON: " + message}
}

func parseTaskFrame(text string) (*TaskFrame, error) {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "```argo-task") {
		return nil, nil
	}
	if len(text) > maxTaskFrame {
		return nil, errors.New("argo-task frame exceeds 64 KiB")
	}
	const head = "```argo-task\n"
	if !strings.HasPrefix(text, head) || !strings.HasSuffix(text, "\n```") {
		return nil, errors.New("argo-task must be one complete fenced text part")
	}
	body := strings.TrimSuffix(strings.TrimPrefix(text, head), "\n```")
	frame, tail, err := decodeTaskFrameBody(body)
	if err != nil {
		return nil, taskFrameJSONError(err)
	}
	if err := validateTaskFrame(&frame); err != nil {
		return nil, err
	}
	if tail = strings.TrimSpace(tail); tail != "" {
		// A complete, schema-valid object followed by at most two extra closing
		// braces is a common LLM bracket-balance slip (e.g. "blockers":[]}}}).
		// Everything else after the object stays a protocol error.
		if len(tail) > 2 || strings.Trim(tail, "}") != "" {
			return nil, taskFrameTailError(tail)
		}
	}
	return &frame, nil
}

func validateTaskFrame(frame *TaskFrame) error {
	if frame.Version != TaskProtocolVersion {
		return fmt.Errorf("unsupported argo-task version %d", frame.Version)
	}
	if frame.Kind != "result" && strings.TrimSpace(frame.Summary) == "" {
		return errors.New("argo-task summary is required")
	}
	switch frame.Kind {
	case "progress":
		if frame.Question != nil || frame.Report != nil || len(frame.Blockers) > 0 || len(frame.Artifacts) > 0 {
			return errors.New("progress only accepts summary and report_file")
		}
	case "question":
		if frame.Question == nil || !frame.Question.Blocking || strings.TrimSpace(frame.Question.Text) == "" || frame.Report != nil {
			return errors.New("question needs blocking=true and nonempty text")
		}
	case "blocked":
		if len(frame.Blockers) == 0 || frame.Report != nil || frame.Question != nil {
			return errors.New("blocked needs blockers")
		}
	case "result":
		if frame.Question != nil || len(frame.Blockers) > 0 {
			return errors.New("result must carry blockers in report")
		}
		if err := validateTaskReport(frame.Report); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown argo-task kind %q", frame.Kind)
	}
	if frame.ReportFile != "" {
		if frame.Kind != "progress" && frame.Kind != "result" {
			return errors.New("report_file belongs to progress or result")
		}
		if err := validateTaskPath(frame.ReportFile); err != nil {
			return err
		}
	}
	for _, artifact := range frame.Artifacts {
		if err := validateTaskPath(artifact.Path); err != nil {
			return err
		}
		if strings.ContainsFunc(artifact.Label, unicode.IsControl) {
			return errors.New("artifact label contains control characters")
		}
	}
	return nil
}

// decodeTaskFrameBody decodes exactly one TaskFrame and returns the remaining
// tail after that object. strictJSON is intentionally left strict for other
// callers (e.g. taskinbox cursors); frame-only recovery runs here.
func decodeTaskFrameBody(body string) (TaskFrame, string, error) {
	frame, tail, err := decodeOneTaskFrame(body)
	if err == nil {
		return frame, tail, nil
	}
	var syntax *json.SyntaxError
	if !errors.As(err, &syntax) {
		return TaskFrame{}, "", err
	}
	repaired := repairTaskFrameEscapes(body)
	if repaired == body {
		return TaskFrame{}, "", err
	}
	frame, tail, repairErr := decodeOneTaskFrame(repaired)
	if repairErr != nil {
		return TaskFrame{}, "", repairErr
	}
	return frame, tail, nil
}

func decodeOneTaskFrame(text string) (TaskFrame, string, error) {
	var frame TaskFrame
	d := json.NewDecoder(strings.NewReader(text))
	d.DisallowUnknownFields()
	if err := d.Decode(&frame); err != nil {
		return TaskFrame{}, "", err
	}
	end := d.InputOffset()
	if end < 0 || end > int64(len(text)) {
		return TaskFrame{}, "", errors.New("expected one JSON object")
	}
	return frame, text[end:], nil
}

// repairTaskFrameEscapes runs one state-machine pass over body and rewrites
// only illegal backslash escapes inside double-quoted JSON string literals:
// \xNN (two hex digits) becomes the lossless \u00NN escape, and any other
// non-standard escape keeps its backslash as a literal \\. Everything outside
// strings (braces, keys, quotes) is copied verbatim.
func repairTaskFrameEscapes(body string) string {
	var out strings.Builder
	out.Grow(len(body) + 8)
	inString := false
	for i := 0; i < len(body); i++ {
		c := body[i]
		if !inString {
			out.WriteByte(c)
			if c == '"' {
				inString = true
			}
			continue
		}
		if c == '"' {
			inString = false
			out.WriteByte(c)
			continue
		}
		if c != '\\' {
			out.WriteByte(c)
			continue
		}
		if i+1 >= len(body) {
			out.WriteByte(c)
			continue
		}
		next := body[i+1]
		switch next {
		case '"', '\\', '/', 'b', 'f', 'n', 'r', 't', 'u':
			out.WriteByte(c)
			out.WriteByte(next)
			i++
		case 'x':
			if i+3 < len(body) && isHexDigit(body[i+2]) && isHexDigit(body[i+3]) {
				out.WriteString(`\u00`)
				out.WriteByte(body[i+2])
				out.WriteByte(body[i+3])
				i += 3
			} else {
				out.WriteString(`\\`)
			}
		default:
			out.WriteString(`\\`)
		}
	}
	return out.String()
}

func isHexDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func taskFrameTailError(tail string) error {
	preview := model.Clip(model.OneLine(redact.Text(tail)), 120)
	var message string
	if strings.Trim(tail, "}") == "" {
		message = fmt.Sprintf("JSON 对象后多出 %d 个多余的 \"}\"（最多容忍 1~2 个；请检查结尾括号配平，只发一个 argo-task 块）", len(tail))
	} else {
		message = `JSON 对象后还有多余内容（只允许一个 JSON 对象，帧尾最多容忍 1~2 个多余的 "}"）：` + preview
	}
	return &taskFrameDecodeError{cause: errors.New("expected one JSON object"), message: "argo-task JSON: " + message}
}

func validateTaskPath(path string) error {
	if strings.TrimSpace(path) == "" || strings.ContainsFunc(path, unicode.IsControl) {
		return errors.New("artifact path is empty or contains control characters")
	}
	// References are file paths, never URLs or terminal commands. Absolute
	// references confer no access; existing file-preview authorization applies.
	if !filepath.IsAbs(path) {
		clean := filepath.Clean(path)
		if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return errors.New("invalid file reference: relative path escapes task workdir (../)；请使用获准工作树内的路径，例如 research/report.md；绝对路径引用不授予读取权限")
		}
		if strings.Contains(path, ":") {
			return errors.New("invalid file reference: use a plain file path without URL, command or line annotation")
		}
	}
	return nil
}

func validateTaskReport(r *TaskReport) error {
	if r == nil {
		return errors.New("result report is required")
	}
	if r.Status != "done" && r.Status != "partial" && r.Status != "blocked" {
		return errors.New("report status must be done, partial or blocked")
	}
	if strings.TrimSpace(r.Summary) == "" {
		return errors.New("report summary is required")
	}
	if r.Changed == nil || r.Commits == nil || r.Verified == nil || r.Assumptions == nil || r.Blockers == nil {
		return errors.New("report arrays are required (use [] when empty)")
	}
	for _, path := range r.Changed {
		if err := validateTaskPath(path); err != nil {
			return err
		}
	}
	for _, v := range r.Verified {
		if strings.TrimSpace(v.Cmd) == "" {
			return errors.New("verification cmd is required")
		}
	}
	return nil
}

// A process failure takes precedence in taskOutcome, but must not hide a
// protocol error or a blocking message when deciding whether to run again.
func taskProtocolStop(t TaskMeta) string {
	c := t.Coordination
	if c == nil {
		return ""
	}
	if c.Error != "" {
		return OutcomeProtocolError
	}
	for _, m := range c.Messages {
		if m.Source.Retry == t.Attempts && (m.Kind == "question" || m.Kind == "blocked") {
			return OutcomeBlocked
		}
	}
	return ""
}

func taskOutcome(t TaskMeta) string {
	if t.Status == TaskCancelled {
		return OutcomeCancelled
	}
	if t.Status == TaskFailed || t.Status == TaskCrashed {
		return OutcomeFailed
	}
	if t.ProtocolVersion != TaskProtocolVersion {
		return OutcomeUnsupported
	}
	// A dependency block is a queue outcome, not a process failure (v1.33).
	if t.BlockedReason != "" {
		return OutcomeBlocked
	}
	if stop := taskProtocolStop(t); stop != "" {
		return stop
	}
	if !t.Ended() {
		return OutcomeRunning
	}
	if t.Coordination == nil || !t.Coordination.NativeComplete || t.Report == nil {
		return OutcomeUnreported
	}
	if t.Report.Status == "blocked" {
		return OutcomeBlocked
	}
	if !t.Report.verifiedDone() {
		return OutcomePartial
	}
	return OutcomeReportedDone
}

func (r *TaskReport) verifiedDone() bool {
	if r.Status != "done" || len(r.Blockers) > 0 || len(r.Verified) == 0 {
		return false
	}
	for _, v := range r.Verified {
		if !v.OK {
			return false
		}
	}
	return true
}

func pendingTaskQuestion(t TaskMeta) *TaskMessage {
	if t.Coordination != nil {
		for i := range t.Coordination.Messages {
			m := &t.Coordination.Messages[i]
			if m.Source.Retry == t.Attempts && m.Kind == "question" {
				return m
			}
		}
	}
	return nil
}

// TaskAsk is what the execution waits on its lead (or, without a lead, the
// user) for (FT20-05): its blocking question, else its blockers, else a
// blocked report's blockers or summary; "" when it waits for nothing.
func TaskAsk(t TaskMeta) string {
	if q := pendingTaskQuestion(t); q != nil {
		return model.Clean(q.Question.Text)
	}
	if c := t.Coordination; c != nil {
		for _, m := range c.Messages {
			if m.Source.Retry == t.Attempts && m.Kind == "blocked" {
				return model.Clean(strings.Join(m.Blockers, "；"))
			}
		}
	}
	if r := t.Report; r != nil && r.Status == "blocked" {
		if len(r.Blockers) > 0 {
			return model.Clean(strings.Join(r.Blockers, "；"))
		}
		return model.Clean(r.Summary)
	}
	return ""
}

// TaskWaitsOnUser reports a task without a leader run that ended its round
// waiting on the user's answer (FT20-05): nobody else will answer it, so it
// is never "old" however long ago it ended (BG64-01). The page's
// bgtasks-model waitingTasks is the same rule.
func TaskWaitsOnUser(t TaskMeta) bool {
	return t.Run == "" && t.Ended() && t.Outcome == OutcomeBlocked && !t.AutoPending && t.AutoNext == "" && TaskAsk(t) != ""
}

// UnacceptedTaskResult exposes a received result for inspection, never for
// completion or scheduling. Report remains the accepted-report projection.
func UnacceptedTaskResult(t TaskMeta) *TaskMessage {
	if t.Report != nil || t.Coordination == nil || t.Coordination.Error == "" {
		return nil
	}
	for i := range t.Coordination.Messages {
		m := &t.Coordination.Messages[i]
		if m.Kind == "result" && m.Source.Retry == t.Attempts {
			return m
		}
	}
	return nil
}

func appendTaskMessage(t *TaskMeta, frame TaskFrame, source TaskSource) {
	if t.Coordination == nil {
		t.Coordination = &TaskCoordination{Messages: []TaskMessage{}}
	}
	c := t.Coordination
	unaccepted := c.Error != ""
	if unaccepted && frame.Kind != "progress" && frame.Kind != "result" {
		return
	}
	duplicateResult := frame.Kind == "result" && t.Report != nil
	for _, old := range c.Messages {
		if old.Source == source {
			return
		}
		if frame.Kind == "result" && old.Kind == "result" && old.Source.Retry == source.Retry {
			duplicateResult = true
		}
	}
	if old := c.Progress; old != nil && old.Source == source {
		return
	}
	if frame.Kind != "progress" && len(c.Messages) >= maxTaskMessages {
		if c.Error == "" {
			c.Error = "important message limit reached (128); messages retained"
		}
		return
	}
	if duplicateResult {
		if c.Error == "" {
			c.Error = "multiple result frames in one execution round"
		}
		return
	}
	if frame.Kind == "question" && pendingTaskQuestion(*t) != nil {
		c.Error = "multiple blocking questions in one execution round"
		return
	}
	c.Sequence++
	m := TaskMessage{TaskFrame: frame, Seq: c.Sequence, ID: fmt.Sprintf("%s:r%d:%d", t.ID, t.Attempts, c.Sequence), At: time.Now().UTC(), Source: source}
	previousProgress, previousFile := c.Progress, t.ReportFile
	if frame.ReportFile != "" {
		t.ReportFile = frame.ReportFile
	}
	if frame.Kind == "progress" {
		c.Progress = &m
	} else {
		c.Messages = append(c.Messages, m)
		if frame.Kind == "result" && !unaccepted {
			t.Report = frame.Report
		}
	}
	if b, err := json.MarshalIndent(t, "", "  "); err != nil || len(b) > maxTaskMeta {
		if frame.Kind == "progress" {
			c.Progress = previousProgress
		} else {
			c.Messages = c.Messages[:len(c.Messages)-1]
			if frame.Kind == "result" && !unaccepted {
				t.Report = nil
			}
		}
		t.ReportFile = previousFile
		if c.Error == "" {
			c.Error = "task metadata limit reached (1 MiB); previous messages retained"
		}
		return
	}
}

func sameTaskTeam(run, target string) (bool, error) {
	if run == target || run == "" || target == "" {
		return run == target, nil
	}
	runs, err := TeamRuns(run)
	return runs[target], err
}

// taskTeamAuth holds the calling process's kernel-backed team identity
// resolved once before acquiring any queue, task, worktree, or race lock.
// Unaffiliated callers (user terminals and loomd serve HTTP handlers) have
// scoped=false and bypass team scoping.
type taskTeamAuth struct {
	run        string
	scoped     bool
	teamLoaded bool
	team       map[string]bool
}

func callerTaskTeamAuth() (taskTeamAuth, error) {
	run, scoped, err := verifiedTaskRun(os.Getpid())
	if err != nil {
		return taskTeamAuth{}, err
	}
	return taskTeamAuth{run: run, scoped: scoped}, nil
}

func (a *taskTeamAuth) authorizeRun(kind, id, targetRun string) error {
	if a == nil || !a.scoped {
		return nil
	}
	if a.run == targetRun {
		return nil
	}
	if a.run == "" || targetRun == "" {
		return fmt.Errorf("%s %s does not belong to the caller's team", kind, model.OneLine(id))
	}
	if !a.teamLoaded {
		runs, err := TeamRuns(a.run)
		if err != nil {
			return err
		}
		a.team = runs
		a.teamLoaded = true
	}
	if !a.team[targetRun] {
		return fmt.Errorf("%s %s does not belong to the caller's team", kind, model.OneLine(id))
	}
	return nil
}

// authorizeTaskReadOnly reads id without migrating or converging it and
// verifies team membership when a.scoped is true. When unscoped, it returns
// without reading so callers keep their exact missing-target error paths.
func (a *taskTeamAuth) authorizeTaskReadOnly(id string) (TaskMeta, error) {
	if a == nil || !a.scoped {
		return TaskMeta{}, nil
	}
	target, err := ReadTaskReadOnly(id)
	if err != nil {
		return TaskMeta{}, err
	}
	if err := a.authorizeRun("task", id, target.Run); err != nil {
		return TaskMeta{}, err
	}
	return target, nil
}

func taskRunMatches(t TaskMeta, run string) error {
	ok, err := sameTaskTeam(run, t.Run)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("task %s belongs to run %q, not %q", t.ID, t.Run, run)
	}
	return nil
}

// UnacknowledgedTaskMessagesForHint inspects id read-only for CLI usage hints,
// enforcing the exact same team/caller isolation as AckTask so scoped tasks
// never see another team's message IDs while same-team runs and unaffiliated
// human terminals get an accurate copyable command.
func UnacknowledgedTaskMessagesForHint(id, run string) (pending []string, addRunFlag string, hasCoordination bool, mismatch bool, err error) {
	teamAuth, err := callerTaskTeamAuth()
	if err != nil {
		return nil, "", false, false, err
	}
	verified, err := TaskRunIdentity(os.Getpid(), run, "")
	if err != nil {
		return nil, "", false, false, err
	}
	t, err := ReadTaskReadOnly(id)
	if err != nil {
		return nil, "", false, false, err
	}
	if teamAuth.scoped || verified != "" {
		ok, serr := sameTaskTeam(verified, t.Run)
		if serr != nil {
			return nil, "", false, false, serr
		}
		if !ok {
			return nil, "", false, true, nil
		}
	} else if t.Run != "" {
		addRunFlag = t.Run
	}
	if t.Coordination == nil {
		return nil, addRunFlag, false, false, nil
	}
	for _, m := range t.Coordination.Messages {
		if m.ID != "" && m.Seq > t.Coordination.AckedThrough {
			pending = append(pending, m.ID)
		}
	}
	return pending, addRunFlag, true, false, nil
}

// AckTask confirms collection of a message identity, never acceptance of work.
// Embedding execution identity in through prevents cross-task numeric cursors.
func AckTask(id, through, run string) (TaskMeta, error) {
	cap, err := callerTaskCapReadOnly()
	if err != nil {
		return TaskMeta{}, err
	}
	verified, err := TaskRunIdentity(os.Getpid(), run, "")
	if err != nil {
		return TaskMeta{}, err
	}
	run = verified
	if cap.restricted() {
		preTarget, err := ReadTaskReadOnly(id)
		if err != nil {
			return TaskMeta{}, err
		}
		if err := taskRunMatches(preTarget, run); err != nil {
			return TaskMeta{}, err
		}
		if err := cap.checkTargetAutonomy("确认收集消息", preTarget); err != nil {
			return TaskMeta{}, err
		}
	}
	var result TaskMeta
	err = withTaskLock(id, func() error {
		t, err := ReadTask(id)
		if err != nil {
			return err
		}
		if err := taskRunMatches(t, run); err != nil {
			return err
		}
		if err := cap.checkTargetAutonomy("确认收集消息", t); err != nil {
			return err
		}
		if t.ProtocolVersion != TaskProtocolVersion || t.Coordination == nil {
			return errors.New("task does not support message acknowledgment")
		}
		var seq uint64
		for _, m := range t.Coordination.Messages {
			if m.ID == through {
				seq = m.Seq
				break
			}
		}
		if seq == 0 {
			return errors.New("unknown message identity (wrong execution or future message)")
		}
		if seq > t.Coordination.AckedThrough {
			t.Coordination.AckedThrough = seq
			if err := writeTask(t); err != nil {
				return err
			}
		}
		result = t
		return nil
	})
	return result, err
}

func AnswerTask(id, question, text, run, executable string) (TaskMeta, error) {
	verified, err := TaskRunIdentity(os.Getpid(), run, "")
	if err != nil {
		return TaskMeta{}, err
	}
	run = verified
	t, err := ReadTask(id)
	if err != nil {
		return t, err
	}
	if err := taskRunMatches(t, run); err != nil {
		return TaskMeta{}, err
	}
	return sendTask(id, text, question, executable, false)
}

type TaskEvents struct {
	ParentTaskID *string       `json:"parent_task_id"`
	Level        *int          `json:"level"`
	Depth        *int          `json:"depth"`
	ID           string        `json:"id"`
	TaskID       string        `json:"task_id"`
	Status       string        `json:"status"`
	Outcome      string        `json:"outcome"`
	Error        string        `json:"error,omitempty"`
	Messages     []TaskMessage `json:"messages"`
	Progress     *TaskMessage  `json:"progress,omitempty"`
	Cursor       uint64        `json:"cursor"`
	AckedThrough uint64        `json:"acked_through"`
}

func EventsTask(id string, after uint64, timeout time.Duration) (TaskEvents, error) {
	// An ID selects an execution, never the caller's identity. Authorize
	// before RefreshTaskContext can converge a foreign execution.
	run, scoped, err := verifiedTaskRun(os.Getpid())
	if err != nil {
		return TaskEvents{}, err
	}
	var targetRun string
	if scoped {
		target, err := ReadTaskReadOnly(id)
		if err != nil {
			return TaskEvents{}, err
		}
		targetRun = target.Run
		ok, err := sameTaskTeam(run, targetRun)
		if err != nil {
			return TaskEvents{}, err
		}
		if !ok {
			return TaskEvents{}, fmt.Errorf("task %s does not belong to the caller's team", model.OneLine(id))
		}
	}
	deadline := time.Now().Add(timeout)
	ctx := context.Background()
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	for {
		t, err := RefreshTaskContext(ctx, id)
		if ctx.Err() == context.DeadlineExceeded && errors.Is(err, ctx.Err()) {
			// Return the current cursor/ack snapshot without waiting for a
			// convergence writer after the observation budget has expired.
			t, err = ReadTask(id)
		}
		if err != nil {
			return TaskEvents{}, err
		}
		if scoped && t.Run != targetRun {
			return TaskEvents{}, errors.New("task team changed during observation")
		}
		view := TaskEvents{ParentTaskID: t.ParentTaskID, Level: t.Level, Depth: t.Level, ID: t.ID, TaskID: FamilyID(t), Status: t.Status, Outcome: t.Outcome, Messages: []TaskMessage{}}
		view.Error = t.Error
		if t.ProtocolVersion != TaskProtocolVersion {
			return view, errors.New("historical task uses an unsupported protocol; original files are retained")
		}
		if c := t.Coordination; c != nil {
			if c.Error != "" {
				view.Error = c.Error
			}
			view.Cursor, view.AckedThrough, view.Progress = c.Sequence, c.AckedThrough, c.Progress
			for _, m := range c.Messages {
				if m.Seq > after {
					view.Messages = append(view.Messages, m)
				}
			}
		}
		if after > view.Cursor {
			return view, fmt.Errorf("cursor is ahead of execution %s (cursor=%d, after=%d); for a new round, resume with --after 0", view.ID, view.Cursor, after)
		}
		if view.Cursor > after || t.Ended() || t.Outcome != OutcomeRunning || timeout == 0 {
			return view, nil
		}
		if timeout > 0 && !time.Now().Before(deadline) {
			return view, ErrWaitTimeout
		}
		time.Sleep(100 * time.Millisecond)
	}
}
