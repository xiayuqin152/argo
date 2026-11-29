package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/gateway"
)

// TestE2EChannelsThroughGateway checks the serve wiring of the v1.13 channels
// on the v1.14 gateway: a fake Mac pairs, holds the control stream and the
// /api/mac/host WebSocket; a from-mac channel reaches the Mac through
// Gateway.OpenReverse (attach), phone enable runs host:version over the adb
// channel, and a new terminal then gets ADB_SERVER_SOCKET.
func TestE2EChannelsThroughGateway(t *testing.T) {
	e := newE2E(t)
	// A dev-machine adb client of protocol 41, found on PATH.
	os.WriteFile(filepath.Join(e.base, "bin", "adb"), []byte("#!/bin/sh\necho 'Android Debug Bridge version 1.0.41'\n"), 0755)
	t.Parallel()
	gwPort := freePort(t)
	os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(fmt.Sprintf(`{"gateway":{"listen":"127.0.0.1:%d"}}`, gwPort)), 0600)
	e.startDaemon()
	tok, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(tok)

	// Pair.
	out, err := e.loomd("pair", "--host", "127.0.0.1", "--no-qr")
	if err != nil {
		t.Fatalf("pair: %v %s", err, out)
	}
	var code gateway.Code
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "argo1:") {
			code, err = gateway.ParseCode(line)
		}
	}
	if err != nil || code.Port != gwPort {
		t.Fatalf("code: %+v %v in %s", code, err, out)
	}
	m := &macClient{t: t, addr: fmt.Sprintf("127.0.0.1:%d", code.Port), fp: code.Fingerprint}
	conn, _, reply, err := m.open(map[string]any{"op": "pair", "secret": code.Secret, "name": "e2e Mac"}, nil)
	if err != nil || reply["ok"] != true {
		t.Fatalf("pair: %v %v", reply, err)
	}
	conn.Close()
	m.device, m.token = reply["device"].(string), reply["token"].(string)

	// The Mac's control stream: every {type:"open"} gets an attach stream,
	// served as the Mac's local target would answer.
	ctl, ctlR, reply, err := m.open(map[string]any{"op": "control"}, nil)
	if err != nil || reply["ok"] != true {
		t.Fatalf("control: %v %v", reply, err)
	}
	defer ctl.Close()
	ctl.SetDeadline(time.Time{})
	fmt.Fprintf(ctl, `{"type":"hello","version":"e2e","capabilities":[]}`+"\n")
	go func() {
		for {
			line, err := ctlR.ReadBytes('\n')
			if err != nil {
				return
			}
			var msg struct{ Type, Stream, Channel string }
			json.Unmarshal(line, &msg)
			if msg.Type != "open" {
				continue
			}
			go func() {
				s, r, reply, err := m.open(map[string]any{"op": "attach", "stream": msg.Stream}, nil)
				if err != nil || reply["ok"] != true {
					t.Errorf("attach %s: %v %v", msg.Channel, reply, err)
					return
				}
				defer s.Close()
				if msg.Channel == "adb" {
					fakeADBServer(r, s)
					return
				}
				line, _ := r.ReadString('\n')
				fmt.Fprintf(s, "mac:%s", line)
			}()
		}
	}()

	// The Mac host WebSocket says yes to every channel announcement.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	host, _, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/api/mac/host", e.port()), &websocket.DialOptions{
		HTTPClient: client,
		HTTPHeader: http.Header{"Authorization": {"Bearer " + e.token}, "Origin": {fmt.Sprintf("http://127.0.0.1:%d", e.port())}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer host.CloseNow()
	go func() {
		for {
			_, b, err := host.Read(context.Background())
			if err != nil {
				return
			}
			var r struct {
				ID int64 `json:"id"`
			}
			json.Unmarshal(b, &r)
			out, _ := json.Marshal(map[string]any{"id": r.ID, "result": map[string]any{}, "effect": "L0"})
			host.Write(context.Background(), websocket.MessageText, out)
		}
	}()

	// from-mac: dev machine → unix socket → gateway reverse → Mac.
	if out, err := e.loomd("channel", "open", "--from-mac", "127.0.0.1:3000"); err != nil {
		t.Fatalf("channel open: %v %s", err, out)
	}
	sock := e.channelSocket("mac-3000")
	c, err := net.DialTimeout("unix", sock, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintf(c, "ping\n")
	if got, err := bufio.NewReader(c).ReadString('\n'); err != nil || got != "mac:ping\n" {
		t.Fatalf("through the channel: %q %v", got, err)
	}
	c.Close()

	// adb: phone enable asks the Mac's adb server for its version.
	if out, err := e.loomd("phone", "enable"); err != nil {
		t.Fatalf("phone enable: %v %s", err, out)
	}
	proj := filepath.Join(e.base, "home", "proj")
	os.MkdirAll(proj, 0755)
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("ch", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}
	var tm term
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws.ID, "cwd": proj,
		"command": []string{"/bin/sh", "-c", "echo adb=[$ADB_SERVER_SOCKET]; sleep 30"}}, &tm); c != http.StatusOK {
		t.Fatalf("terminal: %d", c)
	}
	tio := e.attach(tm.ID)
	defer tio.CloseNow()
	want := "adb=[localfilesystem:" + e.channelSocket("adb") + "]"
	screenUntil(t, tio, want)
	out, err = e.loomd("phone", "devices", "--json")
	if err != nil {
		t.Fatalf("devices: %v %s", err, out)
	}
	var devices struct {
		Devices []struct{ Serial, Model, Android, State, Error string }
	}
	if err = json.Unmarshal([]byte(out), &devices); err != nil || len(devices.Devices) != 3 || devices.Devices[0].Android != "15" || devices.Devices[1].State != "unauthorized" {
		t.Fatalf("devices JSON %s %v", out, err)
	}
	screenshot := filepath.Join(e.base, "phone.png")
	if out, err = e.loomd("phone", "screenshot", "-s", "a", "-o", screenshot); err != nil {
		t.Fatalf("screenshot: %v %s", err, out)
	}
	data, err := os.ReadFile(screenshot)
	if err != nil {
		t.Fatal(err)
	}
	dimensions, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil || dimensions.Width != 2 || dimensions.Height != 3 {
		t.Fatalf("PNG: %+v %v", dimensions, err)
	}
}

// shellV2Stdout frames a finished shell v2 command: stdout, then exit code 0.
func shellV2Stdout(out []byte) []byte {
	h := []byte{1, 0, 0, 0, 0}
	binary.LittleEndian.PutUint32(h[1:], uint32(len(out)))
	return append(append(h, out...), 3, 1, 0, 0, 0, 0)
}

// fakeADBServer answers one adb smart-socket request: host:version → 0x29.
func fakeADBServer(r *bufio.Reader, w io.Writer) {
	for {
		var head [4]byte
		if _, err := io.ReadFull(r, head[:]); err != nil {
			return
		}
		var size int
		fmt.Sscanf(string(head[:]), "%04x", &size)
		req := make([]byte, size)
		if _, err := io.ReadFull(r, req); err != nil {
			return
		}
		switch string(req) {
		case "host:version":
			fmt.Fprint(w, "OKAY00040029")
			return
		case "host:devices-l":
			s := "a device model:Pixel_9\nb unauthorized\nc offline\n"
			fmt.Fprintf(w, "OKAY%04x%s", len(s), s)
			return
		case "host:transport:a":
			fmt.Fprint(w, "OKAY")
		case "host-serial:a:features":
			fmt.Fprintf(w, "OKAY%04x%s", len("cmd,shell_v2"), "cmd,shell_v2")
			return
		case "shell,v2,raw:getprop ro.product.model; getprop ro.build.version.release":
			fmt.Fprint(w, "OKAY")
			w.Write(shellV2Stdout([]byte("Pixel 9\n15\n")))
			return
		case "shell,v2,raw:screencap -p":
			fmt.Fprint(w, "OKAY")
			var b bytes.Buffer
			png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 2, 3)))
			w.Write(shellV2Stdout(b.Bytes()))
			return
		default:
			msg := "unsupported: " + string(req)
			fmt.Fprintf(w, "FAIL%04x%s", len(msg), msg)
			return
		}
	}
}
