package browser

import (
	"strings"
	"testing"
)

func TestActionFeedbackReportsScopedRelocation(t *testing.T) {
	for _, op := range []string{"click", "hover"} {
		out := Format(op, map[string]any{"relocated": map[string]any{
			"from": "f2e12", "to": "f2e19", "locator": `internal:role=button[name="展开"s]`,
		}})
		for _, text := range []string{"目标已重新定位", "@f2e12 → @f2e19", "原语义范围唯一匹配", "展开"} {
			if !strings.Contains(out, text) {
				t.Fatalf("%s feedback lacks %q: %s", op, text, out)
			}
		}
	}
	if out := Format("click", map[string]any{}); strings.Contains(out, "重新定位") {
		t.Fatal("ordinary click claims relocation", out)
	}
}

func TestActionFeedbackSaysWhenRelocatedByRoleAndName(t *testing.T) {
	out := Format("click", map[string]any{"relocated": map[string]any{
		"from": "e12", "to": "e40", "role": "button", "name": "提交", "locator": `internal:role=button[name="提交"s]`, "via": "role+name",
	}})
	for _, text := range []string{"已按 role/name 重新定位", "@e12 → @e40", "button「提交」"} {
		if !strings.Contains(out, text) {
			t.Fatalf("lacks %q: %s", text, out)
		}
	}
	if strings.Contains(out, "原语义范围") {
		t.Fatalf("a document-level match claimed the scoped wording: %s", out)
	}
}

func TestFormatListsWhatAnActionChanged(t *testing.T) {
	effect := map[string]any{
		"changed": []any{
			map[string]any{"ref": "e3", "role": "textbox", "name": "任务名称", "value": "每日汇总"},
			map[string]any{"ref": "e5", "role": "combobox", "name": "类型", "value": "批处理"},
			map[string]any{"ref": "e6", "role": "textbox", "name": "密码", "masked": true},
			map[string]any{"ref": "e7", "role": "checkbox", "name": "同意", "checked": true},
			map[string]any{"ref": "e8", "role": "combobox", "name": "区域", "selected": []any{"华北", "华东"}},
		},
		"dialogs": map[string]any{
			"opened": []any{map[string]any{
				"role": "dialog", "name": "新建任务", "text": "填写任务信息",
				"fields":  []any{map[string]any{"ref": "e20", "role": "textbox", "name": "名称", "required": true}},
				"buttons": []any{map[string]any{"ref": "e21", "name": "确定"}},
			}},
			"closed": []any{map[string]any{"role": "dialog", "name": "提示"}},
		},
		"options": map[string]any{"total": float64(30), "items": []any{
			map[string]any{"ref": "e30", "role": "option", "name": "批处理", "selected": true},
			map[string]any{"ref": "e31", "role": "option", "name": "流式"},
		}},
		"errors":  []any{map[string]any{"ref": "e3", "role": "textbox", "name": "任务名称", "message": "必填"}},
		"buttons": []any{map[string]any{"ref": "e21", "name": "提交"}, map[string]any{"ref": "e22", "name": "取消"}},
	}
	got := Format("fill", map[string]any{"effect": effect})
	for _, want := range []string{
		`状态变化：textbox "任务名称" [ref=e3] 值="每日汇总"`,
		`状态变化：combobox "类型" [ref=e5] 值="批处理"`,
		`状态变化：textbox "密码" [ref=e6] 已变化（内容不回显）`,
		`状态变化：checkbox "同意" [ref=e7] checked=true`,
		`已选="华北、华东"`,
		`弹出对话框：dialog "新建任务"：填写任务信息`,
		`  - 输入 textbox "名称" [ref=e20] 必填`,
		`  - 按钮 button "确定" [ref=e21]`,
		`对话框已关闭：dialog "提示"`,
		"出现 30 个选项（列前 2 个，缩小范围用 find --root）：",
		`  - option "批处理" [ref=e30] 已选中`,
		`校验错误：textbox "任务名称" [ref=e3]：必填`,
		`表单按钮：button "提交" [ref=e21]；button "取消" [ref=e22]`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "每日汇总") && strings.Contains(got, "密码 值") {
		t.Fatalf("masked value leaked:\n%s", got)
	}
	if empty := Format("fill", map[string]any{}); strings.Contains(empty, "状态变化") || strings.Contains(empty, "校验错误") {
		t.Fatalf("a write without effect printed one:\n%s", empty)
	}
}
