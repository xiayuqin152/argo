package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/ptyd"
)

const viewerDisplayJSON = `{"fg":"#AbC123","bg":"#001122","cursor":"#eeFF00","cell":[8,16]}`

func TestDisplayPOST(t *testing.T) {
	f := newResumeOriginFixture(t, "codex")
	creates := make(chan ptyd.CreateSpec, 4)
	peer := viewerR2Wire(t, false, func(req ptyd.Request) ptyd.Response {
		if req.Op != "create" || req.Spec == nil {
			return ptyd.Response{Error: "unexpected op " + req.Op}
		}
		creates <- *req.Spec
		return ptyd.Response{OK: true, Terminal: &ptyd.Info{ID: "new", Alive: true}}
	})
	s := viewerR2Server(t, f, peer)
	for path, handler := range map[string]http.HandlerFunc{
		"/api/terminals": s.createTerminal,
		"/api/agents":    s.createAgent,
	} {
		t.Run(path, func(t *testing.T) {
			for _, display := range []string{`{"fg":"#123456"}`, viewerDisplayJSON, ""} {
				body := fmt.Sprintf(`{"ws":%q,"cwd":%q,"profile":%q,"cols":90,"rows":32`, f.old.WorkspaceID, f.old.CWD, f.old.Profile.Name)
				if display != "" {
					body += `,"display":` + display
				}
				w := httptest.NewRecorder()
				handler(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body+"}")))
				if display != "" && display != viewerDisplayJSON {
					if w.Code != http.StatusBadRequest || len(creates) != 0 {
						t.Fatalf("bad display caused a launch: status=%d, creates=%d", w.Code, len(creates))
					}
					continue
				}
				if w.Code != http.StatusOK || len(creates) != 1 {
					t.Fatalf("status=%d body=%s creates=%d", w.Code, w.Body, len(creates))
				}
				spec := <-creates
				raw, err := json.Marshal(spec)
				var wire struct{ Display json.RawMessage }
				if err != nil || json.Unmarshal(raw, &wire) != nil || string(wire.Display) != display ||
					spec.Cols != 90 || spec.Rows != 32 || (len(spec.Agent) > 0) != (path == "/api/agents") {
					t.Fatalf("display=%s, grid=%dx%d, agent=%s, err=%v", wire.Display, spec.Cols, spec.Rows, spec.Agent, err)
				}
			}
		})
	}
}

// Upgrade both ends of an in-memory pipe, without a listener or a browser.
type displaySocket struct {
	*httptest.ResponseRecorder
	conn     net.Conn
	accepted *websocket.Conn
}

func (w *displaySocket) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(bufio.NewReader(w.conn), bufio.NewWriter(w.conn)), nil
}

func (w *displaySocket) RoundTrip(r *http.Request) (*http.Response, error) {
	page, server := net.Pipe()
	w.conn = server
	var err error
	w.accepted, err = accept(w, r)
	if err != nil {
		page.Close()
		server.Close()
		return nil, err
	}
	resp := w.Result()
	resp.Body = page
	return resp, nil
}

func TestDisplayFocusGroupLimit(t *testing.T) {
	q := url.Values{"focusGroup": {strings.Repeat("g", ptyd.MaxFocusGroupLen)}}
	if _, err := terminalAttachOptions(q); err != nil {
		t.Fatal(err)
	}
	q.Set("focusGroup", q.Get("focusGroup")+"g")
	if _, err := terminalAttachOptions(q); err == nil {
		t.Fatal("oversized group accepted")
	}
}

func TestDisplayTerminalWS(t *testing.T) {
	for _, tc := range []struct {
		supported bool
		group     string
	}{{false, ""}, {true, ""}, {false, "local"}, {true, "local"}} {
		t.Run(fmt.Sprintf("supported=%t/group=%s", tc.supported, tc.group), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			frames := make(chan string, 10)
			peer := viewerWirePeer(t, false, func(conn net.Conn, req ptyd.Request) {
				if req.Op != "attach" || !req.Flow || req.FocusGroup != tc.group {
					t.Errorf("unexpected request: %+v", req)
					return
				}
				ptyd.WriteJSON(conn, ptyd.Response{OK: true, Terminal: &ptyd.Info{ID: req.ID}, DisplaySupported: tc.supported})
				for {
					kind, payload, err := ptyd.ReadFrame(conn)
					if err != nil {
						return
					}
					frames <- string(kind) + string(payload)
				}
			})
			opts, err := terminalAttachOptions(url.Values{"flow": {"1"}, "focusGroup": {tc.group}})
			if err != nil {
				t.Fatal(err)
			}
			stream, _, err := peer.AttachWithContext(ctx, "term", opts)
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			pipe := &displaySocket{ResponseRecorder: httptest.NewRecorder()}
			page, _, err := websocket.Dial(ctx, "ws://pipe.test/io", &websocket.DialOptions{HTTPClient: &http.Client{Transport: pipe}})
			if err != nil {
				t.Fatal(err)
			}
			defer page.CloseNow()
			defer pipe.accepted.CloseNow()
			done := make(chan struct{})
			go func() {
				defer close(done)
				(&Server{PTY: peer}).pipeTerminal(ctx, pipe.accepted, stream, "term", nil)
			}()
			seq := ""
			if tc.group != "" {
				seq = `,"focusSeq":17`
			}
			resize := `{"type":"resize","cols":90,"rows":30` + seq + "}"
			display := `{"type":"display","display":` + viewerDisplayJSON + seq + "}"
			for _, payload := range []string{
				`{"type":"input-origin","user":false}`,
				`{"type":"display","display":{"fg":"#bad"}}`,
				`{"type":"display"}`,
				`{"type":"display","display":` + viewerDisplayJSON + `,"focusSeq":-1}`,
				resize, display,
				`{"type":"ack","n":19}`,
			} {
				if err := page.Write(ctx, websocket.MessageText, []byte(payload)); err != nil {
					t.Fatal(err)
				}
			}
			for _, data := range []string{"auto", "human"} {
				if err := page.Write(ctx, websocket.MessageBinary, []byte(data)); err != nil {
					t.Fatal(err)
				}
			}
			want := []string{"J" + resize}
			if tc.supported {
				want = append(want, "J"+display)
			}
			want = append(want, `J{"type":"ack","n":19}`, `J{"type":"input-origin","user":false}`, "Dauto", "Dhuman")
			for _, expected := range want {
				select {
				case got := <-frames:
					if got != expected {
						t.Fatalf("ptyd got %q, want %q", got, expected)
					}
				case <-ctx.Done():
					t.Fatalf("waiting for %q: %v", expected, ctx.Err())
				}
			}
			cancel()
			<-done
		})
	}
}
