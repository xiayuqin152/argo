package channel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"

	"loom/internal/control"
)

// OpenParams is the control request of `loomd channel open` and
// `loomd phone forward`.
type OpenParams struct {
	Name      string `json:"name,omitempty"`
	FromMac   string `json:"fromMac,omitempty"` // Mac host:port
	ToMac     int    `json:"toMac,omitempty"`   // dev-machine port
	Phone     int    `json:"phone,omitempty"`   // phone port
	Serial    string `json:"serial,omitempty"`
	TCP       int    `json:"tcp,omitempty"`
	Host      string `json:"host,omitempty"`      // to-mac destination host on the dev machine
	LocalPort *int   `json:"localPort,omitempty"` // 0 = automatic, nil = legacy socket/same-port behavior
	Label     string `json:"label,omitempty"`
}

// SpecFor turns open parameters into a channel spec with its default name
// (mac-<port>, to-mac-<port>, phone-<port>).
func SpecFor(p OpenParams) (Spec, error) {
	set := 0
	for _, b := range []bool{p.FromMac != "", p.ToMac != 0, p.Phone != 0} {
		if b {
			set++
		}
	}
	if set != 1 {
		return Spec{}, usage("要给且只给一个：--from-mac <host:port>、--to-mac <端口> 或手机端口")
	}
	s := Spec{Name: p.Name, TCP: p.TCP, Label: p.Label}
	if p.LocalPort != nil && (*p.LocalPort < 0 || *p.LocalPort > 65535 || *p.LocalPort > 0 && *p.LocalPort < 1024) {
		return Spec{}, usage("本地端口应为 1024–65535；0 为自动分配")
	}
	if p.Host != "" && p.ToMac == 0 {
		return Spec{}, usage("--host 只用于 --to-mac")
	}
	if p.LocalPort != nil && (p.TCP != 0 || p.Phone != 0) {
		return Spec{}, usage("--local-port 不能与 --tcp 或手机端口同时使用")
	}
	switch {
	case p.FromMac != "":
		s.Kind, s.Target = FromMac, p.FromMac
		if p.LocalPort != nil {
			s.TCP = *p.LocalPort
			s.autoTCP = s.TCP == 0
		}
		if s.Name == "" {
			_, port, err := net.SplitHostPort(p.FromMac)
			if err != nil {
				return Spec{}, usage("Mac 目标应为 host:port：%q", p.FromMac)
			}
			s.Name = "mac-" + port
		}
	case p.ToMac != 0:
		s.Kind, s.Port = ToMac, p.ToMac
		if p.Host != "" {
			s.Target = net.JoinHostPort(p.Host, fmt.Sprint(p.ToMac))
		}
		if p.LocalPort != nil {
			s.LocalPort = *p.LocalPort
			if s.LocalPort == 0 {
				s.LocalPort = -1
			}
		}
		if s.Name == "" {
			s.Name = fmt.Sprintf("to-mac-%d", p.ToMac)
		}
	default:
		s.Kind, s.Port, s.Serial = Phone, p.Phone, p.Serial
		if s.Name == "" {
			s.Name = fmt.Sprintf("phone-%d", p.Phone)
		}
	}
	if s.Kind != Phone && p.Serial != "" {
		return Spec{}, usage("--serial 只用于手机端口")
	}
	return s, CheckSpec(s)
}

// PhoneStatus is the result of phone enable.
type PhoneStatus struct {
	Channel Info `json:"channel"`
	Local   int  `json:"local"`  // dev-machine adb client version
	Remote  int  `json:"remote"` // the Mac's adb server version
}

// EnablePhone opens the adb channel (with the 127.0.0.1:15037 listener when
// tcp). When the dev machine has an adb client, its protocol version must
// match the Mac's server: the newer client would kill the older server. With
// no client installed the channel is still opened — phone tools speak the adb
// protocol over the socket themselves, so there is no client that could kill
// the Mac's server — and Local is reported as 0.
func (m *Manager) EnablePhone(ctx context.Context, tcp bool) (PhoneStatus, error) {
	return m.enablePhone(ctx, tcp, true)
}

// EnablePhoneForTools opens the adb channel for the Agent phone tools and the
// live pane. It never compares the dev machine's adb client: those tools speak
// the smart-socket protocol themselves, so no local client can kill the Mac's
// server. The Mac's server is still probed, and its failures stay actionable.
func (m *Manager) EnablePhoneForTools(ctx context.Context) (PhoneStatus, error) {
	return m.enablePhone(ctx, false, false)
}

func (m *Manager) enablePhone(ctx context.Context, tcp, compare bool) (PhoneStatus, error) {
	s := Spec{Name: ADBName, Kind: ADB, Target: ADBTarget}
	if tcp {
		s.TCP = m.opts.ADBTCP
	} else if current, ok := m.Get(ADBName); ok {
		// Phone tools use the private socket of an already-open bridge too,
		// including one whose TCP listener was chosen in the Mac UI.
		s = current.Spec
	}
	return m.enableADB(ctx, s, compare, false)
}

func (m *Manager) enableADB(ctx context.Context, s Spec, compare, start bool) (PhoneStatus, error) {
	local := 0
	if compare && m.opts.ADBVersion != nil {
		v, err := m.opts.ADBVersion()
		if err != nil {
			return PhoneStatus{}, usage("远程上的 adb 不可用（%v）；修复远程上的 adb（adb version 执行失败），或者把它移出 PATH 后重试", err)
		}
		local = v
	}
	info, created, err := m.openWithLive(ctx, s)
	if err != nil {
		return PhoneStatus{}, err
	}
	if start {
		if err := m.opts.Mac.Request(ctx, "phone.start", map[string]any{}); err != nil {
			m.rollbackCreated(ctx, ADBName, created)
			return PhoneStatus{}, err
		}
	}
	remote, err := ServerVersion(ctx, info.Socket)
	if err != nil {
		msg := "Mac 上的 adb server 没有响应（" + err.Error() + "）"
		if m.rollbackCreated(ctx, ADBName, created) {
			msg += "；已关闭手机通道"
		}
		return PhoneStatus{}, &control.Error{Msg: msg, Code: control.CodeFailed}
	}
	if compare && local != 0 && remote != local {
		msg := fmt.Sprintf("adb 版本不一致：远程 %d，Mac %d；先把两端的 platform-tools 升到同一版本（远程 argo adb install）", local, remote)
		if m.rollbackCreated(ctx, ADBName, created) {
			msg += "，已关闭手机通道"
		}
		return PhoneStatus{}, &control.Error{Msg: msg, Code: control.CodeFailed}
	}
	return PhoneStatus{Channel: info, Local: local, Remote: remote}, nil
}

func decode(req control.Request, v any) error {
	if len(req.Params) == 0 || string(req.Params) == "null" {
		return nil
	}
	if err := json.Unmarshal(req.Params, v); err != nil {
		return usage("参数不是合法的 JSON")
	}
	return nil
}

// RegisterControl adds channel.open/list/close and phone.enable/disable/
// forward to the control socket.
func (m *Manager) RegisterControl(s *control.Server) {
	m.registerBridges(s)
	s.Handle("channel.update", func(ctx context.Context, req control.Request) (any, error) {
		var p OpenParams
		if err := decode(req, &p); err != nil {
			return nil, err
		}
		spec, err := SpecFor(p)
		if err != nil {
			return nil, err
		}
		return m.Update(ctx, p.Name, spec)
	})
	s.Handle("channel.open", func(ctx context.Context, req control.Request) (any, error) {
		var p OpenParams
		if err := decode(req, &p); err != nil {
			return nil, err
		}
		if p.Phone != 0 {
			return nil, usage("手机端口请用 argo phone forward")
		}
		spec, err := SpecFor(p)
		if err != nil {
			return nil, err
		}
		return m.Open(ctx, spec)
	})
	s.Handle("channel.list", func(ctx context.Context, req control.Request) (any, error) {
		return map[string]any{"channels": m.List()}, nil
	})
	s.Handle("channel.close", func(ctx context.Context, req control.Request) (any, error) {
		var p struct {
			Name string `json:"name"`
		}
		if err := decode(req, &p); err != nil {
			return nil, err
		}
		if !namePattern.MatchString(p.Name) {
			return nil, usage("通道名无效：%q", p.Name)
		}
		return map[string]any{}, m.Close(ctx, p.Name)
	})
	s.Handle("phone.enable", func(ctx context.Context, req control.Request) (any, error) {
		var p struct {
			TCP bool `json:"tcp"`
		}
		if err := decode(req, &p); err != nil {
			return nil, err
		}
		return m.EnablePhone(ctx, p.TCP)
	})
	s.Handle("phone.disable", func(ctx context.Context, req control.Request) (any, error) {
		return map[string]any{}, m.DisablePhone(ctx)
	})
	s.Handle("phone.forward", func(ctx context.Context, req control.Request) (any, error) {
		var p OpenParams
		if err := decode(req, &p); err != nil {
			return nil, err
		}
		if p.FromMac != "" || p.ToMac != 0 || p.Phone == 0 {
			return nil, usage("用法：argo phone forward <手机端口> [--serial S] [--tcp 端口]")
		}
		if _, ok := m.Get(ADBName); !ok {
			return nil, usage("手机通道未开启：先 argo phone enable")
		}
		spec, err := SpecFor(p)
		if err != nil {
			return nil, err
		}
		return m.Open(ctx, spec)
	})
}

// DisablePhone closes the adb channel and its port forwards (`loomd phone
// disable`).
func (m *Manager) DisablePhone(ctx context.Context) error { return m.disableBridge(ctx, ADB) }

// DisableDevices closes every phone channel — adb and its forwards, hdc,
// usbmux — the same set the Mac's 「关闭 X 的手机通道」 and a narrowed 「手机」
// grant revoke (deviceSpec = MacCapChannelSpec.needsPhone; BG72-03). One that
// fails to close does not keep the others open; the errors are returned. The
// saved state is written once more at the end, so a retry after a failed
// write leaves no closed channel to come back on restart.
func (m *Manager) DisableDevices(ctx context.Context) error {
	var errs []error
	for _, c := range m.List() {
		if !deviceSpec(c.Spec) {
			continue
		}
		if err := m.closeIfOpen(ctx, c.Name); err != nil {
			errs = append(errs, fmt.Errorf("%s：%w", c.Name, err))
		}
	}
	m.opMu.Lock()
	if err := m.save(); err != nil {
		errs = append(errs, fmt.Errorf("保存通道状态：%w", err))
	}
	m.opMu.Unlock()
	return errors.Join(errs...)
}
