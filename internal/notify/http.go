package notify

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"loom/internal/schedule"
)

// TargetRequest is one target in PUT /api/notify/targets. Pointer fields keep
// "omitted" distinct from an explicit false/empty value: an omitted secret is
// preserved, an empty string clears it.
type TargetRequest struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Kind         string   `json:"kind"`
	URL          string   `json:"url"`
	Secret       *string  `json:"secret"`
	Events       []string `json:"events"`
	IncludeBody  *bool    `json:"includeBody"`
	OnlyWhenAway *bool    `json:"onlyWhenAway"`
	Enabled      *bool    `json:"enabled"`
}

// TargetView is the API projection: it never carries the secret.
type TargetView struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Kind         string   `json:"kind"`
	URL          string   `json:"url"`
	Events       []string `json:"events"`
	IncludeBody  bool     `json:"includeBody"`
	OnlyWhenAway bool     `json:"onlyWhenAway"`
	Enabled      bool     `json:"enabled"`
	HasSecret    bool     `json:"hasSecret"`
}

// TargetsView is GET/PUT /api/notify/targets.
type TargetsView struct {
	PublicURL string       `json:"publicUrl"`
	Targets   []TargetView `json:"targets"`
}

type putTargets struct {
	PublicURL *string          `json:"publicUrl"`
	Targets   *[]TargetRequest `json:"targets"`
}

type badRequest struct{ error }

// Register mounts the notification routes; the auth guard wraps them.
func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("PUT /api/notify/device", s.handlePutDevice)
	mux.HandleFunc("DELETE /api/notify/device", s.handleDeleteDevice)
	mux.HandleFunc("GET /api/notify/targets", s.handleTargets)
	mux.HandleFunc("PUT /api/notify/targets", s.handlePutTargets)
	mux.HandleFunc("POST /api/notify/targets/{id}/test", s.handleTest)
	mux.HandleFunc("POST /api/notify/targets/{id}/restore", s.handleRestore)
	mux.HandleFunc("GET /api/notify/status", s.handleStatus)
	mux.HandleFunc("GET /api/notify/history", s.handleHistory)
	mux.HandleFunc("POST /api/notify/history/{id}/retry", s.handleHistoryRetry)
	mux.HandleFunc("POST /api/notify/preview", s.handlePreview)
	// Test hooks never exist in a normal daemon.
	if os.Getenv("LOOM_NOTIFY_TEST_HOOK") == "1" {
		mux.HandleFunc("POST /api/notify/_test/away", s.handleTestAway)
		mux.HandleFunc("POST /api/notify/_test/present", s.handleTestPresent)
	}
}

func (s *Service) view() TargetsView {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.viewLocked()
}

func (s *Service) viewLocked() TargetsView {
	out := TargetsView{PublicURL: s.cfg.PublicURL, Targets: make([]TargetView, 0, len(s.cfg.Targets))}
	for _, t := range s.cfg.Targets {
		if isPush(t) {
			continue
		}
		out.Targets = append(out.Targets, TargetView{
			ID: t.ID, Name: t.Name, Kind: t.Kind, URL: t.URL, Events: append([]string{}, t.Events...),
			IncludeBody: t.IncludeBody, OnlyWhenAway: t.OnlyWhenAway, Enabled: t.Enabled, HasSecret: t.Secret != "",
		})
	}
	return out
}

func (s *Service) handleTargets(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.view())
}

func (s *Service) handlePutTargets(w http.ResponseWriter, r *http.Request) {
	var req putTargets
	if err := decodeBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Targets == nil {
		writeError(w, http.StatusBadRequest, "缺少 targets；整体替换目标列表时也必须显式给出（可为空数组）")
		return
	}
	v, err := s.SetTargets(req.PublicURL, *req.Targets)
	if err != nil {
		var bad badRequest
		if errors.As(err, &bad) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "保存通知目标失败："+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Service) handleTest(w http.ResponseWriter, r *http.Request) {
	res, err := s.Test(r.PathValue("id"))
	if errors.Is(err, errTargetNotFound) {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"ok": false, "status": res.Status, "code": res.Code, "error": res.Reason,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": res.Status})
}

func (s *Service) handleRestore(w http.ResponseWriter, r *http.Request) {
	v, err := s.RestoreTarget(r.PathValue("id"))
	var bad badRequest
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, v)
	case errors.Is(err, errTargetRestored):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, errTargetNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.As(err, &bad):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, "恢复通知目标失败："+err.Error())
	}
}

func (s *Service) handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.Status())
}

// handleHistory lists the persisted delivery records, newest first. The
// secret and the target address are never part of a record.
func (s *Service) handleHistory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	status := q.Get("status")
	switch status {
	case "", outboxPending, outboxSent, outboxFailed, outboxExpired:
	default:
		writeError(w, http.StatusBadRequest, "status 需要 pending、sent、failed 或 expired")
		return
	}
	limit := 100
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxHistoryLimit {
			writeError(w, http.StatusBadRequest, "limit 需要 1..500 的整数")
			return
		}
		limit = n
	}
	var before time.Time
	if v := q.Get("before"); v != "" {
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			writeError(w, http.StatusBadRequest, "before 需要 RFC3339 时间")
			return
		}
		before = t
	}
	writeJSON(w, http.StatusOK, s.History(q.Get("target"), status, limit, before))
}

// handleHistoryRetry requeues one failed or expired record. A page user asks
// for it directly; an Agent's call is a write-global capability and goes
// through the approval card (internal/argocli/protocol.go).
func (s *Service) handleHistoryRetry(w http.ResponseWriter, r *http.Request) {
	rec, err := s.Retry(r.PathValue("id"))
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, rec)
	case errors.Is(err, errHistoryNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, errHistorySent):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, "重试通知失败："+err.Error())
	}
}

func (s *Service) handleTestAway(w http.ResponseWriter, r *http.Request) {
	s.ForceAway()
	writeJSON(w, http.StatusOK, map[string]bool{"away": true})
}

func (s *Service) handleTestPresent(w http.ResponseWriter, r *http.Request) {
	s.ForcePresent()
	writeJSON(w, http.StatusOK, map[string]bool{"away": false})
}

// SetTargets replaces the whole target list atomically. Validation failures
// leave the previous configuration untouched.
func (s *Service) SetTargets(publicURL *string, reqs []TargetRequest) (TargetsView, error) {
	if len(reqs) > MaxTargets {
		return TargetsView{}, badRequest{fmt.Errorf("最多 %d 个通知目标", MaxTargets)}
	}
	// Runs last: a removed, disabled or re-pointed target drops its warning.
	defer s.healthChanged(true)
	var dones []<-chan struct{}
	// Registered before Unlock so dropped workers finish and sources start after
	// the lock is free.
	defer func() {
		waitWorkers(dones)
		s.ensureSources()
	}()
	s.mu.Lock()
	defer s.mu.Unlock()
	var v TargetsView
	var err error
	v, dones, err = s.setTargetsLocked(publicURL, reqs)
	return v, err
}

func (s *Service) setTargetsLocked(publicURL *string, reqs []TargetRequest) (TargetsView, []<-chan struct{}, error) {
	existing := map[string]Target{}
	for _, t := range s.cfg.Targets {
		existing[t.ID] = t
	}
	next := config{Version: configVersion, PublicURL: s.cfg.PublicURL, Targets: make([]Target, 0, len(reqs)), foreign: s.cfg.foreign, extra: s.cfg.extra}
	foreign := s.cfg.foreignIDs()
	if publicURL != nil {
		base := strings.TrimSpace(*publicURL)
		if err := validPublicURL(base); err != nil {
			return TargetsView{}, nil, badRequest{err}
		}
		next.PublicURL = strings.TrimRight(base, "/")
	}
	seen := map[string]bool{}
	for i, req := range reqs {
		name := strings.TrimSpace(req.Name)
		if name == "" {
			return TargetsView{}, nil, badRequest{fmt.Errorf("第 %d 个目标缺少名称", i+1)}
		}
		if len([]rune(name)) > maxName {
			return TargetsView{}, nil, badRequest{fmt.Errorf("第 %d 个目标的名称过长（上限 %d 字符）", i+1, maxName)}
		}
		if req.Kind != KindLark && req.Kind != KindJSON {
			return TargetsView{}, nil, badRequest{fmt.Errorf("第 %d 个目标的类型必须是 lark 或 json", i+1)}
		}
		rawURL := strings.TrimSpace(req.URL)
		if err := validTargetURL(rawURL); err != nil {
			return TargetsView{}, nil, badRequest{fmt.Errorf("第 %d 个目标：%w", i+1, err)}
		}
		old, isOld := existing[req.ID]
		id := req.ID
		if id == "" {
			id = newID()
			if id == "" {
				return TargetsView{}, nil, errors.New("无法生成目标 id")
			}
		} else if !validID(id) {
			return TargetsView{}, nil, badRequest{fmt.Errorf("目标 id %q 无效", id)}
		}
		if seen[id] {
			return TargetsView{}, nil, badRequest{fmt.Errorf("目标 id %q 重复", id)}
		}
		if foreign[id] {
			return TargetsView{}, nil, badRequest{fmt.Errorf("目标 id %q 属于更新版本的 Argo 写入的目标，换一个 id", id)}
		}
		seen[id] = true
		if isPush(old) {
			return TargetsView{}, nil, badRequest{errors.New("手机通知由设备注册接口管理")}
		}
		events := req.Events
		if events == nil {
			if !isOld {
				return TargetsView{}, nil, badRequest{fmt.Errorf("第 %d 个目标没有选择事件", i+1)}
			}
			events = old.Events
		}
		var newer []string // events a newer build added: kept, whatever the page sent
		if isOld {
			for _, e := range old.Events {
				if !knownEvent(e) {
					newer = append(newer, e)
				}
			}
		}
		if err := validateEvents(events, newer...); err != nil {
			return TargetsView{}, nil, badRequest{fmt.Errorf("第 %d 个目标：%w", i+1, err)}
		}
		t := Target{ID: id, Name: name, Kind: req.Kind, URL: rawURL, Events: append([]string{}, events...)}
		for _, e := range newer {
			if !slices.Contains(t.Events, e) {
				t.Events = append(t.Events, e)
			}
		}
		if isOld {
			t.extra = old.extra
		}
		if req.Secret != nil {
			if len(*req.Secret) > maxSecret {
				return TargetsView{}, nil, badRequest{fmt.Errorf("第 %d 个目标的密文过长（上限 %d 字节）", i+1, maxSecret)}
			}
			t.Secret = *req.Secret
		} else if isOld {
			t.Secret = old.Secret
		}
		if req.IncludeBody != nil {
			t.IncludeBody = *req.IncludeBody
		} else if isOld {
			t.IncludeBody = old.IncludeBody
		}
		if req.OnlyWhenAway != nil {
			t.OnlyWhenAway = *req.OnlyWhenAway
		} else if isOld {
			t.OnlyWhenAway = old.OnlyWhenAway
		} else {
			t.OnlyWhenAway = true // documented default: only when away
		}
		if req.Enabled != nil {
			t.Enabled = *req.Enabled
		} else if isOld {
			t.Enabled = old.Enabled
		} else {
			t.Enabled = true
		}
		next.Targets = append(next.Targets, t)
	}
	for _, t := range s.cfg.Targets {
		if isPush(t) {
			next.Targets = append(next.Targets, t)
		}
	}
	if err := s.flushOutbox(); err != nil {
		return TargetsView{}, nil, err
	}
	if err := writeConfig(s.opts.ConfigFile, next); err != nil {
		return TargetsView{}, nil, err
	}
	prev := s.cfg.Targets
	s.cfg = next
	var persistErrors []error
	keep := map[string]bool{}
	for _, t := range next.Targets {
		keep[t.ID] = true
		if old, ok := existing[t.ID]; ok && (deliveryKey(old) != deliveryKey(t) || old.Enabled != t.Enabled) {
			if rt := s.runtime[t.ID]; rt != nil {
				rt.mu.Lock()
				rt.fails, rt.failKey = 0, ""
				if err := s.persistTarget(t, rt, rt.attempts); err != nil {
					persistErrors = append(persistErrors, err)
				}
				rt.mu.Unlock()
			}
		}
		rt := s.runtime[t.ID]
		if rt == nil {
			rt = &targetRuntime{}
			s.runtime[t.ID] = rt
		}
		if rt.stop == nil || rt.wake == nil {
			s.startWorkerLocked(t.ID)
		} else {
			select {
			case rt.wake <- struct{}{}:
			default:
			}
		}
	}
	now := s.now()
	for id, d := range s.removed {
		if !now.Before(d.until) {
			delete(s.removed, id)
		}
	}
	for i, t := range prev {
		if !keep[t.ID] {
			s.removed[t.ID] = removedTarget{t: t, index: i, until: now.Add(schedule.UndoWindow)}
		}
	}
	dones, err := s.droppedTargetsLocked(keep)
	if err != nil {
		persistErrors = append(persistErrors, err)
	}
	v := s.viewLocked()
	return v, dones, errors.Join(persistErrors...)
}

// droppedTargetsLocked stops the workers of removed targets and forgets
// their records and last result. The removed target id may be reused by a
// later target, and a host must never replay an old message to a new
// destination that merely occupies the same id. The caller holds s.mu and
// must wait on the returned done channels only after releasing s.mu (and never
// from inside a stopped worker goroutine).
func (s *Service) droppedTargetsLocked(keep map[string]bool) ([]<-chan struct{}, error) {
	foreign := s.cfg.foreignIDs()
	drop := false
	var err error
	s.outboxMu.Lock()
	kept := s.outbox.Records[:0]
	for _, r := range s.outbox.Records {
		if keep[r.Target] || foreign[r.Target] {
			kept = append(kept, r)
		} else {
			drop = true
		}
	}
	s.outbox.Records = kept
	for id := range s.outbox.Targets {
		if !keep[id] && !foreign[id] {
			delete(s.outbox.Targets, id)
			drop = true
		}
	}
	if drop {
		err = s.persistOutboxLocked()
	}
	s.outboxMu.Unlock()
	var dones []<-chan struct{}
	for id := range s.runtime {
		if !keep[id] {
			if done := s.stopWorkerLocked(id); done != nil {
				dones = append(dones, done)
			}
			delete(s.runtime, id)
		}
	}
	if err != nil {
		s.wakeAllTargetsLocked()
	}
	return dones, err
}

// removedTarget is one target a PUT dropped, kept for 撤销 until until.
type removedTarget struct {
	t     Target
	index int
	until time.Time
}

// RestoreTarget undoes the removal of id within schedule.UndoWindow (the
// page's undo toast pauses while hovered, so the window outlives it): the
// target returns at its old place with its id, settings and secret. Its
// delivery history starts empty.
func (s *Service) RestoreTarget(id string) (TargetsView, error) {
	s.mu.Lock()
	defer s.ensureSources()
	defer s.mu.Unlock()
	for _, t := range s.cfg.Targets {
		if t.ID == id {
			return TargetsView{}, errTargetRestored
		}
	}
	d, ok := s.removed[id]
	if !ok || !s.now().Before(d.until) {
		delete(s.removed, id)
		return TargetsView{}, fmt.Errorf("%w：已超过撤销时间", errTargetNotFound)
	}
	webhooks := 0
	for _, t := range s.cfg.Targets {
		if !isPush(t) {
			webhooks++
		}
	}
	if webhooks >= MaxTargets {
		return TargetsView{}, badRequest{fmt.Errorf("最多 %d 个通知目标，先删掉一个再撤销", MaxTargets)}
	}
	next := s.cfg
	next.Version = configVersion
	next.Targets = slices.Insert(slices.Clone(s.cfg.Targets), min(d.index, len(s.cfg.Targets)), d.t)
	if err := s.flushOutbox(); err != nil {
		return TargetsView{}, err
	}
	if err := writeConfig(s.opts.ConfigFile, next); err != nil {
		return TargetsView{}, err
	}
	s.cfg = next
	delete(s.removed, id)
	s.runtime[id] = &targetRuntime{}
	s.startWorkerLocked(id)
	return s.viewLocked(), nil
}

func decodeBody(r *http.Request, out any) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20+1))
	if err != nil {
		return errors.New("读取请求失败")
	}
	if len(body) > 1<<20 {
		return errors.New("请求太大")
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("请求 JSON 无效：%v", err)
	}
	if dec.Decode(&struct{}{}) != io.EOF {
		return errors.New("请求只能包含一个 JSON 值")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// TargetOptions is a target without its address and secret: the part the
// configuration export carries (FT28-01). Kind and name identify it.
type TargetOptions struct {
	Name         string   `json:"name"`
	Kind         string   `json:"kind"`
	Events       []string `json:"events"`
	IncludeBody  bool     `json:"includeBody"`
	OnlyWhenAway bool     `json:"onlyWhenAway"`
	Enabled      bool     `json:"enabled"`
}

// ConfigFile is notify.json (the configuration import backs it up first).
func (s *Service) ConfigFile() string { return s.opts.ConfigFile }

// ExportTargetOptions lists every target's options, in order.
func (s *Service) ExportTargetOptions() []TargetOptions {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]TargetOptions, 0, len(s.cfg.Targets))
	for _, t := range s.cfg.Targets {
		if isPush(t) {
			continue
		}
		out = append(out, TargetOptions{Name: t.Name, Kind: t.Kind, Events: append([]string{}, t.Events...),
			IncludeBody: t.IncludeBody, OnlyWhenAway: t.OnlyWhenAway, Enabled: t.Enabled})
	}
	return out
}

// ImportTargetOptions applies options to the existing targets of the same
// kind and name, keeping their address and secret, in one atomic write under
// the same lock as SetTargets. A target this host does not have is an error:
// it cannot be created without its address.
func (s *Service) ImportTargetOptions(in []TargetOptions) error {
	var dones []<-chan struct{}
	defer func() {
		waitWorkers(dones)
		s.ensureSources()
	}()
	s.mu.Lock()
	defer s.mu.Unlock()
	reqs := make([]TargetRequest, 0, len(s.cfg.Targets))
	for _, t := range s.cfg.Targets {
		if isPush(t) {
			continue
		}
		reqs = append(reqs, TargetRequest{ID: t.ID, Name: t.Name, Kind: t.Kind, URL: t.URL, Events: t.Events,
			IncludeBody: &t.IncludeBody, OnlyWhenAway: &t.OnlyWhenAway, Enabled: &t.Enabled})
	}
	for _, o := range in {
		i := 0
		for i < len(reqs) && (reqs[i].Kind != o.Kind || reqs[i].Name != o.Name) {
			i++
		}
		if i == len(reqs) {
			return badRequest{fmt.Errorf("这台主机没有通知目标「%s」", o.Name)}
		}
		o := o
		reqs[i].Events = o.Events
		reqs[i].IncludeBody, reqs[i].OnlyWhenAway, reqs[i].Enabled = &o.IncludeBody, &o.OnlyWhenAway, &o.Enabled
	}
	var err error
	_, dones, err = s.setTargetsLocked(nil, reqs)
	return err
}

// ValidateEvents is the event-list check SetTargets applies.
func ValidateEvents(events []string) error { return validateEvents(events) }
