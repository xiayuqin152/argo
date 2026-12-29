package browser

import (
	"strings"
	"testing"
	"time"
)

func TestFormatSnapshotTextAndCrashedParity(t *testing.T) {
	got := Format("snapshot", map[string]any{"snapshot": "line1\nline2\n\n"})
	if got != "line1\nline2\n" {
		t.Fatalf("small snapshot = %q, want %q", got, "line1\nline2\n")
	}

	big := strings.Repeat("row\n", bigSnapshotLines+1)
	gotBig := Format("snapshot", map[string]any{"snapshot": big, "crashed": true})
	if !strings.HasPrefix(gotBig, crashedNotice+"row\n") {
		t.Fatalf("crashed big snapshot prefix wrong:\n%s", gotBig[:min(len(gotBig), 200)])
	}
	if !strings.Contains(gotBig, "[快照 121 行；") {
		t.Fatalf("missing big snapshot hint:\n%s", gotBig[len(gotBig)-200:])
	}

	gotText := Format("text", map[string]any{"text": "hello\nworld\n\n", "crashed": true})
	wantText := crashedNotice + "hello\nworld\n"
	if gotText != wantText {
		t.Fatalf("text = %q, want %q", gotText, wantText)
	}

	gotClick := Format("click", map[string]any{"snapshot": "snap-body\n\n", "crashed": true})
	wantClick := crashedNotice + "已点击\nsnap-body\n"
	if gotClick != wantClick {
		t.Fatalf("click with snapshot = %q, want %q", gotClick, wantClick)
	}
}

func TestFormatConsoleAndNetworkByteParity(t *testing.T) {
	ts := time.Date(2026, 11, 2, 10, 20, 30, 0, time.UTC)
	localStamp := ts.Local().Format("15:04:05")

	consoleOut := Format("console", map[string]any{
		"entries": []any{
			map[string]any{
				"seq":   float64(1),
				"at":    ts.Format(time.RFC3339Nano),
				"level": "error",
				"frame": "iframe#1",
				"text":  "boom",
				"stack": "at a()\nat b()\n\n",
			},
			// Empty at must preserve two spaces after #seq.
			map[string]any{
				"seq":      float64(2),
				"at":       "",
				"level":    "warn",
				"frameURL": "https://example.com/" + strings.Repeat("x", 100),
				"text":     "careful",
			},
		},
		"last": float64(2),
	})
	wantConsole := "#" + "1 " + localStamp + " [error] [iframe#1] boom\n    at a()\n    at b()\n" +
		"#2  [warn] [frame " + clip("https://example.com/"+strings.Repeat("x", 100), 80) + "] careful\n" +
		"[最新序号 2；下次加 --since 2 只看新的]\n"
	if consoleOut != wantConsole {
		t.Fatalf("console:\ngot:  %q\nwant: %q", consoleOut, wantConsole)
	}

	netOut := Format("network", map[string]any{
		"entries": []any{
			// Full fields + redirect + multi-line body.
			map[string]any{
				"seq":         float64(10),
				"at":          ts.Format(time.RFC3339Nano),
				"frame":       "sub",
				"method":      "POST",
				"status":      float64(500),
				"contentType": "application/json",
				"size":        float64(42),
				"duration":    float64(15),
				"url":         "https://api.test/submit",
				"redirect":    "https://api.test/login",
				"body":        "line1\nline2\n",
			},
			// Empty extra + empty at: must preserve double spaces after #seq and between status and url.
			map[string]any{
				"seq":    float64(11),
				"at":     "",
				"method": "GET",
				"status": float64(200),
				"url":    "https://api.test/empty-extra",
			},
			// Error overrides status.
			map[string]any{
				"seq":    float64(12),
				"at":     "raw-at",
				"method": "GET",
				"error":  "net::ERR_FAILED",
				"url":    "https://api.test/fail",
			},
			// Status edge cases: >= 1e6, fractional, nil, string.
			map[string]any{
				"seq":    float64(13),
				"at":     "t",
				"method": "GET",
				"status": float64(1e6),
				"url":    "https://api.test/big",
			},
			map[string]any{
				"seq":    float64(14),
				"at":     "t",
				"method": "GET",
				"status": float64(200.5),
				"url":    "https://api.test/frac",
			},
			map[string]any{
				"seq":    float64(15),
				"at":     "t",
				"method": "GET",
				"status": nil,
				"url":    "https://api.test/nil",
			},
			map[string]any{
				"seq":    float64(16),
				"at":     "t",
				"method": "GET",
				"status": "pending",
				"url":    "https://api.test/str",
			},
		},
		"last": float64(16),
	})
	wantLines := []string{
		"#10 " + localStamp + " [sub] POST 500 application/json 42B 15ms https://api.test/submit → https://api.test/login\n    响应：line1\n    line2",
		"#11  GET 200  https://api.test/empty-extra",
		"#12 raw-at GET 失败(net::ERR_FAILED)  https://api.test/fail",
		"#13 t GET 1e+06  https://api.test/big",
		"#14 t GET 200.5  https://api.test/frac",
		"#15 t GET <nil>  https://api.test/nil",
		"#16 t GET pending  https://api.test/str",
	}
	for _, want := range wantLines {
		if !strings.Contains(netOut, want+"\n") {
			t.Fatalf("network missing %q in:\n%s", want, netOut)
		}
	}
}

func TestFormatWriteEffectByteParity(t *testing.T) {
	effect := map[string]any{
		"changed": []any{
			map[string]any{
				"role":     "textbox",
				"name":     "密码",
				"ref":      "e1",
				"masked":   true,
				"value":    "secret",
				"selected": []any{"A", "B"},
				"checked":  true,
				"disabled": false,
			},
			// Missing role must render "<nil>", empty selected renders "".
			map[string]any{
				"name":     "无角色",
				"selected": []any{},
				"expanded": false,
				"pressed":  true,
				"invalid":  true,
			},
		},
		"dialogs": map[string]any{
			"opened": []any{
				map[string]any{
					"role": "dialog",
					"name": "确认提交",
					"text": "确定吗？",
					"fields": []any{
						map[string]any{"role": "textbox", "name": "备注", "ref": "e2", "required": true},
					},
					"buttons": []any{
						map[string]any{"name": "确定", "ref": "e3"},
					},
				},
			},
			"closed": []any{
				map[string]any{"role": "dialog", "name": "旧弹窗"},
			},
		},
		"options": map[string]any{
			"total": float64(5),
			"items": []any{
				map[string]any{"role": "option", "name": "项一", "ref": "o1", "selected": true},
				map[string]any{"role": "option", "name": "项二", "ref": "o2"},
			},
		},
		"errors": []any{
			map[string]any{"role": "textbox", "name": "邮箱", "ref": "e4", "message": "格式不对"},
		},
		"buttons": []any{
			map[string]any{"name": "保存", "ref": "b1"},
			"not-a-map",
			map[string]any{"name": "取消", "ref": "b2"},
		},
	}

	var b strings.Builder
	writeEffect(&b, effect)
	want := strings.Join([]string{
		`状态变化：textbox "密码" [ref=e1] 已变化（内容不回显） 值="secret" 已选="A、B" checked=true disabled=false`,
		`状态变化：<nil> "无角色" 已选="" expanded=false pressed=true invalid=true`,
		`弹出对话框：dialog "确认提交"：确定吗？`,
		`  - 输入 textbox "备注" [ref=e2] 必填`,
		`  - 按钮 button "确定" [ref=e3]`,
		`对话框已关闭：dialog "旧弹窗"`,
		`出现 5 个选项（列前 2 个，缩小范围用 find --root）：`,
		`  - option "项一" [ref=o1] 已选中`,
		`  - option "项二" [ref=o2]`,
		`校验错误：textbox "邮箱" [ref=e4]：格式不对`,
		`表单按钮：button "保存" [ref=b1]；button "取消" [ref=b2]`,
	}, "\n") + "\n"
	if got := b.String(); got != want {
		t.Fatalf("writeEffect:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestFormatHoverMethods(t *testing.T) {
	if got := Format("hover", map[string]any{"method": "native"}); got != "已悬停\n" {
		t.Fatalf("native hover = %q", got)
	}
	got := Format("hover", map[string]any{"method": "dom-synthetic"})
	if !strings.Contains(got, "脚本合成") || !strings.Contains(got, "纯 CSS :hover") {
		t.Fatalf("synthetic hover = %q", got)
	}
}

func TestClipEdgeCases(t *testing.T) {
	cases := []struct {
		s    string
		n    int
		want string
	}{
		{"", 0, ""},
		{"", -3, ""},
		{"abc", 0, "…"},
		{"abc", -1, "…"},
		{"abc", 3, "abc"},
		{"abcd", 3, "abc…"},
		{"你好吗", 3, "你好吗"},
		{"你好吗呀", 3, "你好吗…"},
		{"a你b好", 3, "a你b…"},
	}
	for _, tc := range cases {
		if got := clip(tc.s, tc.n); got != tc.want {
			t.Errorf("clip(%q, %d) = %q, want %q", tc.s, tc.n, got, tc.want)
		}
	}
}
