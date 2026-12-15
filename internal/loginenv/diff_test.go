package loginenv

import (
	"loom/internal/redact"
	"strings"
	"testing"
)

func TestDigestOmitsIgnoredHashesButKeepsLauncherNames(t *testing.T) {
	d := DigestOf([]string{"LOOM_RUN_ID=run", "ARGO_CLI_COMMAND=cli", "OTEL_EXPORTER_OTLP_HEADERS=token",
		"PWD=/tmp", "TERM_PROGRAM=Other", "EDITOR=vim"})
	if len(d.Hash) != 1 || d.Hash["EDITOR"] == "" {
		t.Fatalf("unexpected comparison hashes: %v", d.Hash)
	}
	if got := strings.Join(d.Inherited, ","); got != "TERM_PROGRAM" {
		t.Fatalf("inherited = %q", got)
	}
}

// FT64-04: what the session info and loomd doctor say about an environment
// against a fresh login shell.
func TestCompareWithTheLoginShell(t *testing.T) {
	login := DigestOf([]string{"PATH=/home/u/go/bin:/usr/bin", "GOPATH=/home/u/go", "https_proxy=http://u:s3cret-pass@proxy:3128",
		"EDITOR=vim", "LOOM_RUN_ID=x"})
	agent := DigestOf([]string{"PATH=/adb:/usr/bin", "https_proxy=http://proxy:8080/?token=abcdef123456", "EDITOR=vim",
		"LANG=C.UTF-8", "TERM=xterm-256color", "LOOM_RUN_ID=r", "CLAUDE_CODE_SSE_PORT=1",
		"PAGER=cat", "CODEX_CI=1", "GIT_PAGER=less", "SECRET_TOKEN=abc"})
	d := Compare(agent, login)
	if strings.Join(d.Missing, ",") != "GOPATH" {
		t.Errorf("missing %q", d.Missing)
	}
	if len(d.Changed) != 2 || d.Changed[0].Key != "PATH" || d.Changed[0].Detail != "少了 /home/u/go/bin" ||
		d.Changed[1].Key != "https_proxy" || d.Changed[1].Detail != "Agent：http://proxy:8080/?token=*** · 登录 shell：http://***@proxy:3128" {
		t.Errorf("changed %+v", d.Changed)
	}
	if strings.Join(d.Inherited, ",") != "CODEX_CI,PAGER" {
		t.Errorf("inherited %q", d.Inherited)
	}
	sum := d.Summary()
	if sum != "少了：GOPATH；不同：PATH（少了 /home/u/go/bin）、https_proxy（Agent：http://proxy:8080/?token=*** · 登录 shell：http://***@proxy:3128）；继承自启动它的终端或会话：CODEX_CI、PAGER" {
		t.Errorf("summary %q", sum)
	}
	for _, leak := range []string{"s3cret", "abc"} { // values only via hash or redacted
		if strings.Contains(sum, leak) {
			t.Errorf("summary shows %q", leak)
		}
	}
	// Only PATH entries Argo put in front: no difference.
	same := Compare(DigestOf([]string{"PATH=/adb:/home/u/go/bin:/usr/bin", "EDITOR=vim"}), DigestOf([]string{"PATH=/home/u/go/bin:/usr/bin", "EDITOR=vim"}))
	if !same.Empty() || same.Summary() != "" {
		t.Errorf("same %+v", same)
	}
	many := Diff{Missing: []string{"A", "B", "C", "D", "E", "F", "G"}}
	if many.Summary() != "少了：A、B、C、D、E 等 7 个" {
		t.Errorf("%q", many.Summary())
	}
}

// BG246-01, BG259-01: a proxy's password never shows, with or without the
// scheme, whatever characters it holds.
func TestDisplayMasksProxyCredentials(t *testing.T) {
	for in, want := range map[string]string{
		"http://alice:s3cret@proxy.example:3128": "http://" + redact.Mask + "@proxy.example:3128",
		"alice:s3cret@proxy.example:3128":        redact.Mask + "@proxy.example:3128",
		"socks5://alice@proxy.example:1080":      "socks5://" + redact.Mask + "@proxy.example:1080",
		"proxy.example:3128":                     "proxy.example:3128",
		"http://proxy.example:3128":              "http://proxy.example:3128",
		// BG259-01: unencoded / # ? % in the password make url.Parse fail.
		"http://user:pa#ss@proxy:8080":    "http://" + redact.Mask + "@proxy:8080",
		"http://user:pa/ss@proxy:8080":    "http://" + redact.Mask + "@proxy:8080",
		"http://user:pa?ss@proxy:8080":    "http://" + redact.Mask + "@proxy:8080",
		"http://user:50%off@proxy:8080":   "http://" + redact.Mask + "@proxy:8080",
		"user:p@ss/w#rd@proxy:8080":       redact.Mask + "@proxy:8080",
		"http://u:pw@proxy:1 mail@x.test": "http://" + redact.Mask + "@proxy:1 mail@x.test", // up to the first space
		"socks5h://u:%zz@proxy:1080/":     "socks5h://" + redact.Mask + "@proxy:1080/",
	} {
		if got := display("https_proxy", in); got != want {
			t.Errorf("display(%q) = %q, want %q", in, got, want)
		}
	}
}
