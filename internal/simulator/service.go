// Package simulator carries iOS Simulator operations over the paired Mac
// capability channel. It never executes a local tool or targets a real phone.
package simulator

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/png"
	"regexp"
	"strings"
	"unicode/utf8"
)

type Service struct {
	Connected func() bool
	Request   func(context.Context, string, any) (json.RawMessage, error)
}

var uuid = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var workspace = regexp.MustCompile(`^[A-Za-z0-9_-]{1,200}$`)
var bundle = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,254}$`)

// Validate bounds every public argument before it enters the Mac channel.
// The Mac independently verifies device membership, leases and file access.
func Validate(op, ws string, args map[string]any) error {
	if !workspace.MatchString(ws) {
		return fmt.Errorf("工作区标识无效")
	}
	allowed := map[string]bool{}
	fields := func(keys ...string) {
		for _, k := range keys {
			allowed[k] = true
		}
	}
	str := func(key string) string { s, _ := args[key].(string); return s }
	needUUID := func(k string) error {
		if !uuid.MatchString(str(k)) {
			return fmt.Errorf("%s 必须是完整的 Simulator 标识", k)
		}
		return nil
	}
	switch op {
	case "devices", "status":
	case "connect":
		fields("udid", "session")
		if err := needUUID("udid"); err != nil {
			return err
		}
		if _, ok := args["session"]; ok {
			if err := needUUID("session"); err != nil {
				return err
			}
		}
	case "disconnect", "screenshot":
		fields("session")
		if err := needUUID("session"); err != nil {
			return err
		}
	case "install":
		fields("session", "path")
		p := str("path")
		if !strings.HasPrefix(p, "/") || !strings.HasSuffix(p, ".app") || len(p) > 4096 || strings.ContainsAny(p, "\x00\r\n") {
			return fmt.Errorf("请填写 Mac 上已有的 .app 绝对路径")
		}
	case "launch":
		fields("session", "bundleId")
		if !bundle.MatchString(str("bundleId")) {
			return fmt.Errorf("App 标识无效，如 com.example.MyApp")
		}
	case "input":
		fields("session", "kind")
		switch str("kind") {
		case "tap", "swipe":
			fields("x", "y")
			coords := []string{"x", "y"}
			if str("kind") == "swipe" {
				fields("x2", "y2", "duration")
				coords = append(coords, "x2", "y2")
				n, ok := args["duration"].(float64)
				if !ok || n < 50 || n > 2000 || n != float64(int(n)) {
					return fmt.Errorf("滑动时长须为 50–2000 毫秒的整数")
				}
			}
			for _, k := range coords {
				n, ok := args[k].(float64)
				if !ok || !(n >= 0 && n <= 1) {
					return fmt.Errorf("%s 须为画面内 0–1 的坐标", k)
				}
			}
		case "text":
			fields("text")
			s := str("text")
			if s == "" || len(s) > 4096 || !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
				return fmt.Errorf("文本须为 1–4096 字节")
			}
		case "button":
			fields("button")
			switch str("button") {
			case "home", "lock", "keyboard", "enter", "backspace":
			default:
				return fmt.Errorf("不支持的模拟器按键")
			}
		default:
			return fmt.Errorf("不支持的模拟器输入")
		}
	default:
		return fmt.Errorf("不支持的模拟器操作")
	}
	if op == "input" || op == "launch" || op == "install" {
		if err := needUUID("session"); err != nil {
			return err
		}
	}
	for k := range args {
		if !allowed[k] {
			return fmt.Errorf("%s 不接受参数 %s", op, k)
		}
	}
	return nil
}

func (s *Service) Call(ctx context.Context, op, ws string, args map[string]any) (json.RawMessage, error) {
	if err := Validate(op, ws, args); err != nil {
		return nil, err
	}
	if s == nil || s.Connected == nil || !s.Connected() {
		if op == "devices" || op == "status" {
			return json.Marshal(map[string]any{"available": false, "code": "mac_disconnected", "message": "尚未连接 Mac。请在 Mac 上打开 Argo，连接当前远程，再打开 Mac 能力中的「手机」。", "devices": []any{}, "session": nil})
		}
		return nil, fmt.Errorf("Mac 通道已断开，请在 Mac 上的 Argo 恢复连接后重新连接模拟器")
	}
	payload := map[string]any{"workspace": ws}
	for k, v := range args {
		payload[k] = v
	}
	raw, err := s.Request(ctx, "simulator."+op, payload)
	if err != nil {
		return nil, err
	}
	if !json.Valid(raw) {
		return nil, fmt.Errorf("Mac 返回的模拟器结果不是合法 JSON")
	}
	if op == "screenshot" {
		var frame struct {
			PNG     string `json:"png"`
			Session string `json:"session"`
			UDID    string `json:"udid"`
			Width   int    `json:"width"`
			Height  int    `json:"height"`
		}
		if err := json.Unmarshal(raw, &frame); err != nil {
			return nil, err
		}
		if frame.Session != args["session"] || !uuid.MatchString(frame.UDID) || len(frame.PNG) > (8<<20)*4/3+4 {
			return nil, fmt.Errorf("模拟器画面的连接标识或大小无效")
		}
		data, err := base64.StdEncoding.DecodeString(frame.PNG)
		if err != nil || len(data) > 8<<20 {
			return nil, fmt.Errorf("模拟器画面不是有效 PNG")
		}
		cfg, err := png.DecodeConfig(bytes.NewReader(data))
		if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 16384 || cfg.Height > 16384 || cfg.Width != frame.Width || cfg.Height != frame.Height {
			return nil, fmt.Errorf("模拟器画面尺寸或 PNG 无效")
		}
	}
	return raw, nil
}
