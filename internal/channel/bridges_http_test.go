package channel

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func bridgeHTTP(t *testing.T, m *Manager, body string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	m.Register(mux)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/channels/bridge/open", strings.NewReader(body)))
	return rr
}

func TestBridgeUIAllocatesPortAndPersistsActualListener(t *testing.T) {
	e := newTestEnv(t, 41)
	rr := bridgeHTTP(t, e.m, `{"name":"hdc","autoTCP":true}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("open %d: %s", rr.Code, rr.Body)
	}
	var first Info
	if err := json.Unmarshal(rr.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	if first.TCP < 1024 || first.Socket == "" || first.State != "ready" || first.autoTCP {
		t.Fatalf("listener was not resolved: %+v", first)
	}
	for _, op := range e.mac.seen() {
		if strings.HasPrefix(op, "channel.open ") && !strings.Contains(op, fmt.Sprintf(`"tcp":%d`, first.TCP)) {
			t.Fatalf("Mac was not told the actual port: %s", op)
		}
	}
	rr = bridgeHTTP(t, e.m, `{"name":"hdc","autoTCP":true}`)
	var again Info
	if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &again) != nil || again.TCP != first.TCP {
		t.Fatalf("repeat open changed its listener: %d %s", rr.Code, rr.Body)
	}
	e.m.Shutdown()
	if err := e.m.Start(); err != nil {
		t.Fatal(err)
	}
	restored, ok := e.m.Get(HDC)
	if !ok || restored.TCP != first.TCP || restored.Error != "" {
		t.Fatalf("restore lost its actual bound port: %+v", restored)
	}
}

func TestBridgeUIExplicitBusyPortDoesNotTakeOverOrPersist(t *testing.T) {
	e := newTestEnv(t, 41)
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	port := busy.Addr().(*net.TCPAddr).Port
	rr := bridgeHTTP(t, e.m, fmt.Sprintf(`{"name":"hdc","tcp":%d}`, port))
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "已被占用") {
		t.Fatalf("collision %d: %s", rr.Code, rr.Body)
	}
	if len(e.m.List()) != 0 || len(e.mac.seen()) != 0 {
		t.Fatal("failed bind persisted a channel or announced it to the Mac")
	}
	if conn, err := net.Dial("tcp", busy.Addr().String()); err != nil {
		t.Fatalf("the original listener was changed: %v", err)
	} else {
		conn.Close()
	}
	rr = bridgeHTTP(t, e.m, `{"name":"hdc","autoTCP":true}`)
	var info Info
	if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &info) != nil || info.TCP == port {
		t.Fatalf("auto allocation did not avoid busy port: %d %s", rr.Code, rr.Body)
	}
}

func TestBridgeUIRejectsBadSpecsAndMacDenial(t *testing.T) {
	for _, body := range []string{`{`, `{"name":"other"}`, `{"name":"hdc","tcp":80}`, `{"name":"hdc","tcp":3000,"autoTCP":true}`} {
		e := newTestEnv(t, 41)
		if rr := bridgeHTTP(t, e.m, body); rr.Code != http.StatusBadRequest || len(e.m.List()) != 0 {
			t.Fatalf("accepted %s: %d %s", body, rr.Code, rr.Body)
		}
	}
	e := newTestEnv(t, 41)
	e.mac.deny = fmt.Errorf("Mac 权限已关闭")
	rr := bridgeHTTP(t, e.m, `{"name":"usbmux","autoTCP":true}`)
	if rr.Code != http.StatusBadGateway || !strings.Contains(rr.Body.String(), "权限已关闭") || len(e.m.List()) != 0 {
		t.Fatalf("denial left a listener: %d %s", rr.Code, rr.Body)
	}
}

func TestBridgeUIStartsADBAndPhoneToolsReuseChosenPort(t *testing.T) {
	e := newTestEnv(t, 41)
	adb := newFakeADB(t, 41)
	e.rev.set(ADBName, adb.addr)
	rr := bridgeHTTP(t, e.m, `{"name":"adb","autoTCP":true}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("adb %d: %s", rr.Code, rr.Body)
	}
	info, ok := e.m.Get(ADBName)
	if !ok || info.TCP < 1024 {
		t.Fatalf("missing adb TCP: %+v", info)
	}
	if !strings.Contains(strings.Join(e.mac.seen(), "\n"), "phone.start ") {
		t.Fatal("UI never started the Mac's adb server")
	}
	status, err := e.m.EnablePhoneForTools(context.Background())
	if err != nil || status.Channel.TCP != info.TCP {
		t.Fatalf("phone tools rejected the UI's open bridge: %+v %v", status, err)
	}
	if !strings.Contains(strings.Join(e.m.TerminalEnv(), "\n"), "ANDROID_ADB_SERVER_PORT="+strconv.Itoa(info.TCP)) {
		t.Fatal("terminal environment lost the allocated adb port")
	}
}
