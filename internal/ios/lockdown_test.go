package ios

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
)

func TestServiceFramingUsesBigEndianLengthAndBinaryPlist(t *testing.T) {
	var wire bytes.Buffer
	in := PlistDict{"ScreenShotData": []byte{0, 1, 2, 255}, "Devices": []any{PlistDict{"DeviceID": uint64(7)}}}
	if err := writeServicePlist(&wire, in); err != nil {
		t.Fatal(err)
	}
	data := wire.Bytes()
	if int(binary.BigEndian.Uint32(data[:4])) != len(data)-4 || string(data[4:12]) != "bplist00" {
		t.Fatal("wrong service framing")
	}
	value, err := readServicePlist(&wire)
	if err != nil {
		t.Fatal(err)
	}
	out := value.(map[string]any)
	if !bytes.Equal(out["ScreenShotData"].([]byte), []byte{0, 1, 2, 255}) {
		t.Fatal("plist data changed")
	}
	if _, err := readServicePlist(bytes.NewReader([]byte{0, 0, 0, 10, 1})); err != io.ErrUnexpectedEOF {
		t.Fatalf("truncated frame: %v", err)
	}
}

func TestLockdownStartServiceUsesTopLevelPortAndSSL(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	done := make(chan error, 1)
	go func() {
		_, err := readServicePlist(server)
		if err == nil {
			err = writeServicePlist(server, PlistDict{"Request": "StartService", "Port": uint64(49152), "EnableServiceSSL": true})
		}
		done <- err
	}()
	service, err := (&LockdownClient{conn: client}).StartService(screenshotrService)
	if err != nil || service.Port != 49152 || !service.SSL {
		t.Fatalf("service %+v %v", service, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// lockdownFake answers each request with answer(request) until the client
// closes; a nil answer closes the connection without replying.
func lockdownFake(t *testing.T, answer func(PlistDict) PlistDict) *LockdownClient {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() { client.Close(); server.Close() })
	go func() {
		for {
			v, err := readServicePlist(server)
			if err != nil {
				return
			}
			reply := answer(v.(map[string]any))
			if reply == nil {
				server.Close()
				return
			}
			if writeServicePlist(server, reply) != nil {
				return
			}
		}
	}()
	return &LockdownClient{conn: client}
}

// Each lockdownd error name needs its own next step. The old text sent every
// failure (locked phone, untrusted Mac, missing developer image) to the same
// 「解锁并信任 Mac…开发者镜像」 sentence.
func TestLockdownErrorsNameTheNextStepPerCode(t *testing.T) {
	want := map[string][]string{
		"PasswordProtected":            {"解锁 iPhone"},
		"PasscodeRequired":             {"解锁 iPhone"},
		"PairingDialogResponsePending": {"点「信任」", "锁屏密码"},
		"UserDeniedPairing":            {"不信任", "重新连接"},
		"InvalidHostID":                {"配对记录", "还原位置与隐私"},
		"InvalidConnection":            {"拔插数据线"},
		"SessionActive":                {"拔插数据线", "Xcode"},
		"ServiceProhibited":            {"屏幕使用时间", "VPN 与设备管理"},
		"MCProtected":                  {"屏幕使用时间", "描述文件"},
		"SomethingNew":                 {"没有这个错误码的处理建议"},
	}
	steps := map[string]string{}
	for code, phrases := range want {
		lock := lockdownFake(t, func(PlistDict) PlistDict { return PlistDict{"Error": code} })
		err := lock.Validate()
		var le *LockdownError
		if !errors.As(err, &le) || le.Code != code || le.Request != "QueryType" {
			t.Fatalf("%s: %T %v", code, err, err)
		}
		if !strings.Contains(err.Error(), "iOS QueryType 失败："+code+"；") {
			t.Errorf("%s: the error must name the request and the code: %v", code, err)
		}
		for _, p := range phrases {
			if !strings.Contains(err.Error(), p) {
				t.Errorf("%s: no %q in %v", code, p, err)
			}
		}
		if strings.Contains(err.Error(), "截图服务还需要开发者模式") {
			t.Errorf("%s: the catch-all developer image advice came back: %v", code, err)
		}
		steps[code] = le.nextStep()
	}
	// Two codes may share advice (the same fix), but the locked phone, the trust
	// dialog, the pairing record, restrictions and a dead connection may not.
	for _, pair := range [][2]string{
		{"PasswordProtected", "PairingDialogResponsePending"}, {"PasswordProtected", "InvalidHostID"},
		{"UserDeniedPairing", "InvalidHostID"}, {"InvalidConnection", "ServiceProhibited"}, {"SomethingNew", "PasswordProtected"},
	} {
		if steps[pair[0]] == steps[pair[1]] {
			t.Errorf("%s and %s share one next step: %s", pair[0], pair[1], steps[pair[0]])
		}
	}
}

// InvalidService on the screenshot service depends on the iOS version: before
// 17 the developer image is the fix; from 17 on the service is gone and no
// Mac-side step brings it back, so the message must not send the user to mount
// an image.
func TestLockdownInvalidServiceAdviceFollowsTheIOSVersion(t *testing.T) {
	for _, tc := range []struct {
		name, version string
		valuesFail    bool
		want, reject  []string
	}{
		{"iOS 16", "16.7.2", false, []string{"开发者镜像", "开发者模式", "Xcode"}, []string{"RSD", "不再通过这条旧通道"}},
		{"iOS 17", "17.4.1", false, []string{"iOS 17 及以上", "不再通过这条旧通道", "RSD", "Take Screenshot"}, []string{"然后重试"}},
		{"iOS 26", "26.0", false, []string{"不再通过这条旧通道", "RSD"}, []string{"然后重试"}},
		{"version unreadable", "", true, []string{"没能读到 iOS 版本", "iOS 16 及以下", "开发者镜像", "iOS 17 及以上", "RSD"}, nil},
	} {
		lock := lockdownFake(t, func(req PlistDict) PlistDict {
			switch req["Request"] {
			case "StartService":
				return PlistDict{"Error": "InvalidService"}
			case "GetValue":
				if tc.valuesFail {
					return PlistDict{"Error": "GetProhibited"}
				}
				return PlistDict{"Value": PlistDict{"ProductVersion": tc.version}}
			}
			return PlistDict{"Error": "unexpected"}
		})
		_, err := lock.StartService(screenshotrService)
		var le *LockdownError
		if !errors.As(err, &le) || le.Code != "InvalidService" || le.Service != screenshotrService || le.IOS != tc.version {
			t.Fatalf("%s: %T %+v", tc.name, err, err)
		}
		for _, w := range tc.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s: no %q in %v", tc.name, w, err)
			}
		}
		for _, w := range tc.reject {
			if strings.Contains(err.Error(), w) {
				t.Errorf("%s: must not say %q: %v", tc.name, w, err)
			}
		}
	}
}

// The version lookup is for InvalidService only: any other StartService error
// costs no extra round trip, and the service name stays on the error.
func TestLockdownStartServiceErrorOtherThanInvalidServiceDoesNotQueryVersion(t *testing.T) {
	var requests []string
	lock := lockdownFake(t, func(req PlistDict) PlistDict {
		requests = append(requests, fmt.Sprint(req["Request"]))
		return PlistDict{"Error": "PasswordProtected"}
	})
	_, err := lock.StartService(screenshotrService)
	var le *LockdownError
	if !errors.As(err, &le) || le.Service != screenshotrService || le.IOS != "" || len(requests) != 1 {
		t.Fatalf("%v %+v requests=%v", err, le, requests)
	}
}
