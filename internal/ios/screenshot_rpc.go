package ios

import (
	"context"
	"fmt"
	"net"
)

// DeviceLink 400.0 and ScreenShotData follow libimobiledevice's documented
// screenshotr protocol. Both XML and binary plist replies are accepted.
func requestScreenshot(_ context.Context, conn net.Conn) ([]byte, error) {
	receive := func(message string) ([]any, error) {
		value, err := readServicePlist(conn)
		if err != nil {
			return nil, err
		}
		array, ok := value.([]any)
		if !ok || len(array) == 0 || array[0] != message {
			return nil, fmt.Errorf("iOS DeviceLink 响应异常：需要 %s", message)
		}
		return array, nil
	}
	hello, err := receive("DLMessageVersionExchange")
	if err != nil {
		return nil, err
	}
	if len(hello) < 3 {
		return nil, fmt.Errorf("iOS DeviceLink 版本消息不完整")
	}
	version := plistInt(map[string]any{"major": hello[1]}, "major")
	minor := plistInt(map[string]any{"minor": hello[2]}, "minor")
	if version > 400 || (version == 400 && minor > 0) {
		return nil, fmt.Errorf("iOS DeviceLink 版本不受支持：%d.%d", version, minor)
	}
	if err := writeServicePlist(conn, []any{"DLMessageVersionExchange", "DLVersionsOk", uint64(400)}); err != nil {
		return nil, err
	}
	if _, err := receive("DLMessageDeviceReady"); err != nil {
		return nil, err
	}
	if err := writeServicePlist(conn, []any{"DLMessageProcessMessage", PlistDict{"MessageType": "ScreenShotRequest"}}); err != nil {
		return nil, err
	}
	response, err := receive("DLMessageProcessMessage")
	if err != nil {
		return nil, err
	}
	if len(response) != 2 {
		return nil, fmt.Errorf("iOS 截图响应缺少数据")
	}
	data, ok := response[1].(map[string]any)
	if !ok || plistString(data, "MessageType") != "ScreenShotReply" {
		return nil, fmt.Errorf("iOS 截图响应类型无效")
	}
	image, ok := data["ScreenShotData"].([]byte)
	if !ok || len(image) == 0 || len(image) > 16<<20 {
		return nil, fmt.Errorf("iOS 截图数据缺失或超过 16 MiB")
	}
	return image, nil
}
