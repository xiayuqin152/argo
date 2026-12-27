package phone

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"sort"
	"time"

	"loom/internal/auth"

	"loom/internal/channel"
	"loom/internal/control"
	"loom/internal/statefile"
	"loom/internal/toolsettings"
)

// The user's takeover of a phone (PM-04), the same model as the browser's:
// the pane's 「接管」 button or the user's first input on the picture takes
// the phone over, and until it is handed back the Agent's input tools are
// refused while screenshots and the UI tree still answer, so the Agent can
// see what the user did. The automatic hand-back follows the browser's UD-04
// rule: the user left the pane (another pane or tab got the focus, the pane
// was hidden or closed) and has not touched the phone for 5 minutes, or the
// Agent asks for it while the user has not touched it for 5 minutes. A phone
// the user is using (input within 5 minutes, pane focused) is never handed back.

// takeoverIdle is UD-04's 5 minutes.
const takeoverIdle = 5 * time.Minute

// takeoverHardIdle bounds a control session whose page/device disappeared
// without an away/release event. The channel has no track-devices lifecycle
// feed, so physical unplug has no immediate event either; input refreshes this.
const takeoverHardIdle = 30 * time.Minute

// TakeoverStatus is the read-only hand-back view attached to every phone.
// HandbackInSec is when an Agent's next input may take an idle phone back;
// new user input restarts that countdown.
type TakeoverStatus struct {
	Active        bool `json:"active"`
	IdleSec       int  `json:"idleSec"`
	HandbackInSec int  `json:"handbackInSec"`
}

const (
	takeoverSourceInput    = "pane_input"
	takeoverSourceButton   = "takeover_button"
	takeoverSourceRestored = "restored"
	takeoverHandback       = "在手机窗格点「交还」"
)

// takeoverRefusal is the structured Details of a refused Agent input.
type takeoverRefusal struct {
	TakeoverStatus
	Source   string `json:"source"`
	Handback string `json:"handback"`
}

// AgentWait is one managed Agent waiting for this takeover, projected through
// the server's existing waiting/attention category. Message has no device data.
type AgentWait struct {
	ID      string
	Run     string
	Message string
	Started time.Time
}

func takeoverSourceText(source string) string {
	switch source {
	case takeoverSourceInput:
		return "手机窗格输入"
	case takeoverSourceButton:
		return "手机窗格「接管」按钮"
	case takeoverSourceRestored:
		return "手机窗格（服务重启后恢复的接管）"
	}
	return "手机窗格"
}

func takeoverTimes(t *takeover, now time.Time) (idleSec, handbackInSec int) {
	idle := now.Sub(t.lastInput)
	if idle < 0 {
		idle = 0
	}
	remaining := takeoverIdle - idle
	if remaining < 0 {
		remaining = 0
	}
	// Round the visible retry delay up: 0 means an Agent input can take the
	// phone back now, never while it is still refused.
	return int(idle / time.Second), int((remaining + time.Second - 1) / time.Second)
}

func currentTakeover(t *takeover, now time.Time) takeoverRefusal {
	idleSec, handbackInSec := takeoverTimes(t, now)
	return takeoverRefusal{
		TakeoverStatus: TakeoverStatus{Active: true, IdleSec: idleSec, HandbackInSec: handbackInSec},
		Source:         t.source,
		Handback:       takeoverHandback,
	}
}

func takeoverErrorText(r takeoverRefusal) string {
	return fmt.Sprintf("用户正在手动操作这台手机（接管来源：%s）；最近一次输入距今 %s，预计 %s后自动交还。请等待后重试，不要让用户重启或重新连接；用户可%s立即交还。",
		takeoverSourceText(r.Source), waitText(time.Duration(r.IdleSec)*time.Second), waitText(time.Duration(r.HandbackInSec)*time.Second), r.Handback)
}

func takeoverWaitText(r takeoverRefusal) string {
	return fmt.Sprintf("你在手动操作手机（接管来源：%s）；最近一次输入距今 %s，预计 %s后自动交还；%s可立即交还。",
		takeoverSourceText(r.Source), waitText(time.Duration(r.IdleSec)*time.Second), waitText(time.Duration(r.HandbackInSec)*time.Second), r.Handback)
}

// takeoversKind is phone/takeovers.json (D68, FT157-02): the serials the user
// holds, so a serve restart does not give a phone back to an Agent.
var takeoversKind = statefile.Register(statefile.Kind{
	Text: statefile.NoText,
	Name: "phone-takeovers", Class: "phone", Label: "手机接管记录",
	Root: statefile.StateRoot, Glob: "phone/takeovers.json", Current: 1, Legacy: 1,
})

type savedTakeovers struct {
	Version   int             `json:"version"`
	Takeovers []savedTakeover `json:"takeovers"`
}

type savedTakeover struct {
	Serial string `json:"serial"`
}

func (s *Service) takeoversFile() string {
	if s.StateDir == "" {
		return ""
	}
	return filepath.Join(s.StateDir, "phone", "takeovers.json")
}

// LoadTakeovers eagerly reads persisted takeovers from StateDir and reconciles
// Mac control state. Safe to call multiple times or concurrently.
func (s *Service) LoadTakeovers() {
	s.ensureTakesLoaded()
}

// ensureTakesLoaded loads persisted takeovers once outside takeMu so disk I/O
// and Mac control reconciliation never block pure in-memory readers.
func (s *Service) ensureTakesLoaded() {
	if s.takesLoaded.Load() {
		return
	}
	var restored bool
	s.saveMu.Lock()
	if !s.takesLoaded.Load() {
		restored = s.loadTakesUnderSaveMu()
		s.takesLoaded.Store(true)
	}
	s.saveMu.Unlock()
	if restored {
		s.syncControl()
	}
}

// loadTakesUnderSaveMu reads the saved takeovers file outside takeMu, then
// populates in-memory state under takeMu. A restored takeover counts as left
// (no pane has the focus yet): it goes back 5 minutes later unless the user
// comes back to it. Caller holds saveMu.
func (s *Service) loadTakesUnderSaveMu() bool {
	path := s.takeoversFile()
	if path == "" {
		return false
	}
	doc, err := takeoversKind.Load(path)
	if err != nil || doc.Data == nil {
		if err != nil {
			log.Printf("phone: 读取接管记录：%v", err)
		}
		return false
	}
	var saved savedTakeovers
	if err := json.Unmarshal(doc.Data, &saved); err != nil {
		if _, qerr := takeoversKind.Reject(path, doc, err); qerr != nil {
			log.Printf("phone: 隔离损坏的接管记录失败：%v", qerr)
		}
		return false
	}
	s.takeMu.Lock()
	defer s.takeMu.Unlock()
	if s.takes == nil {
		s.takes = map[string]*takeover{}
	}
	now := s.clock()
	restored := false
	for _, e := range saved.Takeovers {
		if e.Serial != "" && !channel.ValidSerial(e.Serial) {
			continue
		}
		if _, exists := s.takes[e.Serial]; exists {
			continue
		}
		t := &takeover{lastInput: now, awayAt: now, source: takeoverSourceRestored, owners: map[string]bool{"": true}}
		s.takes[e.Serial] = t
		s.armLocked(e.Serial, t)
		s.armHardLocked(e.Serial, t)
		restored = true
	}
	return restored
}

// saveTakes writes the current takeovers under saveMu while snapshotting
// serials under takeMu. A failed write is logged and changes nothing in this
// serve: the takeover holds, the next write repairs the file.
func (s *Service) saveTakes() {
	path := s.takeoversFile()
	if path == "" {
		return
	}
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	s.takeMu.Lock()
	serials := make([]string, 0, len(s.takes))
	for serial := range s.takes {
		serials = append(serials, serial)
	}
	s.takeMu.Unlock()

	sort.Strings(serials)
	out := savedTakeovers{Version: takeoversKind.Current, Takeovers: make([]savedTakeover, len(serials))}
	for i, serial := range serials {
		out.Takeovers[i] = savedTakeover{Serial: serial}
	}
	if err := takeoversKind.Write(path, out); err != nil {
		log.Printf("phone: 保存接管记录：%v", err)
	}
}

type takeover struct {
	lastInput  time.Time
	awayAt     time.Time // zero while a pane showing the phone has the focus
	source     string
	waiting    bool // an Agent asked while the user was still using it
	waitingRun string
	waitingID  string
	waitingAt  time.Time
	timer      *time.Timer
	hardTimer  *time.Timer // last-input + takeoverHardIdle, independent of away
	owners     map[string]bool
}

// syncControl publishes per-owner transitions under controlMu while
// snapshotting live owners under takeMu. Releasing one phone or one page
// cannot drop another owner or another device's hold, and s.Control runs
// outside takeMu so a slow Mac WebSocket never stalls in-memory readers.
func (s *Service) syncControl() {
	s.controlMu.Lock()
	defer s.controlMu.Unlock()

	s.takeMu.Lock()
	next := make(map[string]bool)
	for _, t := range s.takes {
		for owner := range t.owners {
			next[owner] = true
		}
	}
	s.takeMu.Unlock()

	if s.controlOn == nil {
		s.controlOn = map[string]bool{}
	}
	var off []string
	for owner := range s.controlOn {
		if !next[owner] {
			off = append(off, owner)
		}
	}
	sort.Strings(off)
	for _, owner := range off {
		delete(s.controlOn, owner)
		if s.Control != nil {
			s.Control(owner, false)
		}
	}
	var on []string
	for owner := range next {
		if !s.controlOn[owner] {
			on = append(on, owner)
		}
	}
	sort.Strings(on)
	for _, owner := range on {
		s.controlOn[owner] = true
		if s.Control != nil {
			s.Control(owner, true)
		}
	}
}

// takeoverDue is the hand-back rule. agentAsks is true when an Agent input
// tool wants the phone now.
func takeoverDue(t *takeover, now time.Time, agentAsks bool) bool {
	idle := now.Sub(t.lastInput) >= takeoverIdle
	if agentAsks && idle {
		return true
	}
	if t.awayAt.IsZero() {
		return false
	}
	since := t.awayAt
	if t.lastInput.After(since) {
		since = t.lastInput
	}
	return now.Sub(since) >= takeoverIdle
}

// agentInput are the tools the takeover pauses; screenshot, ui_tree,
// devices and logcat only read.
func agentInput(op string) bool {
	switch op {
	case "tap", "swipe", "text", "key", "install", "shell":
		return true
	}
	return false
}

// sameDevice: a serial-less call (or pane) means the default device, which is
// the only one when adb accepts a serial-less call at all.
func sameDevice(a, b string) bool { return a == "" || b == "" || a == b }

func (s *Service) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// agentDo runs one Agent tool call, unless the user has the phone.
func (s *Service) agentDo(ctx context.Context, p Request) (any, error) {
	if !agentInput(p.Op) {
		return s.do(ctx, p)
	}
	// A bad argument is reported as such, whoever has the phone; a refused
	// input does not open the channel (no Mac card for it).
	if err := validate(p); err != nil {
		return nil, err
	}
	caller := control.CallerFromContext(ctx)
	if err := s.agentMayUse(p.Serial, caller); err != nil {
		return nil, err
	}
	socket, err := s.socket(ctx)
	if err != nil {
		return nil, err
	}
	// The open may have waited for a Mac card for minutes; a user who took the
	// phone over meanwhile is not hit by the Agent's stale input (BG486-01).
	if err := s.agentMayUse(p.Serial, caller); err != nil {
		return nil, err
	}
	return s.run(ctx, socket, p)
}

// agentMayUse applies the hand-back rule for an Agent that wants to act on
// serial: an idle takeover goes back to the Agent, a busy one refuses it and
// tells the pane and the existing attention view that the Agent is waiting.
func (s *Service) agentMayUse(serial string, caller control.Caller) error {
	s.ensureTakesLoaded()
	s.takeMu.Lock()
	now := s.clock()
	var busy []string
	anyReleased := false
	attentionChanged := false
	for key, t := range s.takes {
		if !sameDevice(key, serial) {
			continue
		}
		if takeoverDue(t, now, true) {
			hadWait, released := s.releaseLocked(key)
			if released {
				anyReleased = true
			}
			if hadWait {
				attentionChanged = true
			}
			continue
		}
		busy = append(busy, key)
		t.waiting = true
		// One attention identity per takeover and managed Agent. Further refused
		// calls update neither Started nor the notification identity.
		if caller.Run != "" && t.waitingRun == "" {
			s.waitSeq++
			t.waitingRun = caller.Run
			t.waitingID = fmt.Sprintf("phone-wait-%d", s.waitSeq)
			t.waitingAt = now
			attentionChanged = true
		}
	}
	sort.Strings(busy)
	var refusal takeoverRefusal
	if len(busy) > 0 {
		refusal = currentTakeover(s.takes[busy[0]], now)
	}
	s.takeMu.Unlock()
	if anyReleased {
		s.saveTakes()
		s.syncControl()
	}
	if attentionChanged {
		s.waitingChanged()
	}
	if len(busy) == 0 {
		return nil
	}
	// A serial-less call can match a default and an explicit hold. Pick
	// deterministically; the read-only device view reports the latest hand-back.
	details, err := json.Marshal(refusal)
	if err != nil {
		return fmt.Errorf("生成手机接管错误详情：%w", err)
	}
	return &control.Error{Msg: takeoverErrorText(refusal), Code: control.CodeFailed, Details: details}
}

func (s *Service) waitingChanged() {
	if s.OnWaitingChange != nil {
		s.OnWaitingChange()
	}
}

// AgentWaits lists the managed run's current phone hand-back waits. The text
// follows the same clock as refusals; IDs stay stable until hand-back.
// Pure in-memory read so polling under server run locks never stalls on I/O.
func (s *Service) AgentWaits(run string) []AgentWait {
	if run == "" {
		return nil
	}
	s.takeMu.Lock()
	defer s.takeMu.Unlock()
	now := s.clock()
	keys := make([]string, 0, len(s.takes))
	for key := range s.takes {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var out []AgentWait
	for _, key := range keys {
		t := s.takes[key]
		if t.waitingRun != run {
			continue
		}
		out = append(out, AgentWait{ID: t.waitingID, Run: run, Message: takeoverWaitText(currentTakeover(t, now)), Started: t.waitingAt})
	}
	return out
}

// deviceTakeovers takes one read-only snapshot for a device list. If both a
// default and an explicit hold match, the later hand-back is the useful one.
func (s *Service) deviceTakeovers(serials []string) map[string]TakeoverStatus {
	s.ensureTakesLoaded()
	s.takeMu.Lock()
	defer s.takeMu.Unlock()
	now := s.clock()
	out := make(map[string]TakeoverStatus, len(serials))
	for _, serial := range serials {
		status := TakeoverStatus{}
		for key, t := range s.takes {
			if !sameDevice(key, serial) {
				continue
			}
			current := currentTakeover(t, now).TakeoverStatus
			if !status.Active || current.HandbackInSec > status.HandbackInSec {
				status = current
			}
		}
		out[serial] = status
	}
	return out
}

// userInput is a non-cookie API client's input. userInputOwner additionally
// attributes the hold to the browser session that produced it.
func (s *Service) userInput(serial string) { s.userInputOwner(serial, "") }

func (s *Service) userInputOwner(serial, owner string) {
	s.ensureTakesLoaded()
	s.takeMu.Lock()
	fresh, ownerAdded := s.takeLocked(serial, owner, takeoverSourceInput)
	s.takeMu.Unlock()
	if fresh {
		s.saveTakes()
	}
	if ownerAdded {
		s.syncControl()
	}
}

func (s *Service) takeLocked(serial, owner, source string) (fresh, ownerAdded bool) {
	if s.takes == nil {
		s.takes = map[string]*takeover{}
	}
	t := s.takes[serial]
	fresh = t == nil
	if fresh {
		t = &takeover{owners: map[string]bool{}}
		s.takes[serial] = t
	}
	if t.owners == nil {
		t.owners = map[string]bool{}
	}
	if !t.owners[owner] {
		t.owners[owner] = true
		ownerAdded = true
	}
	t.lastInput = s.clock()
	t.source = source
	t.awayAt = time.Time{}
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	if t.hardTimer != nil {
		t.hardTimer.Stop()
		t.hardTimer = nil
	}
	s.armHardLocked(serial, t)
	return fresh, ownerAdded
}

func (s *Service) releaseLocked(serial string) (hadWait, released bool) {
	t := s.takes[serial]
	if t == nil {
		return false, false
	}
	if t.timer != nil {
		t.timer.Stop()
	}
	if t.hardTimer != nil {
		t.hardTimer.Stop()
	}
	delete(s.takes, serial)
	return t.waitingRun != "", true
}

func (s *Service) release(serial string) {
	s.ensureTakesLoaded()
	s.takeMu.Lock()
	anyReleased := false
	attentionChanged := false
	for key := range s.takes {
		if !sameDevice(key, serial) {
			continue
		}
		hadWait, released := s.releaseLocked(key)
		if released {
			anyReleased = true
		}
		if hadWait {
			attentionChanged = true
		}
	}
	s.takeMu.Unlock()
	if anyReleased {
		s.saveTakes()
		s.syncControl()
	}
	if attentionChanged {
		s.waitingChanged()
	}
}

func (s *Service) releaseAllTakeovers() {
	s.ensureTakesLoaded()
	s.takeMu.Lock()
	anyReleased := false
	attentionChanged := false
	for serial := range s.takes {
		hadWait, released := s.releaseLocked(serial)
		if released {
			anyReleased = true
		}
		if hadWait {
			attentionChanged = true
		}
	}
	s.takeMu.Unlock()
	if anyReleased {
		s.saveTakes()
		s.syncControl()
	}
	if attentionChanged {
		s.waitingChanged()
	}
}

// away marks that no pane showing serial has the focus any more (or that one
// has it again), and arms the hand-back for 5 minutes after the later of the
// last input and leaving.
func (s *Service) away(serial string, away bool) {
	s.ensureTakesLoaded()
	s.takeMu.Lock()
	defer s.takeMu.Unlock()
	now := s.clock()
	for key, t := range s.takes {
		if !sameDevice(key, serial) {
			continue
		}
		if t.timer != nil {
			t.timer.Stop()
			t.timer = nil
		}
		if !away {
			t.awayAt = time.Time{}
			continue
		}
		if t.awayAt.IsZero() {
			t.awayAt = now
		}
		s.armLocked(key, t)
	}
}

// armLocked starts the hand-back timer for the rest of the 5 minutes since
// the later of the last input and leaving.
func (s *Service) armLocked(serial string, t *takeover) {
	since := t.awayAt
	if t.lastInput.After(since) {
		since = t.lastInput
	}
	wait := takeoverIdle - s.clock().Sub(since)
	if wait < 0 {
		wait = 0
	}
	after := s.after
	if after == nil {
		after = time.AfterFunc
	}
	t.timer = after(wait, func() { s.expireTakeover(serial) })
}

// armHardLocked bounds the no-event case independently of the away timer.
// The callback is injectable separately so existing away-timing tests keep one clock.
func (s *Service) armHardLocked(serial string, t *takeover) {
	wait := takeoverHardIdle - s.clock().Sub(t.lastInput)
	if wait < 0 {
		wait = 0
	}
	after := s.afterHard
	if after == nil {
		after = time.AfterFunc
	}
	t.hardTimer = after(wait, func() { s.expireTakeoverHard(serial) })
}

func (s *Service) expireTakeoverHard(serial string) {
	s.ensureTakesLoaded()
	s.takeMu.Lock()
	var hadWait, released bool
	if t := s.takes[serial]; t != nil && s.clock().Sub(t.lastInput) >= takeoverHardIdle {
		hadWait, released = s.releaseLocked(serial)
	}
	s.takeMu.Unlock()
	if released {
		s.saveTakes()
		s.syncControl()
	}
	if hadWait {
		s.waitingChanged()
	}
}

// expireTakeover is the away timer: hand back if the rule still says so.
func (s *Service) expireTakeover(serial string) {
	s.ensureTakesLoaded()
	s.takeMu.Lock()
	var hadWait, released bool
	if t := s.takes[serial]; t != nil && takeoverDue(t, s.clock(), false) {
		hadWait, released = s.releaseLocked(serial)
	}
	s.takeMu.Unlock()
	if released {
		s.saveTakes()
		s.syncControl()
	}
	if hadWait {
		s.waitingChanged()
	}
}

// handleTakeover is the pane's 「接管」/「交还」 and focus reports:
// POST /api/phone/takeover {serial, action: take|release|away|back}.
func pageControlOwner(r *http.Request) string {
	cookie, err := r.Cookie(auth.CookieName(r.Host))
	if err != nil {
		return ""
	}
	return cookie.Value
}

func (s *Service) handleTakeover(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Serial string `json:"serial"`
		Action string `json:"action"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&body); err != nil {
		actionError(w, http.StatusBadRequest, usage("参数不是合法的 JSON"))
		return
	}
	if body.Serial != "" && !channel.ValidSerial(body.Serial) {
		actionError(w, http.StatusBadRequest, usage("设备序列号无效：%q", body.Serial))
		return
	}
	switch body.Action {
	case "take":
		s.ensureTakesLoaded()
		owner := pageControlOwner(r)
		s.takeMu.Lock()
		fresh, ownerAdded := s.takeLocked(body.Serial, owner, takeoverSourceButton)
		s.takeMu.Unlock()
		if fresh {
			s.saveTakes()
		}
		if ownerAdded {
			s.syncControl()
		}
	case "release":
		s.release(body.Serial)
	case "away", "back":
		s.away(body.Serial, body.Action == "away")
	default:
		actionError(w, http.StatusBadRequest, usage("action 应为 take、release、away 或 back"))
		return
	}
	s.takeMu.Lock()
	active := false
	agentWaiting := false
	for key, t := range s.takes {
		if !sameDevice(key, body.Serial) {
			continue
		}
		active = true
		if t.waiting {
			agentWaiting = true
		}
	}
	out := map[string]any{"serial": body.Serial, "active": active, "agentWaiting": agentWaiting}
	s.takeMu.Unlock()
	toolsettings.JSON(w, out)
}

// handleDisable is Settings › 手机 「关闭手机通道」 (PM-10): every phone
// channel (adb and its forwards, hdc, usbmux), the same set the Mac menu's
// 「关闭 X 的手机通道」 closes (BG72-03).
func (s *Service) handleDisable(w http.ResponseWriter, r *http.Request) {
	if s.Channels == nil {
		actionError(w, http.StatusServiceUnavailable, disconnected("手机通道"))
		return
	}
	if err := s.Channels.DisableDevices(r.Context()); err != nil {
		actionError(w, actionStatus(err), err)
		return
	}
	s.releaseAllTakeovers()
	toolsettings.JSON(w, map[string]any{"ok": true})
}
