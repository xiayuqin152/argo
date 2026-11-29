package desktop

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// swiftRegistrationFixture is produced and asserted byte-for-byte by
// DesktopRegistrationWireTests. Replaying it here proves the Go registration
// contract accepts the field names, kinds and op order the Swift session
// layer emits, not only a Go-authored approximation.
const swiftRegistrationFixture = "../../mac/Tests/LoomKitTests/Fixtures/desktop-registration.json"

func TestSwiftRegistrationFixtureIsAccepted(t *testing.T) {
	raw, err := os.ReadFile(swiftRegistrationFixture)
	if err != nil {
		t.Fatalf("read Swift fixture: %v", err)
	}
	var messages []map[string]any
	if err := json.Unmarshal(raw, &messages); err != nil {
		t.Fatalf("decode Swift fixture: %v", err)
	}
	if len(messages) != 5 {
		t.Fatalf("fixture has %d messages, want 5", len(messages))
	}

	var remoteHits atomic.Int64
	remote := upstream(t, tokenB, func(w http.ResponseWriter, r *http.Request) {
		remoteHits.Add(1)
		writeJSON(w, 200, map[string]string{"owner": "remote", "path": r.URL.Path})
	})
	remoteEndpoint := strings.TrimPrefix(remote.URL, "http://")

	h := newHarness(t, Options{})
	localEndpoint := strings.TrimPrefix(h.srv.URL, "http://")

	c, _, err := websocket.Dial(h.ctx,
		"ws"+strings.TrimPrefix(h.srv.URL, "http")+prefix+"/register",
		&websocket.DialOptions{HTTPHeader: http.Header{
			"Authorization": {"Bearer " + mainToken},
			"Origin":        {h.srv.URL},
		}, HTTPClient: h.client})
	if err != nil {
		t.Fatalf("dial registration: %v", err)
	}
	defer c.CloseNow()

	// The fixture carries canonical loopback ports and tokens. Substitute the
	// live test endpoints; every other field, including the Swift field names
	// and the op order, is replayed unchanged.
	for _, m := range messages {
		switch m["op"] {
		case "register":
			if m["kind"] == "local" {
				m["endpoint"] = localEndpoint
				m["bearer"] = mainToken
			} else {
				m["endpoint"] = remoteEndpoint
				m["bearer"] = tokenB
			}
		}
		body, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("encode %v: %v", m["op"], err)
		}
		if err := c.Write(h.ctx, websocket.MessageText, body); err != nil {
			t.Fatalf("write %v: %v", m["op"], err)
		}
		readCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, replyBody, err := c.Read(readCtx)
		cancel()
		if err != nil {
			t.Fatalf("read reply for %v: %v", m["op"], err)
		}
		var out reply
		if err := json.Unmarshal(replyBody, &out); err != nil || !out.OK {
			t.Fatalf("%v rejected: %s (%v)", m["op"], replyBody, err)
		}
	}

	// The final fixture op is unregister: the remote route must be gone and
	// no credential retained. The local declaration remains.
	_, body := h.request("GET", prefix, nil)
	var hosts []Host
	if err := json.Unmarshal(body, &hosts); err != nil {
		t.Fatalf("directory: %v", err)
	}
	ids := map[string]string{}
	for _, host := range hosts {
		ids[host.ID] = host.Kind
	}
	if ids["11111111-1111-1111-1111-111111111111"] != "local" {
		t.Fatalf("local declaration missing after replay: %s", body)
	}
	if _, ok := ids["22222222-2222-2222-2222-222222222222"]; ok {
		t.Fatalf("unregistered remote still in directory: %s", body)
	}
	if remoteHits.Load() != 0 {
		t.Fatalf("unregistered remote received %d requests", remoteHits.Load())
	}
}

// TestSwiftRegistrationFixtureMidSequence proves the offline/register pair is
// actually accepted in the middle of the fixture and that a re-registered
// remote serves a request while online.
func TestSwiftRegistrationFixtureMidSequence(t *testing.T) {
	raw, err := os.ReadFile(swiftRegistrationFixture)
	if err != nil {
		t.Fatalf("read Swift fixture: %v", err)
	}
	var messages []map[string]any
	if err := json.Unmarshal(raw, &messages); err != nil {
		t.Fatalf("decode Swift fixture: %v", err)
	}
	if len(messages) < 4 {
		t.Fatalf("fixture has %d messages, want at least 4", len(messages))
	}

	var remoteHits atomic.Int64
	remote := upstream(t, tokenB, func(w http.ResponseWriter, r *http.Request) {
		remoteHits.Add(1)
		writeJSON(w, 200, map[string]string{"owner": "remote", "path": r.URL.Path})
	})
	h := newHarness(t, Options{})

	c, _, err := websocket.Dial(h.ctx,
		"ws"+strings.TrimPrefix(h.srv.URL, "http")+prefix+"/register",
		&websocket.DialOptions{HTTPHeader: http.Header{
			"Authorization": {"Bearer " + mainToken},
			"Origin":        {h.srv.URL},
		}, HTTPClient: h.client})
	if err != nil {
		t.Fatalf("dial registration: %v", err)
	}
	defer c.CloseNow()

	for i, m := range messages[:4] {
		if m["op"] == "register" {
			if m["kind"] == "local" {
				m["endpoint"] = strings.TrimPrefix(h.srv.URL, "http://")
				m["bearer"] = mainToken
			} else {
				m["endpoint"] = strings.TrimPrefix(remote.URL, "http://")
				m["bearer"] = tokenB
			}
		}
		body, _ := json.Marshal(m)
		if err := c.Write(h.ctx, websocket.MessageText, body); err != nil {
			t.Fatalf("message %d: %v", i, err)
		}
		_, replyBody, err := c.Read(h.ctx)
		if err != nil {
			t.Fatalf("reply %d: %v", i, err)
		}
		var out reply
		if err := json.Unmarshal(replyBody, &out); err != nil || !out.OK {
			t.Fatalf("message %d (%v) rejected: %s", i, m["op"], replyBody)
		}
	}

	// The fourth fixture message registered the remote again.
	resp, body := h.request("GET", prefix+"/22222222-2222-2222-2222-222222222222/projects", nil)
	if resp.StatusCode != 200 || remoteHits.Load() != 1 {
		t.Fatalf("re-registered remote: status=%d hits=%d body=%s", resp.StatusCode, remoteHits.Load(), body)
	}
	if !strings.Contains(string(body), "/api/projects") {
		t.Fatalf("remote did not receive the leaf path: %s", body)
	}
}
