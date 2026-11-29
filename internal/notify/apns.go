package notify

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/http2"
)

// APNSConfig is local server configuration, never an API input or response.
// One signed app environment/topic is served by one daemon.
type APNSConfig struct {
	KeyID       string `json:"keyID"`
	TeamID      string `json:"teamID"`
	KeyFile     string `json:"keyFile"`
	Topic       string `json:"topic"`
	Environment string `json:"environment"`
}

type APNSClient struct {
	cfg  APNSConfig
	key  *ecdsa.PrivateKey
	http *http.Client
	mu   sync.Mutex
	jwt  string
	iat  int64
}

// LoadAPNS returns nil when the optional local config is absent. Bad config
// fails explicitly without printing private file bytes or key paths.
func LoadAPNS(path string) (*APNSClient, error) {
	b, err := readAPNSPrivate(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("APNs 配置不可读或权限不是 0600")
	}
	var cfg APNSConfig
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if d.Decode(&cfg) != nil || d.Decode(new(any)) != io.EOF || !apnsWord(cfg.KeyID) || !apnsWord(cfg.TeamID) ||
		!apnsTopic(cfg.Topic) || !apnsEnvironment(cfg.Environment) || cfg.KeyFile == "" {
		return nil, errors.New("APNs 配置需要有效 keyID/teamID/keyFile/topic/environment")
	}
	keyPath := cfg.KeyFile
	if !filepath.IsAbs(keyPath) {
		keyPath = filepath.Join(filepath.Dir(path), keyPath)
	}
	b, err = readAPNSPrivate(keyPath)
	if err != nil {
		return nil, errors.New("APNs 私钥不可读或权限不是 0600")
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return nil, errors.New("APNs 私钥需要 PKCS8 P-256 PEM")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	key, ok := k.(*ecdsa.PrivateKey)
	if err != nil || !ok || key.Curve != elliptic.P256() {
		return nil, errors.New("APNs 私钥需要 PKCS8 P-256 PEM")
	}
	return &APNSClient{cfg: cfg, key: key, http: &http.Client{
		Timeout:       10 * time.Second,
		Transport:     &http2.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, ReadIdleTimeout: time.Minute, PingTimeout: 15 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func readAPNSPrivate(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > 64<<10 {
		return nil, errors.New("invalid APNs private file")
	}
	return io.ReadAll(io.LimitReader(f, 64<<10))
}

func apnsWord(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for _, c := range s {
		if c < 'A' || c > 'Z' {
			if c < '0' || c > '9' {
				return false
			}
		}
	}
	return true
}

func apnsTopic(s string) bool {
	if s == "" || len(s) > 255 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-') {
			return false
		}
	}
	return true
}

func apnsEnvironment(s string) bool { return s == "sandbox" || s == "production" }
func apnsToken(s string) bool {
	if len(s) < 32 || len(s) > 512 || len(s)%2 != 0 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func (c *APNSClient) token(now time.Time) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.jwt != "" && now.Unix() >= c.iat && now.Unix()-c.iat < 40*60 {
		return c.jwt, nil
	}
	header, _ := json.Marshal(map[string]string{"alg": "ES256", "kid": c.cfg.KeyID})
	claims, _ := json.Marshal(map[string]any{"iss": c.cfg.TeamID, "iat": now.Unix()})
	enc := base64.RawURLEncoding
	part := enc.EncodeToString(header) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(part))
	r, s, err := ecdsa.Sign(rand.Reader, c.key, sum[:])
	if err != nil {
		return "", errors.New("APNs 签名失败")
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	c.jwt, c.iat = part+"."+enc.EncodeToString(sig), now.Unix()
	return c.jwt, nil
}

type terminalDeliveryError struct {
	reason     string
	unregister bool
}

func (e *terminalDeliveryError) Error() string { return e.reason }

func pushBody(event string) string {
	switch event {
	case EventAgentQuestion:
		return "Agent needs your reply."
	case EventAgentError:
		return "Agent encountered an error."
	case EventAgentDone:
		return "Agent finished."
	default:
		return "Agent needs your attention."
	}
}

func (c *APNSClient) send(ctx context.Context, d *PushDevice, m Message, now time.Time) (int, int, error) {
	if d.Environment != c.cfg.Environment || d.Topic != c.cfg.Topic || !apnsToken(d.Token) {
		return 0, 0, &terminalDeliveryError{reason: "APNs 注册与本地签名配置不匹配"}
	}
	jwt, err := c.token(now)
	if err != nil {
		return 0, 0, err
	}
	body, err := json.Marshal(map[string]any{
		"aps": map[string]any{"alert": map[string]string{"title": "Argo", "body": pushBody(m.Event)}, "sound": "default"},
		"argo": map[string]any{"v": 1, "hostID": d.HostID, "deviceID": d.DeviceID, "registrationID": d.RegistrationID,
			"workspace": m.WS, "run": m.Run, "event": m.Event, "eventID": m.EventID},
	})
	if err != nil {
		return 0, 0, err
	}
	host := "https://api.push.apple.com"
	if d.Environment == "sandbox" {
		host = "https://api.sandbox.push.apple.com"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, host+"/3/device/"+d.Token, bytes.NewReader(body))
	if err != nil {
		return 0, 0, errors.New("APNs 请求无效")
	}
	req.Header.Set("authorization", "bearer "+jwt)
	req.Header.Set("content-type", "application/json")
	req.Header.Set("apns-topic", c.cfg.Topic)
	req.Header.Set("apns-push-type", "alert")
	req.Header.Set("apns-priority", "10")
	req.Header.Set("apns-expiration", "0")
	req.Header.Set("apns-collapse-id", eventIdentity("apns", m.EventID))
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, 0, errors.New("APNs 连接失败")
	}
	defer resp.Body.Close()
	if resp.ProtoMajor != 2 {
		return resp.StatusCode, 0, &terminalDeliveryError{reason: "APNs 需要 HTTP/2"}
	}
	if resp.StatusCode == http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return resp.StatusCode, 0, nil
	}
	var answer struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&answer)
	if resp.StatusCode == 410 || answer.Reason == "BadDeviceToken" || answer.Reason == "Unregistered" {
		return resp.StatusCode, 0, &terminalDeliveryError{reason: "APNs 设备 token 已失效", unregister: true}
	}
	msg := "APNs HTTP " + strconv.Itoa(resp.StatusCode)
	if resp.StatusCode == 429 || resp.StatusCode >= 500 {
		return resp.StatusCode, 0, errors.New(msg)
	}
	return resp.StatusCode, 0, &terminalDeliveryError{reason: msg}
}

// postPush never exposes provider responses, device tokens or private key data.
func (s *Service) postPush(t Target, m Message) (int, int, error) {
	if s.opts.APNS == nil {
		return 0, 0, &terminalDeliveryError{reason: "APNs 未配置"}
	}
	if s.opts.DeviceActive == nil {
		return 0, 0, &terminalDeliveryError{reason: "设备认证不可用"}
	}
	ok, err := s.opts.DeviceActive(t.Push.DeviceID)
	if err != nil {
		return 0, 0, errors.New("读取配对设备失败")
	}
	if !ok {
		return 0, 0, &terminalDeliveryError{reason: "设备配对已注销", unregister: true}
	}
	ctx, cancel := context.WithTimeout(s.ctx, s.opts.Timeout)
	defer cancel()
	return s.opts.APNS.send(ctx, t.Push, m, s.now())
}

// Avoid accidental token disclosure through generic webhook views/exports.
func isPush(t Target) bool { return t.Kind == KindAPNS }

func samePush(a, b Target) bool {
	return a.Push != nil && b.Push != nil && *a.Push == *b.Push
}

func normalizedPushToken(s string) string { return strings.ToLower(s) }
