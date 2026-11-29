package notify

import (
	"os"
	"path/filepath"
	"testing"
)

func TestA2Gen(t *testing.T) {
	out := os.Getenv("A2GEN_OUT")
	if out == "" {
		t.Skip("A2GEN_OUT unset")
	}
	path := filepath.Join(out, "config", "notify.json")
	os.MkdirAll(filepath.Dir(path), 0700)
	svc, err := New(Options{ConfigFile: path})
	if err != nil {
		t.Fatal(err)
	}
	secret, on := "s3cret", true
	public := "https://dev.example.com"
	if _, err := svc.SetTargets(&public, []TargetRequest{
		{Name: "飞书群", Kind: KindLark, URL: "https://open.feishu.cn/open-apis/bot/v2/hook/x", Secret: &secret, Events: []string{EventAgentQuestion, EventTaskDone}, Enabled: &on},
		{Name: "本机", Kind: KindJSON, URL: "http://127.0.0.1:9/hook", Events: []string{EventAgentQuestion, EventTaskDone}},
	}); err != nil {
		t.Fatal(err)
	}
}
