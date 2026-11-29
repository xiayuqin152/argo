package phone

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestIOSMCPSelectsPlatformAndDoesNotAdvertiseAndroidInput(t *testing.T) {
	var got Request
	m := MCP{Call: func(_ context.Context, p Request) (json.RawMessage, error) {
		got = p
		return json.RawMessage(`{"devices":[{"serial":"iphone-id","model":"iPhone","platform":"ios","ios":"17.0","state":"connected"}]}`), nil
	}}
	result := m.call(context.Background(), "phone_devices", map[string]any{"platform": "ios"})
	if got.Platform != "ios" || got.Op != "devices" {
		t.Fatalf("request %+v", got)
	}
	raw, _ := json.Marshal(result)
	if !strings.Contains(string(raw), "iOS 17.0") {
		t.Fatalf("result %s", raw)
	}
	x, y := 1, 2
	if err := validate(Request{Platform: "ios", Op: "tap", X: &x, Y: &y}); err == nil || !strings.Contains(err.Error(), "WebDriverAgent") {
		t.Fatalf("unsupported iOS input: %v", err)
	}
}
