package channel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"loom/internal/apierr"
	"loom/internal/control"
)

const (
	HDC          = "hdc"
	USBMux       = "usbmux"
	USBMuxTarget = "/var/run/usbmuxd"
)

type Bridge struct {
	Name    string          `json:"name"`
	Target  string          `json:"target"`
	Channel *Info           `json:"channel,omitempty"`
	Remote  json.RawMessage `json:"remote,omitempty"`
}

func bridgeSpec(name string, tcp int) (Spec, error) {
	s := Spec{Name: name, Kind: name, TCP: tcp}
	switch name {
	case ADB:
		s.Target = ADBTarget
	case HDC:
		s.Target = "127.0.0.1:8710"
	case USBMux:
		s.Target = USBMuxTarget
	default:
		return Spec{}, usage("设备桥只能是 adb、hdc、usbmux")
	}
	return s, CheckSpec(s)
}
func (m *Manager) localBridges() []Bridge {
	out := make([]Bridge, 0, 3)
	for _, name := range []string{ADB, HDC, USBMux} {
		spec, _ := bridgeSpec(name, 0)
		b := Bridge{Name: name, Target: spec.Target}
		if info, ok := m.Get(name); ok {
			b.Channel = &info
		}
		out = append(out, b)
	}
	return out
}

func (m *Manager) Bridges(ctx context.Context) ([]Bridge, error) {
	out := m.localBridges()
	if m.opts.Probe != nil {
		remote, err := m.opts.Probe(ctx)
		if err != nil {
			data, _ := json.Marshal(map[string]any{"error": err.Error(), "code": control.ExitCode(err), "available": nil})
			for i := range out {
				out[i].Remote = data
			}
		} else {
			for i := range out {
				out[i].Remote = remote[out[i].Name]
			}
		}
	}
	return out, nil
}
func (m *Manager) disableBridge(ctx context.Context, name string) error {
	if _, err := bridgeSpec(name, 0); err != nil {
		return err
	}
	// One that fails to close does not keep the others (or adb) open.
	var errs []error
	if name == ADB {
		for _, c := range m.List() {
			if c.Kind == Phone {
				if err := m.closeIfOpen(ctx, c.Name); err != nil {
					errs = append(errs, fmt.Errorf("%s：%w", c.Name, err))
				}
			}
		}
	}
	return errors.Join(append(errs, m.closeIfOpen(ctx, name))...)
}
func (m *Manager) registerBridges(s *control.Server) {
	s.Handle("device.bridge.list", func(ctx context.Context, _ control.Request) (any, error) {
		b, e := m.Bridges(ctx)
		return map[string]any{"bridges": b}, e
	})
	s.Handle("device.bridge.enable", func(ctx context.Context, req control.Request) (any, error) {
		var p struct {
			Name string
			TCP  int
		}
		if err := decode(req, &p); err != nil {
			return nil, err
		}
		spec, err := bridgeSpec(p.Name, p.TCP)
		if err != nil {
			return nil, err
		}
		if p.Name == ADB {
			return m.enableADB(ctx, spec, true, false)
		}
		return m.Open(ctx, spec)
	})
	s.Handle("device.bridge.disable", func(ctx context.Context, req control.Request) (any, error) {
		var p struct{ Name string }
		if err := decode(req, &p); err != nil {
			return nil, err
		}
		return map[string]any{}, m.disableBridge(ctx, p.Name)
	})
}

// Register exposes channel status and bridge actions to the authenticated UI.
// Every open still passes through the Mac's capability policy and audit.
func (m *Manager) Register(mux *http.ServeMux) {
	m.registerForwards(mux)
	mux.HandleFunc("GET /api/channels", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		var listeners []Listener
		if m.opts.Listeners != nil {
			listeners = m.opts.Listeners()
		}
		json.NewEncoder(w).Encode(map[string]any{"channels": m.List(), "bridges": m.localBridges(), "listeners": listeners})
	})
	mux.HandleFunc("POST /api/channels/bridge/open", func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			Name    string `json:"name"`
			TCP     int    `json:"tcp"`
			AutoTCP bool   `json:"autoTCP"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&p); err != nil {
			apierr.Write(w, http.StatusBadRequest, errors.New("设备桥参数无效"))
			return
		}
		spec, err := bridgeSpec(p.Name, p.TCP)
		spec.autoTCP = p.AutoTCP
		if err == nil {
			err = CheckSpec(spec)
		}
		if err != nil {
			apierr.Write(w, http.StatusBadRequest, err)
			return
		}
		var info Info
		if p.Name == ADB {
			var status PhoneStatus
			status, err = m.enableADB(r.Context(), spec, true, true)
			info = status.Channel
		} else {
			info, err = m.Open(r.Context(), spec)
		}
		if err != nil {
			code := http.StatusBadGateway
			if control.ExitCode(err) == control.CodeUsage {
				code = http.StatusBadRequest
			}
			apierr.Write(w, code, err)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		json.NewEncoder(w).Encode(info)
	})
	mux.HandleFunc("POST /api/channels/close", func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&p); err != nil || !namePattern.MatchString(p.Name) {
			apierr.Write(w, http.StatusBadRequest, errors.New("通道名无效"))
			return
		}
		if err := m.Close(r.Context(), p.Name); err != nil {
			apierr.Write(w, http.StatusBadGateway, err)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		json.NewEncoder(w).Encode(map[string]any{})
	})
}
