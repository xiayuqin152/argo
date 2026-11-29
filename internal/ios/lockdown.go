package ios

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"howett.net/plist"
)

const lockdownPort = 62078

type pairRecord struct {
	HostID            string
	SystemBUID        string
	HostCertificate   []byte
	HostPrivateKey    []byte
	DeviceCertificate []byte
	EscrowBag         []byte
}
type LockdownClient struct {
	conn net.Conn
	pair pairRecord
	ctx  context.Context
}

func NewLockdownClient(ctx context.Context, mux *UsbmuxClient, deviceID int) (*LockdownClient, error) {
	conn, err := mux.Connect(ctx, deviceID, lockdownPort)
	if err != nil {
		return nil, err
	}
	return &LockdownClient{conn: conn, ctx: ctx}, nil
}
func (l *LockdownClient) Close() error { return l.conn.Close() }
func (l *LockdownClient) request(req PlistDict) (map[string]any, error) {
	req["Label"] = "Argo"
	if err := writeServiceFormat(l.conn, req, plist.XMLFormat); err != nil {
		return nil, err
	}
	value, err := readServicePlist(l.conn)
	if err != nil {
		return nil, err
	}
	response, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("lockdownd 响应不是字典")
	}
	if code := plistString(response, "Error"); code != "" {
		return nil, &LockdownError{Request: fmt.Sprint(req["Request"]), Code: code}
	}
	return response, nil
}

// LockdownError is an error name lockdownd answered a request with (the names
// are libimobiledevice's lockdown.c error table). Each one needs a different
// step from the user, so Error names the step instead of one catch-all.
type LockdownError struct {
	Request string // lockdownd request type, e.g. StartService
	Code    string // lockdownd's error name, e.g. InvalidService
	Service string // the service a StartService asked for
	// IOS is the iPhone's ProductVersion when lockdownd would tell it; the
	// InvalidService advice depends on it.
	IOS string
}

func (e *LockdownError) Error() string {
	return fmt.Sprintf("iOS %s 失败：%s；%s", e.Request, e.Code, e.nextStep())
}

// iosMajor is the major version of IOS, or 0 when unknown.
func (e *LockdownError) iosMajor() int {
	major, _, _ := strings.Cut(e.IOS, ".")
	n, _ := strconv.Atoi(major)
	return n
}

func (e *LockdownError) nextStep() string {
	switch e.Code {
	case "PasswordProtected", "PasscodeRequired":
		return "iPhone 处于锁定状态：解锁 iPhone 并保持亮屏后重试"
	case "PairingDialogResponsePending":
		return "iPhone 正在等你确认：解锁 iPhone，在「要信任此电脑吗？」里点「信任」并输入锁屏密码，然后重试"
	case "UserDeniedPairing":
		return "iPhone 上点了「不信任」：拔下数据线重新连接，在「要信任此电脑吗？」里点「信任」"
	case "InvalidHostID", "InvalidPairRecord":
		return "iPhone 不认这台 Mac 的配对记录：拔下数据线重新连接并点「信任」；仍不行时，在 iPhone「设置 → 通用 → 传输或还原 iPhone → 还原 → 还原位置与隐私」后再连接并信任"
	case "InvalidConnection", "SessionActive":
		return "与 iPhone 的连接状态已失效：拔插数据线后重试；仍出现时关闭同时连着这台 iPhone 的其他工具（Xcode、Finder）"
	case "ServiceProhibited", "MCProtected", "GetProhibited", "SetProhibited":
		return "iPhone 禁止了这项操作：在「设置 → 屏幕使用时间 → 内容和隐私访问限制」和「设置 → 通用 → VPN 与设备管理」里检查限制与描述文件，并用数据线（不要用无线连接）重试"
	case "InvalidService":
		return e.invalidServiceStep()
	}
	return "Argo 没有这个错误码的处理建议；解锁 iPhone、重新插拔数据线并点「信任」后重试"
}

// The legacy screenshot service needs a developer disk image, and iOS 17 moved
// the developer services behind a RemoteXPC tunnel that lockdownd does not
// serve (pymobiledevice3 docs "iOS 17+ Developer Services via Tunnel" and its
// services/screenshot.py; libimobiledevice issue #1465), so a mounted image no
// longer brings this service back there.
const (
	xcodeScreenshot = "可在 Xcode 的 Window → Devices and Simulators 里选中这台 iPhone，点 Take Screenshot 手动截图"
	devImageSteps   = "先打开 iPhone 的开发者模式（设置 → 隐私与安全性 → 开发者模式，iOS 16 起），再用 Xcode 连接这台 iPhone（Window → Devices and Simulators 会自动准备开发者镜像），然后重试"
	noLegacyShot    = "iOS 17 及以上的 iPhone 不再通过这条旧通道提供截图。iOS 17.4 及以上使用 RSD 截图后端；iOS 17.0–17.3 的远程 USB 截图暂不支持"
)

func (e *LockdownError) invalidServiceStep() string {
	if e.Service != screenshotrService {
		return "iPhone 没有提供 " + e.Service + " 服务；解锁并信任这台 Mac 后重试，需要开发者镜像的服务先用 Xcode 连接这台 iPhone"
	}
	switch major := e.iosMajor(); {
	case major >= 17:
		return noLegacyShot + "；" + xcodeScreenshot
	case major > 0:
		return "iPhone 没有提供截图服务：截图需要 iPhone 挂载开发者镜像。" + devImageSteps
	}
	return "iPhone 没有提供截图服务（没能读到 iOS 版本）。iOS 16 及以下是没挂载开发者镜像：" + devImageSteps +
		"。" + noLegacyShot + "；" + xcodeScreenshot
}
func (l *LockdownClient) Validate() error {
	response, err := l.request(PlistDict{"Request": "QueryType"})
	if err != nil {
		return err
	}
	if plistString(response, "Type") != "com.apple.mobile.lockdown" {
		return fmt.Errorf("lockdownd 类型异常")
	}
	return nil
}
func (l *LockdownClient) Values() (map[string]any, error) {
	response, err := l.request(PlistDict{"Request": "GetValue"})
	if err != nil {
		return nil, err
	}
	value, ok := response["Value"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("iOS 设备信息无效")
	}
	return value, nil
}
func (l *LockdownClient) StartSession(mux *UsbmuxClient, serial string) error {
	response, err := mux.request(l.ctx, PlistDict{"MessageType": "ReadPairRecord", "PairRecordID": serial})
	if err != nil {
		return err
	}
	data, ok := response["PairRecordData"].([]byte)
	if !ok || len(data) == 0 {
		return fmt.Errorf("iPhone 尚未与 Mac 配对；解锁 iPhone 并点信任，再在 Argo 中允许读取配对记录")
	}
	if _, err := plist.Unmarshal(data, &l.pair); err != nil {
		return fmt.Errorf("iOS 配对记录格式错误")
	}
	if l.pair.HostID == "" {
		return fmt.Errorf("iOS 配对记录缺少 HostID，请在 Mac 上重新配对")
	}
	if l.pair.SystemBUID == "" {
		response, err := mux.request(l.ctx, PlistDict{"MessageType": "ReadBUID"})
		if err != nil {
			return err
		}
		l.pair.SystemBUID = plistString(response, "BUID")
	}
	if l.pair.SystemBUID == "" {
		return fmt.Errorf("usbmux 缺少 SystemBUID")
	}
	response, err = l.request(PlistDict{"Request": "StartSession", "HostID": l.pair.HostID, "SystemBUID": l.pair.SystemBUID})
	if err != nil {
		return err
	}
	if plistString(response, "SessionID") == "" {
		return fmt.Errorf("iOS 没有返回配对会话 ID")
	}
	if ssl, _ := response["EnableSessionSSL"].(bool); ssl {
		var secure net.Conn
		secure, err = pairedTLS(l.ctx, l.conn, l.pair)
		if err == nil {
			l.conn = secure
		}
	}
	return err
}

type ServicePort struct {
	Port int
	SSL  bool
}

func (l *LockdownClient) StartService(name string) (ServicePort, error) {
	req := PlistDict{"Request": "StartService", "Service": name}
	if len(l.pair.EscrowBag) > 0 {
		req["EscrowBag"] = l.pair.EscrowBag
	}
	response, err := l.request(req)
	if err != nil {
		var le *LockdownError
		if errors.As(err, &le) {
			le.Service = name
			if le.Code == "InvalidService" {
				// The advice depends on the iOS version. Best effort: without it
				// the message covers both cases.
				if values, verr := l.Values(); verr == nil {
					le.IOS = plistString(values, "ProductVersion")
				}
			}
		}
		return ServicePort{}, err
	}
	port := int(plistInt(response, "Port"))
	if port <= 0 || port > 65535 {
		return ServicePort{}, fmt.Errorf("iOS 未返回有效服务端口")
	}
	ssl, _ := response["EnableServiceSSL"].(bool)
	return ServicePort{Port: port, SSL: ssl}, nil
}
func pairedTLS(ctx context.Context, conn net.Conn, pair pairRecord) (net.Conn, error) {
	host, err := tls.X509KeyPair(pair.HostCertificate, pair.HostPrivateKey)
	if err != nil {
		return nil, fmt.Errorf("Mac 配对证书或私钥无效")
	}
	block, _ := pem.Decode(pair.DeviceCertificate)
	if block == nil {
		return nil, fmt.Errorf("配对记录缺少 iPhone 证书")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("iPhone 配对证书无效")
	}
	expected, err := x509.MarshalPKIXPublicKey(cert.PublicKey)
	if err != nil {
		return nil, err
	}
	pin := sha256.Sum256(expected)
	// Apple uses pairing certificates rather than DNS/CA identity. Verify the
	// device's paired public key explicitly; never accept an arbitrary TLS peer.
	client := tls.Client(conn, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{host}, InsecureSkipVerify: true, VerifyConnection: func(state tls.ConnectionState) error {
		if len(state.PeerCertificates) == 0 {
			return fmt.Errorf("iPhone 没有提供配对证书")
		}
		key, err := x509.MarshalPKIXPublicKey(state.PeerCertificates[0].PublicKey)
		if err != nil {
			return err
		}
		if sha256.Sum256(key) != pin {
			return fmt.Errorf("iPhone TLS 身份与 Mac 配对记录不一致")
		}
		return nil
	}})
	if err := client.HandshakeContext(ctx); err != nil {
		return nil, fmt.Errorf("iOS 配对 TLS 握手失败：%w", err)
	}
	return client, nil
}
