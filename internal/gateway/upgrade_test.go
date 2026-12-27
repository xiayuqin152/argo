package gateway

import (
	"strings"
	"testing"
)

func TestGatewayOnlyAcceptsConnections(t *testing.T) {
	c := newEnv(t, nil).pair()
	ctl := c.mustOpen(map[string]any{"op": "control"})
	defer ctl.conn.Close()
	hello := readMsg(t, ctl)
	caps, ok := hello["capabilities"].([]any)
	if !ok || len(caps) == 0 {
		t.Fatalf("missing capabilities: %v", hello)
	}
	for _, op := range caps {
		if op == "upgrade" || op == "upgrade-preflight" {
			t.Fatalf("advertised a package upload: %v", caps)
		}
	}
	if _, sent := hello["rolledBack"]; sent {
		t.Fatal("sent local rollback history to a client")
	}
	// Older clients get a local command without having to send any bytes.
	o, err := c.open(map[string]any{"op": "upgrade", "sha256": strings.Repeat("1", 64), "size": 32 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer o.conn.Close()
	msg, _ := o.reply["error"].(string)
	if o.reply["ok"] != false || o.reply["code"] != CodeUnavailable || !strings.Contains(msg, "argo update") {
		t.Fatalf("legacy upgrade: %v", o.reply)
	}
	c.mustOpen(map[string]any{"op": "token"}).conn.Close()
}
