package channel

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestA2Gen(t *testing.T) {
	out := os.Getenv("A2GEN_OUT")
	if out == "" {
		t.Skip("A2GEN_OUT unset")
	}
	e := newTestEnv(t, 41)
	e.rev.set("mac-5", echoServer(t))
	if _, err := e.m.Open(context.Background(), Spec{Name: "mac-5", Kind: FromMac, Target: "127.0.0.1:5"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Open(context.Background(), Spec{Name: "dev-3000", Kind: ToMac, Port: 3000}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(e.dir, "channels.json"))
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(out, "state", "channels", "channels.json")
	os.MkdirAll(filepath.Dir(dst), 0700)
	if err := os.WriteFile(dst, b, 0600); err != nil {
		t.Fatal(err)
	}
}
