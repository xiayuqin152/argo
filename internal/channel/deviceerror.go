package channel

import "strings"

// DeviceOutputError carries text produced by the device (adbd, pm,
// uiautomator, a ROM) separately from the operation summary. Hints are fixed
// by the operation, never derived by scanning the device text: a Chinese ROM
// message saying 「离线」 must not be read as "the phone is offline".
type DeviceOutputError struct {
	Summary string // what failed
	Hint    string // the user's next step, known from the operation
	Output  string // raw device text, already bounded by the caller
	// Cleanup is a follow-up failure after the operation (for example the
	// temporary APK could not be removed). It is part of Error() so a caller
	// that formats the DeviceOutputError cannot drop it.
	Cleanup string
}

func (e *DeviceOutputError) Error() string {
	var b strings.Builder
	b.WriteString(e.Summary)
	if e.Hint != "" {
		b.WriteString("。" + e.Hint)
	}
	if e.Output != "" {
		b.WriteString("\n\n设备输出：\n")
		b.WriteString(e.Output)
	}
	if e.Cleanup != "" {
		b.WriteString("\n\n清理手机上的临时 APK 失败：")
		b.WriteString(e.Cleanup)
	}
	return b.String()
}
