package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"loom/internal/auth"
)

type message struct {
	RequestID    string   `json:"requestID,omitempty"`
	Op           string   `json:"op"`
	HostID       string   `json:"hostID"`
	Name         string   `json:"name,omitempty"`
	Kind         string   `json:"kind,omitempty"`
	Endpoint     string   `json:"endpoint,omitempty"`
	Bearer       string   `json:"bearer,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
}

type reply struct {
	Type      string        `json:"type"`
	RequestID string        `json:"requestID,omitempty"`
	HostID    string        `json:"hostID,omitempty"`
	OK        bool          `json:"ok"`
	Message   string        `json:"message,omitempty"`
	Editor    *editorInfo   `json:"editor,omitempty"`
	Cookie    *editorCookie `json:"cookie,omitempty"`
}

type session struct {
	conn   *websocket.Conn
	origin string
	wmu    sync.Mutex
}

func (s *session) send(v reply) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.conn.Write(ctx, websocket.MessageText, b)
}

func (d *Router) register(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !sameToken(strings.TrimSpace(token), d.o.Token) || r.URL.Query().Has("t") {
		fail(w, 401, "", "native_bearer_required", "宿主注册只接受本地 HTTP Bearer，不接受 Cookie 或查询口令")
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(64 << 10)
	s := &session{conn: conn, origin: "http://" + r.Host}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		conn.CloseNow()
		return
	}
	d.sessions[s] = struct{}{}
	d.wg.Add(1)
	d.mu.Unlock()
	defer d.wg.Done()
	defer conn.CloseNow()
	defer d.removeSession(s)
	for {
		typ, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var m message
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		decodeErr := dec.Decode(&m)
		if typ != websocket.MessageText || decodeErr != nil || dec.Decode(new(any)) != io.EOF {
			if s.send(reply{Type: "result", OK: false, Message: "无效的宿主登记消息"}) != nil {
				return
			}
			continue
		}
		m.HostID = strings.ToLower(m.HostID)
		out := reply{Type: "result", RequestID: m.RequestID, HostID: m.HostID}
		if m.Op == "editor" {
			rt, err := d.owned(s, m.HostID)
			if err == nil {
				_, err = d.editor(rt, false) // the credential is delivered only to this connection
			}
			out.OK = err == nil
			if err != nil {
				out.Message = err.Error()
			}
		} else {
			err := d.apply(s, m)
			out.OK = err == nil
			if err != nil {
				out.Message = err.Error()
			}
		}
		if err := s.send(out); err != nil {
			return
		}
	}
}

func (d *Router) owned(s *session, id string) (*route, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	rt := d.hosts[id]
	if rt == nil || rt.owner != s {
		return nil, errors.New("宿主未在此原生会话中登记")
	}
	return rt, nil
}

func (d *Router) apply(s *session, m message) error {
	if !uuid.MatchString(m.HostID) {
		return errors.New("hostID 必须是 UUID")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return errors.New("本地宿主路由已停止")
	}
	old := d.hosts[m.HostID]
	if old != nil && old.owner != s {
		return errors.New("宿主已由另一个原生会话登记")
	}
	switch m.Op {
	case "register":
		if m.Kind != "local" && m.Kind != "remote" {
			return errors.New("kind 必须是 local 或 remote")
		}
		if len(m.Name) == 0 || len(m.Name) > 200 || len(m.Capabilities) > 256 {
			return errors.New("宿主名称或能力列表无效")
		}
		for _, cap := range m.Capabilities {
			if len(cap) == 0 || len(cap) > 128 {
				return errors.New("宿主能力名称无效")
			}
		}
		ep, err := endpoint(m.Endpoint)
		if err != nil {
			return err
		}
		if !auth.ValidToken(m.Bearer) {
			return errors.New("宿主 HTTP Bearer 格式无效")
		}
		if m.Kind == "local" {
			if s.origin != "http://"+ep || !sameToken(m.Bearer, d.o.Token) || (d.localID != "" && d.localID != m.HostID) {
				return errors.New("本地宿主必须声明当前服务的地址与口令，且只能声明一个本地 UUID")
			}
		} else if d.localID == "" || d.localID == m.HostID {
			return errors.New("请先声明本地宿主，且不能把本地 UUID 用作远端宿主")
		}
		if old != nil && old.kind != m.Kind {
			return errors.New("宿主类型不能更改")
		}
		if old != nil {
			old.close()
		}
		d.hosts[m.HostID] = newRoute(d, s, m, ep)
		if m.Kind == "local" {
			d.localID = m.HostID
		}
	case "offline", "unregister":
		if old == nil {
			return errors.New("宿主未在此原生会话中登记")
		}
		old.close()
		if m.Op == "unregister" {
			delete(d.hosts, m.HostID)
			if d.localID == m.HostID {
				d.localID = ""
			}
		}
	default:
		return errors.New("未知的宿主登记操作")
	}
	return nil
}

func (d *Router) removeSession(s *session) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.sessions, s)
	for id, rt := range d.hosts {
		if rt.owner == s {
			rt.close()
			delete(d.hosts, id)
			if d.localID == id {
				d.localID = ""
			}
		}
	}
}
