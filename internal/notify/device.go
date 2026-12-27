package notify

import (
	"errors"
	"net/http"
	"strings"
)

const KindAPNS = "apns"
const maxPushDevices = 32

// PushDevice is private delivery state in notify.json, not an API projection.
type PushDevice struct {
	// statefile:discard-safe notify: Older writers retain kind=apns targets verbatim as foreign targets, including this member.
	DeviceID string `json:"deviceID"`
	// statefile:discard-safe notify: Older writers retain kind=apns targets verbatim as foreign targets, including this member.
	HostID string `json:"hostID"`
	// statefile:discard-safe notify: Older writers retain kind=apns targets verbatim as foreign targets, including this member.
	RegistrationID string `json:"registrationID"`
	// statefile:discard-safe notify: Older writers retain kind=apns targets verbatim as foreign targets, including this member.
	Token string `json:"token"`
	// statefile:discard-safe notify: Older writers retain kind=apns targets verbatim as foreign targets, including this member.
	Environment string `json:"environment"`
	// statefile:discard-safe notify: Older writers retain kind=apns targets verbatim as foreign targets, including this member.
	Topic string `json:"topic"`
}

var pushEvents = []string{EventAgentQuestion, EventAgentError, EventAgentDone, EventAgentStuck, EventAgentBudget}

func validHostID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i, c := range id {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

func validPush(t Target) error {
	d := t.Push
	if d == nil || !validID(d.DeviceID) || !validHostID(d.HostID) || !validID(d.RegistrationID) ||
		!apnsToken(d.Token) || !apnsEnvironment(d.Environment) || !apnsTopic(d.Topic) || t.URL != "" || t.Secret != "" {
		return errors.New("APNs 设备注册无效")
	}
	return nil
}

func (s *Service) authenticatePush(w http.ResponseWriter, r *http.Request) (string, bool) {
	w.Header().Set("Cache-Control", "no-store")
	id, token := r.Header.Get("X-Argo-Device-ID"), r.Header.Get("X-Argo-Device-Token")
	if !validID(id) || token == "" || len(token) > 512 || s.opts.VerifyDevice == nil {
		writeError(w, 403, "设备凭证无效")
		return "", false
	}
	ok, err := s.opts.VerifyDevice(id, token)
	if err != nil {
		writeError(w, 503, "读取配对设备失败")
		return "", false
	}
	if !ok {
		writeError(w, 403, "设备凭证无效")
		return "", false
	}
	return id, true
}

func (s *Service) handlePutDevice(w http.ResponseWriter, r *http.Request) {
	id, ok := s.authenticatePush(w, r)
	if !ok {
		return
	}
	if s.opts.APNS == nil {
		writeError(w, 503, "此主机尚未配置 APNs")
		return
	}
	var req struct {
		Token       string `json:"token"`
		Environment string `json:"environment"`
		Topic       string `json:"topic"`
		HostID      string `json:"hostID"`
	}
	if decodeBody(r, &req) != nil || !apnsToken(req.Token) || !validHostID(req.HostID) ||
		req.Environment != s.opts.APNS.cfg.Environment || req.Topic != s.opts.APNS.cfg.Topic {
		writeError(w, 400, "token/hostID 无效，或 environment/topic 与主机配置不匹配")
		return
	}
	d := PushDevice{DeviceID: id, HostID: strings.ToLower(req.HostID), Token: normalizedPushToken(req.Token), Environment: req.Environment, Topic: req.Topic}
	s.mu.Lock()
	var old Target
	count := 0
	for _, t := range s.cfg.Targets {
		if isPush(t) {
			count++
			if t.Push.DeviceID == id {
				old = t
			}
		}
	}
	if old.Push != nil {
		d.RegistrationID = old.Push.RegistrationID
		if *old.Push == d {
			s.mu.Unlock()
			writeJSON(w, 200, pushView(d))
			return
		}
	} else if count >= maxPushDevices {
		s.mu.Unlock()
		writeError(w, 400, "手机通知设备数已达上限")
		return
	}
	d.RegistrationID = newID()
	if d.RegistrationID == "" {
		s.mu.Unlock()
		writeError(w, 500, "无法创建设备注册")
		return
	}
	t := Target{ID: "apns-" + d.RegistrationID, Name: "Argo iOS", Kind: KindAPNS, Events: append([]string{}, pushEvents...), Enabled: true, Push: &d}
	dones, err := s.replacePushLocked(id, &t)
	s.mu.Unlock()
	waitWorkers(dones)
	if err != nil {
		writeError(w, 500, "保存手机通知注册失败")
		return
	}
	s.ensureSources()
	writeJSON(w, 200, pushView(d))
}

func pushView(d PushDevice) any {
	return map[string]any{"enabled": true, "hostID": d.HostID, "deviceID": d.DeviceID, "registrationID": d.RegistrationID}
}

func (s *Service) handleDeleteDevice(w http.ResponseWriter, r *http.Request) {
	id, ok := s.authenticatePush(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	dones, err := s.replacePushLocked(id, nil)
	s.mu.Unlock()
	waitWorkers(dones)
	if err != nil {
		writeError(w, 500, "注销手机通知失败")
		return
	}
	writeJSON(w, 200, map[string]bool{"enabled": false})
}

// The caller holds s.mu. Wait for in-flight sends before acknowledging a
// removal. A new registration gets a new target ID, so even a crash between
// the config and outbox writes cannot replay the previous token's records.
// Returned done channels belong to stopped workers; callers outside a worker
// goroutine should wait on them after releasing s.mu.
func (s *Service) replacePushLocked(device string, replacement *Target) ([]<-chan struct{}, error) {
	next := s.cfg
	next.Targets = make([]Target, 0, len(s.cfg.Targets)+1)
	for _, t := range s.cfg.Targets {
		if isPush(t) && t.Push.DeviceID == device {
			if rt := s.runtime[t.ID]; rt != nil {
				rt.mu.Lock()
				defer rt.mu.Unlock()
			}
			continue
		}
		next.Targets = append(next.Targets, t)
	}
	if replacement != nil {
		next.Targets = append(next.Targets, *replacement)
	}
	if err := writeConfig(s.opts.ConfigFile, next); err != nil {
		return nil, err
	}
	s.cfg = next
	keep := map[string]bool{}
	for _, t := range next.Targets {
		keep[t.ID] = true
	}
	// The config commit already installed replacement. Start its worker even
	// when history cleanup needs a retry; an idempotent PUT cannot repair it.
	dones, err := s.droppedTargetsLocked(keep)
	if replacement != nil {
		s.runtime[replacement.ID] = &targetRuntime{}
		s.startWorkerLocked(replacement.ID)
	}
	return dones, err
}

func (s *Service) forgetInvalidPush(t Target) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, current := range s.cfg.Targets {
		if current.ID == t.ID && samePush(current, t) {
			// Called from deliverRecord on the worker's own goroutine: do not
			// wait on the returned done channels here, or the worker would
			// deadlock waiting for itself to exit.
			_, err := s.replacePushLocked(t.Push.DeviceID, nil)
			return err
		}
	}
	return nil
}
