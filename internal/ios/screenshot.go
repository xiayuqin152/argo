package ios

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const screenshotrService = "com.apple.mobile.screenshotr"

type ScreenshotClient struct{ mux *UsbmuxClient }

func NewScreenshotClient(socket string) *ScreenshotClient {
	return &ScreenshotClient{mux: NewUsbmuxClient(socket)}
}
func (s *ScreenshotClient) Devices(ctx context.Context) ([]Device, error) {
	devices, err := s.mux.ListDevices(ctx)
	if err != nil {
		return nil, err
	}
	for i := range devices {
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		lock, err := NewLockdownClient(probe, s.mux, devices[i].ID)
		if err == nil {
			var values map[string]any
			values, err = lock.Values()
			if err == nil {
				if name := plistString(values, "DeviceName"); name != "" {
					devices[i].Model = name
				}
				devices[i].IOS = plistString(values, "ProductVersion")
			}
			lock.Close()
		}
		cancel()
		if err != nil {
			devices[i].Error = err.Error()
		}
	}
	return devices, nil
}
func (s *ScreenshotClient) Capture(ctx context.Context, serial string) ([]byte, error) {
	devices, err := s.mux.ListDevices(ctx)
	if err != nil {
		return nil, err
	}
	var selected *Device
	for i := range devices {
		if serial != "" && devices[i].UDID != serial {
			continue
		}
		if selected != nil {
			return nil, fmt.Errorf("连接了多台 iOS 设备，请先 phone_devices(platform=ios)，再指定 serial")
		}
		selected = &devices[i]
	}
	if selected == nil {
		return nil, fmt.Errorf("没有找到这台 iOS 设备，请用数据线连接到 Mac 并解锁、信任")
	}
	lock, err := NewLockdownClient(ctx, s.mux, selected.ID)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if err := lock.Validate(); err != nil {
		return nil, err
	}
	if err := lock.StartSession(s.mux, selected.UDID); err != nil {
		return nil, err
	}
	service, err := lock.StartService(screenshotrService)
	if err != nil {
		var le *LockdownError
		if errors.As(err, &le) && le.Code == "InvalidService" && rsdScreenshotVersion(le.IOS) {
			// The helper opens its own paired session. Release this session before
			// it starts, rather than leaving two active sessions on the phone.
			lock.Close()
			return captureRSDScreenshot(ctx, s.mux.socket, *selected)
		}
		return nil, err
	}
	conn, err := s.mux.Connect(ctx, selected.ID, service.Port)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if service.SSL {
		conn, err = pairedTLS(ctx, conn, lock.pair)
		if err != nil {
			return nil, err
		}
	}
	return requestScreenshot(ctx, conn)
}
