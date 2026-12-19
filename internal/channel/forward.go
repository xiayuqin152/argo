package channel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"syscall"

	"loom/internal/apierr"
	"loom/internal/control"
)

func validTargetHost(host string) bool {
	if net.ParseIP(host) != nil {
		return true
	}
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func targetPort(target string) int {
	_, raw, err := net.SplitHostPort(target)
	if err != nil {
		return 0
	}
	port, err := strconv.Atoi(raw)
	if err != nil {
		return 0
	}
	return port
}

func listenTCP(port int) (net.Listener, error) {
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if errors.Is(err, syscall.EADDRINUSE) {
		return nil, usage("远程端口 127.0.0.1:%d 已被占用", port)
	}
	return ln, err
}

type editRevision struct {
	all, phone uint64
	device     bool
}

// Called with mu held. Narrowing phone permission leaves other forwards open.
func (m *Manager) editRevoked(rev editRevision) bool {
	return m.revision != rev.all || rev.device && m.phoneRevision != rev.phone
}

// Update serializes editing with open, close and revocation. A failed edit
// restores the original saved intent, including when the Mac is unavailable.
func (m *Manager) Update(ctx context.Context, name string, s Spec) (Info, error) {
	if name != s.Name || s.Kind != ToMac && s.Kind != FromMac {
		return Info{}, usage("只能编辑同名通用转发")
	}
	if err := CheckSpec(s); err != nil {
		return Info{}, err
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()
	for {
		m.mu.Lock()
		if len(m.pendingUnbind) > 0 {
			pending := m.pendingUnbind
			m.pendingUnbind = nil
			m.mu.Unlock()
			for _, revoked := range pending {
				m.unbind(revoked)
			}
			continue
		}
		break
	}
	if m.closed {
		m.mu.Unlock()
		return Info{}, errors.New("Argo 正在停止")
	}
	old := m.open[name]
	if old == nil || old.info.Kind != ToMac && old.info.Kind != FromMac {
		m.mu.Unlock()
		return Info{}, usage("没有可编辑的转发：%s", name)
	}
	original := old.info
	revision := editRevision{all: m.revision, phone: m.phoneRevision, device: deviceSpec(original.Spec) || deviceSpec(s)}
	m.mu.Unlock()
	metadata := original.Spec
	metadata.Label = s.Label
	if metadata == s && (original.Label != s.Label || original.Error == "") {
		if original.Label != s.Label {
			m.mu.Lock()
			old.info.Label = s.Label
			m.mu.Unlock()
			if err := m.save(); err != nil {
				m.mu.Lock()
				old.info.Label = original.Label
				m.mu.Unlock()
				return Info{}, errors.Join(err, m.save())
			}
		}
		m.mu.Lock()
		info := m.snapshot(old)
		m.mu.Unlock()
		return info, nil
	}
	var prepared net.Listener
	if s.Kind == FromMac && (s.autoTCP || s.TCP != 0 && (original.Kind != FromMac || original.TCP != s.TCP || original.Error != "")) {
		var err error
		prepared, err = listenTCP(s.TCP)
		if err != nil {
			return Info{}, err
		}
		s.TCP, s.autoTCP = prepared.Addr().(*net.TCPAddr).Port, false
	}
	defer func() {
		if prepared != nil {
			prepared.Close()
		}
	}()
	if m.opts.Mac == nil {
		return Info{}, control.Disconnected("通道")
	}
	if err := m.opts.Mac.Request(ctx, "channel.close", map[string]string{"name": name}); err != nil {
		return Info{}, err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return Info{}, errors.New("Argo 正在停止")
	}
	delete(m.open, name)
	m.mu.Unlock()
	m.unbind(old)
	reserved := prepared
	prepared = nil
	info, _, err := m.openLocked(ctx, s, &revision, reserved)
	if err == nil {
		return info, nil
	}
	m.mu.Lock()
	stop := m.closed || m.editRevoked(revision)
	m.mu.Unlock()
	if stop {
		return Info{}, err
	}
	rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), announceWait)
	defer cancel()
	if _, _, restoreErr := m.openLocked(rollback, original.Spec, &revision, nil); restoreErr != nil {
		m.mu.Lock()
		stop := m.closed || m.editRevoked(revision)
		m.mu.Unlock()
		if stop {
			return Info{}, err
		}
		l := &live{info: Info{Spec: original.Spec, Created: original.Created, State: "error", LastError: restoreErr.Error()}, conns: map[net.Conn]struct{}{}, stop: make(chan struct{})}
		if bindErr := m.bind(l); bindErr != nil {
			l.info.Error = bindErr.Error()
		}
		m.mu.Lock()
		// A revoke or shutdown can arrive without taking opMu. Do not
		// resurrect an intent or listener after permission was revoked or
		// shutdown started.
		stop = m.closed || m.editRevoked(revision)
		if !stop {
			m.open[name] = l
		}
		m.mu.Unlock()
		if stop {
			m.unbind(l)
			return Info{}, err
		}
		m.serve(l)
		err = errors.Join(err, fmt.Errorf("恢复原转发失败：%w", restoreErr))
	}
	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if closed {
		return Info{}, err
	}
	return Info{}, errors.Join(err, m.save())
}

func (m *Manager) registerForwards(mux *http.ServeMux) {
	for _, pattern := range []string{"POST /api/channels/open", "PUT /api/channels/{name}"} {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			var p OpenParams
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&p); err != nil {
				apierr.Write(w, http.StatusBadRequest, errors.New("转发参数无效"))
				return
			}
			if p.Phone != 0 {
				apierr.Write(w, http.StatusBadRequest, errors.New("手机端口请使用设备桥"))
				return
			}
			if r.Method == http.MethodPut && p.Name == "" {
				p.Name = r.PathValue("name")
			}
			s, err := SpecFor(p)
			var info Info
			if err == nil {
				if r.Method == http.MethodPut {
					info, err = m.Update(r.Context(), r.PathValue("name"), s)
				} else {
					info, err = m.Open(r.Context(), s)
				}
			}
			if err != nil {
				status := http.StatusBadGateway
				if control.ExitCode(err) == control.CodeUsage {
					status = http.StatusBadRequest
				}
				apierr.Write(w, status, err)
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			json.NewEncoder(w).Encode(info)
		})
	}
}

// MacPort is the actual Mac listener of a to-mac channel.
func (s Spec) MacPort() int {
	if s.LocalPort != 0 {
		return s.LocalPort
	}
	return s.Port
}

// Destination is sent through the gateway's existing connect stream.
func (s Spec) Destination() string {
	if s.Target != "" {
		return s.Target
	}
	return fmt.Sprintf("127.0.0.1:%d", s.Port)
}
