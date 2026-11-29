package gateway

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"
)

// Old deployed gateways have no upload-acceptance reply. Keep this contract:
// header + exactly size bytes -> one final result, or an early header error.
func TestUpgradeDoesNotReplyBeforeCompleteBody(t *testing.T) {
	root := t.TempDir()
	e := newEnv(t, func(o *Options) {
		o.InstallRoot = filepath.Join(root, "versions")
		o.Link = filepath.Join(root, "bin", "argo")
		o.Restart = func(string, string) {}
	})
	c := e.pair()
	conn, err := c.dial()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	body := fakeLoomd("2.0.0", 1)
	sum := sha256.Sum256(body)
	h := map[string]any{"v": 1, "op": "upgrade", "device": c.device, "token": c.token, "sha256": hex.EncodeToString(sum[:]), "size": len(body)}
	line, _ := json.Marshal(h)
	if _, err = conn.Write(append(line, '\n')); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	noReply := func(stage string) {
		t.Helper()
		conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		b, err := reader.ReadByte()
		var timeout net.Error
		if !errors.As(err, &timeout) || !timeout.Timeout() {
			t.Fatalf("%s: gateway replied before body complete: %q, %v", stage, b, err)
		}
		conn.SetReadDeadline(time.Time{})
	}
	noReply("header only")
	if _, err = conn.Write(body[:len(body)-1]); err != nil {
		t.Fatal(err)
	}
	noReply("one byte missing")
	if _, err = conn.Write(body[len(body)-1:]); err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	final, err := reader.ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var reply map[string]any
	if err = json.Unmarshal(final, &reply); err != nil {
		t.Fatal(err)
	}
	if reply["ok"] != true || reply["version"] != "2.0.0" || reply["commit"] != "c0ffee" || reply["path"] == nil {
		t.Fatalf("final result: %s", final)
	}
	if extra, err := reader.ReadBytes('\n'); !errors.Is(err, io.EOF) || len(extra) != 0 {
		t.Fatalf("expected only one result: %q %v", extra, err)
	}
}
