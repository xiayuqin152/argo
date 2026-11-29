package ios

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync/atomic"
	"time"
)

type UsbmuxClient struct {
	socket string
	tag    atomic.Uint32
}

func NewUsbmuxClient(socket string) *UsbmuxClient { return &UsbmuxClient{socket: socket} }

type Device struct {
	ID         int    `json:"id"`
	UDID       string `json:"serial"`
	ProductID  string `json:"productId,omitempty"`
	Connection string `json:"connection"`
	Model      string `json:"model"`
	IOS        string `json:"ios,omitempty"`
	Platform   string `json:"platform"`
	State      string `json:"state"`
	Error      string `json:"error,omitempty"`
}

func (c *UsbmuxClient) ListDevices(ctx context.Context) ([]Device, error) {
	response, err := c.request(ctx, PlistDict{"MessageType": "ListDevices"})
	if err != nil {
		return nil, err
	}
	raw, ok := response["DeviceList"].([]any)
	if !ok {
		return nil, fmt.Errorf("usbmux 没有返回设备列表")
	}
	devices := make([]Device, 0, len(raw))
	for _, item := range raw {
		entry, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("usbmux 设备项无效")
		}
		properties, ok := entry["Properties"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("usbmux 设备属性缺失")
		}
		device := Device{ID: int(plistInt(entry, "DeviceID")), UDID: plistString(properties, "SerialNumber"), ProductID: strconv.FormatInt(plistInt(properties, "ProductID"), 10), Connection: plistString(properties, "ConnectionType"), Model: "iOS", Platform: "ios", State: "connected"}
		if device.ID <= 0 || device.UDID == "" {
			return nil, fmt.Errorf("usbmux 设备缺少 ID 或序列号")
		}
		devices = append(devices, device)
	}
	return devices, nil
}
func (c *UsbmuxClient) request(ctx context.Context, req PlistDict) (map[string]any, error) {
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return c.exchange(conn, req)
}
func (c *UsbmuxClient) exchange(conn net.Conn, req PlistDict) (map[string]any, error) {
	req["ProgName"] = "Argo"
	req["ClientVersionString"] = "Argo"
	req["kLibUSBMuxVersion"] = 3
	tag := c.tag.Add(1)
	body, err := marshalPlist(req)
	if err != nil {
		return nil, err
	}
	if _, err := io.Copy(conn, bytes.NewReader(frameUsbmux(body, tag))); err != nil {
		return nil, err
	}
	got, payload, err := readMuxMessage(conn)
	if err != nil {
		return nil, err
	}
	if got != tag {
		return nil, fmt.Errorf("usbmux 响应 tag 不匹配")
	}
	response, err := parsePlist(payload)
	if err != nil {
		return nil, err
	}
	if code := plistInt(response, "Number"); code != 0 {
		return nil, fmt.Errorf("usbmux 请求被拒（%d）；检查 Mac 手机权限并在 iPhone 上信任这台 Mac", code)
	}
	return response, nil
}
func (c *UsbmuxClient) Connect(ctx context.Context, deviceID, port int) (net.Conn, error) {
	if deviceID <= 0 || port <= 0 || port > 65535 {
		return nil, fmt.Errorf("iOS 设备或服务端口无效")
	}
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, err
	}
	// PortNumber is htons(port), stored as an integer in usbmux's plist.
	networkPort := ((port & 255) << 8) | (port >> 8)
	if _, err := c.exchange(conn, PlistDict{"MessageType": "Connect", "DeviceID": deviceID, "PortNumber": networkPort}); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

type contextConn struct {
	net.Conn
	stop func() bool
}

func (c *contextConn) Close() error { c.stop(); return c.Conn.Close() }
func (c *UsbmuxClient) dial(ctx context.Context) (net.Conn, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", c.socket)
	if err != nil {
		return nil, err
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(30 * time.Second)
	}
	conn.SetDeadline(deadline)
	return &contextConn{Conn: conn, stop: context.AfterFunc(ctx, func() { conn.Close() })}, nil
}
