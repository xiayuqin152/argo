package browser

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestBrokerKeepsActionabilityRecoveryAndTimeoutCode(t *testing.T) {
	e, f := sessionBrowser(t)
	c := Caller{WS: "w1", Run: "recovery"}
	page, _ := sessionOpenPage(t, e, f, c, "https://a.test/", false)
	message := "click @e12 无法执行（已等待 5 秒）：点击位置被其他元素遮挡；下一步：argo-cli browser --tab " + page.ID + " snapshot --viewport --max 80 查看遮挡；按页面状态处理后，重新 find/snapshot 获取当前 ref，再重试原操作"
	ch := e.doAsync(c, Params{Op: "click", Tab: page.ID, Args: json.RawMessage(`{"ref":"e12"}`)})
	m := f.nextCommand()
	f.send(map[string]any{"type": "reply", "id": f.commandID(m), "ok": false, "code": "timeout", "error": message})
	result := <-ch
	var failure *Fault
	if !errors.As(result.err, &failure) || failure.Message != message || failure.Code != "timeout" || failure.Exit != 1 || failure.Status != 504 {
		t.Fatalf("actionability error changed: %v", result.err)
	}
}
