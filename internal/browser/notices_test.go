package browser

import (
	"strings"
	"testing"
)

func TestActionFeedbackNoticesPreserveSemanticsAndFrame(t *testing.T) {
	t.Parallel()
	out := Format("click", map[string]any{"notices": []any{
		map[string]any{"role": "alert", "text": "保存失败：余额不足", "frame": "f2"},
		map[string]any{"role": "text", "text": "保存成功"},
	}, "page": map[string]any{"url": "https://a/", "title": "客户", "navigated": false}})
	for _, want := range []string{"页面提示（alert） [f2]：保存失败：余额不足", "页面新增文本：保存成功", "页面（未导航）：客户"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %s: %s", want, out)
		}
	}
	if strings.Contains(out, "页面提示（text）") {
		t.Fatalf("plain text was labelled a semantic notice: %s", out)
	}
}

// BG51-01: a result the Mac marked crashed:true starts with the notice, for
// every kind of command, and an ordinary result has no such line.
func TestCrashedResultIsAnnounced(t *testing.T) {
	for _, op := range []string{"click", "snapshot", "eval", "tabs"} {
		got := Format(op, map[string]any{"crashed": true, "snapshot": "- button", "value": 1.0, "tabs": []any{}})
		if !strings.HasPrefix(got, "注意：这个标签的网页进程崩溃过，Argo 已重新加载") {
			t.Fatalf("%s: %q", op, got)
		}
	}
	if got := Format("click", map[string]any{"page": map[string]any{"url": "u", "title": "t"}}); strings.Contains(got, "崩溃") {
		t.Fatalf("plain result: %q", got)
	}
}
