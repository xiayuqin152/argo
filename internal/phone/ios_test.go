package phone

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"loom/internal/channel"
	"loom/internal/control"
)

func TestIOSMCPSelectsPlatformAndDoesNotAdvertiseAndroidInput(t *testing.T) {
	var got Request
	m := MCP{Call: func(_ context.Context, p Request) (json.RawMessage, error) {
		got = p
		return json.RawMessage(`{"devices":[{"serial":"iphone-id","model":"iPhone","platform":"ios","ios":"17.0","state":"connected"}]}`), nil
	}}
	result := m.call(context.Background(), "phone_devices", map[string]any{"platform": "ios"})
	if got.Platform != "ios" || got.Op != "devices" {
		t.Fatalf("request %+v", got)
	}
	raw, _ := json.Marshal(result)
	if !strings.Contains(string(raw), "iOS 17.0") {
		t.Fatalf("result %s", raw)
	}
	x, y := 1, 2
	if err := validate(Request{Platform: "ios", Op: "tap", X: &x, Y: &y}); err == nil || !strings.Contains(err.Error(), "WebDriverAgent") {
		t.Fatalf("unsupported iOS input: %v", err)
	}
}

func TestIOSMCPEmptyDevicesUsesIOSText(t *testing.T) {
	m := MCP{Call: func(_ context.Context, p Request) (json.RawMessage, error) {
		return json.RawMessage(`{"devices":[]}`), nil
	}}
	result := m.call(context.Background(), "phone_devices", map[string]any{"platform": "ios"})
	raw, _ := json.Marshal(result)
	if !strings.Contains(string(raw), "没有发现 iOS 设备") || strings.Contains(string(raw), "Android") {
		t.Fatalf("iOS empty devices text: %s", raw)
	}
	if got := formatResult("devices", map[string]any{"devices": []any{}, "platform": "ios"}); got != "没有发现 iOS 设备。" {
		t.Fatalf("formatResult iOS empty: %q", got)
	}
	if got := formatResult("devices", map[string]any{"devices": []any{}}); got != "没有发现 Android 手机。" {
		t.Fatalf("formatResult Android empty: %q", got)
	}
}

func TestIOSSocketReusesExistingTCPSpecAndLabel(t *testing.T) {
	mac := &fakeChannelMac{}
	m := newChannelManager(t, mac)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tcp := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	spec := channel.Spec{Name: channel.USBMux, Kind: channel.USBMux, Target: channel.USBMuxTarget, TCP: tcp, Label: "my-iphone"}
	if _, err := m.Open(ctx, spec); err != nil {
		t.Fatal(err)
	}
	svc := &Service{Channels: m}
	if sock, err := svc.iosSocket(ctx); err != nil || sock == "" {
		t.Fatalf("ready iosSocket with TCP+Label: %q %v", sock, err)
	}
	// After a host reconnect, restoring usbmux must reuse its TCP and Label.
	m.HostChanged(true)
	if info, _ := m.Get(channel.USBMux); info.State != "restoring" || info.Spec.TCP != tcp || info.Spec.Label != "my-iphone" {
		t.Fatalf("setup: %+v", info)
	}
	if sock, err := svc.iosSocket(ctx); err != nil || sock == "" {
		t.Fatalf("reopen iosSocket with TCP+Label: %q %v", sock, err)
	}
	info, ok := m.Get(channel.USBMux)
	if !ok || info.State != "ready" || info.Spec.TCP != tcp || info.Spec.Label != "my-iphone" {
		t.Fatalf("after reopen: %+v", info)
	}
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", tcp), time.Second)
	if err != nil {
		t.Fatalf("usbmux TCP listener lost: %v", err)
	}
	c.Close()
}

type failingChannelMac struct{ err error }

func (f failingChannelMac) Request(context.Context, string, any) error { return f.err }
func (f failingChannelMac) RequestResult(context.Context, string, any) (json.RawMessage, error) {
	return nil, f.err
}

func TestIOSSocketSharesFlightAndExplainsErrors(t *testing.T) {
	mac := &fakeChannelMac{block: true, entered: make(chan struct{}), release: make(chan struct{})}
	m := newChannelManager(t, mac)
	svc := &Service{Channels: m}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res1, res2 := make(chan error, 1), make(chan error, 1)
	go func() { _, err := svc.iosSocket(ctx); res1 <- err }()
	<-mac.entered
	go func() { _, err := svc.iosSocket(ctx); res2 <- err }()
	time.Sleep(50 * time.Millisecond)
	close(mac.release)
	if err := <-res1; err != nil {
		t.Fatalf("first caller: %v", err)
	}
	if err := <-res2; err != nil {
		t.Fatalf("second caller: %v", err)
	}
	if mac.count() != 1 {
		t.Fatalf("concurrent iosSocket sent %d channel.open requests, want 1", mac.count())
	}

	// Open errors must pass through explain(err) so blocked/hint metadata is preserved.
	m2 := newChannelManager(t, failingChannelMac{err: errors.New("用户拒绝")})
	svc2 := &Service{Channels: m2}
	_, err := svc2.iosSocket(ctx)
	var ce *control.Error
	if !errors.As(err, &ce) || !ce.Blocked || !strings.Contains(ce.Msg, "Mac 能力") {
		t.Fatalf("iosSocket error not explained: %v", err)
	}
}

func TestIOSScreenshotWrapsTimeoutWithTwoMinuteOpError(t *testing.T) {
	mac := &fakeChannelMac{}
	m := newChannelManager(t, mac)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := m.Open(ctx, channel.Spec{Name: channel.USBMux, Kind: channel.USBMux, Target: channel.USBMuxTarget}); err != nil {
		t.Fatal(err)
	}
	svc := &Service{Channels: m}
	// Saturate screenshotSlot so runIOS hits the per-op deadline on screenshotSlot.
	r1, err := svc.screenshotSlot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer r1()
	r2, err := svc.screenshotSlot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer r2()

	short, shortCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer shortCancel()
	_, err = svc.runIOS(short, Request{Op: "screenshot", Platform: "ios"})
	var ce *control.Error
	if !errors.As(err, &ce) || !strings.Contains(ce.Msg, "120 秒") {
		t.Fatalf("iOS screenshot timeout should report 120s opError, got: %v", err)
	}
}
