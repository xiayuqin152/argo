package channel

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"loom/internal/control"
)

// Device keeps adb's state verbatim; unauthorized/offline devices remain visible.
type Device struct {
	Serial  string `json:"serial"`
	Model   string `json:"model"`
	Android string `json:"android"`
	State   string `json:"state"`
	Error   string `json:"error,omitempty"`
}

// DeviceError turns adb's device-selection failures into the next step for
// both callers: the CLI has -s/ANDROID_SERIAL, Agents have phone_devices and
// the phone tools' serial argument. Other errors pass the message through.
func DeviceError(err error) error {
	message := err.Error()
	blocked := false
	switch {
	case strings.Contains(message, "more than one"):
		message = "连接了多台手机：CLI 用 -s <序列号> 或 ANDROID_SERIAL，Agent 手机工具用 serial 参数（先 phone_devices 查看序列号）"
		blocked = true
	case strings.Contains(message, "unauthorized"):
		message = "手机未授权，请在手机上允许 USB 调试"
		blocked = true
	case strings.Contains(message, "offline"):
		message = "设备离线，请检查 USB 连接"
		blocked = true
	case strings.Contains(message, "no devices") || strings.Contains(message, "device not found") || strings.Contains(message, "no emulators"):
		message = NoDeviceText
		blocked = true
	case strings.Contains(message, "device '") && strings.Contains(message, "not found"):
		message = "没有找到这台手机：先插好并解锁手机，或用 phone_devices 查看当前序列号后重试"
		blocked = true
	case strings.Contains(message, "Mac 上没有找到 adb") || strings.Contains(message, "Mac 上的 adb server 不可用") || strings.Contains(message, "Mac 拒绝打开手机通道"):
		blocked = true
	}
	return &control.Error{Msg: "手机通道不可用：" + message, Code: control.CodeDisconnected, Blocked: blocked, Err: err}
}

// NoDeviceText is the next step when adb lists no phone (PM-08): a phone
// that never had USB debugging on shows no 「允许 USB 调试」 prompt at all.
const NoDeviceText = "没有发现 Android 手机：用能传数据的 USB 线把手机连到 Mac；第一次用要先在手机「设置 → 关于手机」里连点「版本号」7 次打开开发者选项，再在「开发者选项」里打开「USB 调试」；解锁手机，在弹出的「允许 USB 调试」里点允许，再重试"

// ValidSerial reports whether a device serial may be sent to adbd.
func ValidSerial(s string) bool { return serialPatern.MatchString(s) }

// DeviceStream selects one serial and opens an adb service without starting a
// local adb server. Closing/cancelling this connection stops that service.
func DeviceStream(ctx context.Context, socket, serial, service string) (net.Conn, error) {
	if serial != "" && !ValidSerial(serial) {
		return nil, usage("设备序列号无效：%q", serial)
	}
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, DeviceError(err)
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	fail := func(err error) (net.Conn, error) { stop(); c.Close(); return nil, DeviceError(ctxIOError(ctx, err)) }
	c.SetDeadline(time.Now().Add(requestWait))
	br := bufio.NewReader(c)
	transport := "host:transport-any"
	if serial != "" {
		transport = "host:transport:" + serial
	}
	for _, r := range []string{transport, service} {
		if _, err = c.Write(encodeRequest(r)); err != nil {
			return fail(err)
		}
		if err = readStatus(br); err != nil {
			return fail(err)
		}
	}
	c.SetDeadline(time.Time{})
	return &cancelConn{bufferedConn: &bufferedConn{Conn: c, r: br}, stop: stop}, nil
}

type cancelConn struct {
	*bufferedConn
	stop func() bool
}

func (c *cancelConn) Close() error { c.stop(); return c.bufferedConn.Close() }

// Devices refreshes on every call, including hot-plug and authorization changes.
// Metadata probes are bounded and independent, so an offline phone cannot stall
// other devices. Per-device probe failures are returned on that device.
func Devices(ctx context.Context, socket string) ([]Device, error) {
	list, err := Query(ctx, socket, "host:devices-l")
	if err != nil {
		return nil, DeviceError(err)
	}
	devices := make([]Device, 0)
	for _, line := range strings.Split(list, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		d := Device{Serial: f[0], State: f[1]}
		for _, field := range f[2:] {
			if v, ok := strings.CutPrefix(field, "model:"); ok {
				d.Model = strings.ReplaceAll(v, "_", " ")
			}
		}
		if d.State == "unauthorized" {
			d.Error = "请在手机上允许 USB 调试"
		}
		if d.State == "offline" {
			d.Error = "设备离线，请检查 USB 连接"
		}
		devices = append(devices, d)
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	for i := range devices {
		if devices[i].State != "device" {
			continue
		}
		slots <- struct{}{}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			defer func() { <-slots }()
			probe, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			o, err := Run(probe, socket, devices[i].Serial, "getprop ro.product.model; getprop ro.build.version.release")
			if err != nil {
				devices[i].Error = err.Error()
				return
			}
			if o.Failed() || len(o.Stdout) > 4096 {
				devices[i].Error = "读取设备信息失败"
				return
			}
			b := []byte(o.Stdout)
			fields := strings.Split(strings.TrimSpace(string(b)), "\n")
			if len(fields) < 2 {
				devices[i].Error = "设备信息不完整"
				return
			}
			devices[i].Model = strings.TrimSpace(fields[0])
			devices[i].Android = strings.TrimSpace(fields[1])
		}(i)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("刷新设备已取消：%w", err)
	}
	return devices, nil
}
