package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/appupdate"
	"loom/internal/server"
	"loom/internal/workspace"
)

func TestAppVerifyCommandTextAndJSON(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	published, err := appupdate.Publish(cliZip(t, "88"), "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := appCommand([]string{"verify", "--json"}, &out); err != nil {
		t.Fatal(err)
	}
	var got appVerifyResult
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("JSON output: %v\n%s", err, out.String())
	}
	if !got.OK || got.Manifest != published || got.ZIPEntries != 2 || got.Serve != nil {
		t.Fatalf("verification = %+v", got)
	}
	out.Reset()
	if err := appCommand([]string{"verify", "--arch", "arm64"}, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"校验通过：Argo 更新包（arm64）", "build 88", "sha256：", "CRC 全部通过", "需要时加 --serve"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("text output missing %q:\n%s", want, out.String())
		}
	}
	if err := appCommand([]string{"verify", "--arch", "mips"}, &out); commandExitCode(err) != 2 {
		t.Fatalf("invalid arch exit = %d, err = %v", commandExitCode(err), err)
	}
	var help bytes.Buffer
	if err := appCommand([]string{"--help"}, &help); !errors.Is(err, flag.ErrHelp) || !strings.Contains(help.String(), "argo app verify") {
		t.Fatalf("app help omitted verify: %v\n%s", err, help.String())
	}
}

func TestAppVerifyCommandRejectsCorruptZIP(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	m, err := appupdate.Publish(cliZip(t, "89"), "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := appupdate.Dir()
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(dir, m.File)
	body, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	body[0] ^= 1
	if err := os.WriteFile(name, body, 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := appCommand([]string{"verify"}, &out); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("corrupt ZIP verification: %v", err)
	}
}

func TestAppVerifyReadOnlyProbeSetupDoesNotCreateState(t *testing.T) {
	state := filepath.Join(t.TempDir(), "missing", "state")
	t.Setenv("XDG_STATE_HOME", state)
	if _, _, err := appVerifyServeTarget(); err == nil {
		t.Fatal("missing serve accepted")
	}
	if _, err := appVerifyToken(""); err == nil {
		t.Fatal("missing token accepted")
	}
	if _, err := os.Stat(state); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("probe setup created state directory: %v", err)
	}
}

func TestVerifyAppServeRejectsNon206Range(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	published, err := appupdate.Publish(cliZip(t, "92"), "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/app/latest":
			_ = json.NewEncoder(w).Encode(published)
		case "/api/app/download":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte{0})
		default:
			http.NotFound(w, r)
		}
	})
	ln, port := testListener(t, 0)
	httpServer := &httptest.Server{Listener: ln, Config: &http.Server{Handler: handler}}
	httpServer.Start()
	t.Cleanup(httpServer.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := verifyAppServe(ctx, port, strings.Repeat("0", 64), published); err == nil || !strings.Contains(err.Error(), "download Range 返回 HTTP 200") {
		t.Fatalf("non-206 Range response accepted: %v", err)
	}
}

func TestVerifyAppServeAgainstRealServer(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	published, err := appupdate.Publish(cliZip(t, "90"), "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	const token = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	store := workspace.OpenAt(filepath.Join(t.TempDir(), "workspaces.json"))
	s, err := server.New(token, store, nil, nil, "/bin/false")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	ln, port := testListener(t, 0)
	httpServer := &httptest.Server{Listener: ln, Config: &http.Server{Handler: s.Handler()}}
	httpServer.Start()
	t.Cleanup(httpServer.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, err := verifyAppServe(ctx, port, token, published)
	if err != nil {
		t.Fatal(err)
	}
	if got.LatestStatus != http.StatusOK || got.RangeStatus != http.StatusPartialContent ||
		got.ContentRange != "bytes 0-0/"+strconv.FormatInt(published.Size, 10) || got.ETag != `"`+published.SHA256+`"` {
		t.Fatalf("serve verification = %+v", got)
	}
	if _, err := verifyAppServe(ctx, port, strings.Repeat("0", 64), published); err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("bad token probe: %v", err)
	}
	if _, err := appupdate.Publish(cliZip(t, "91"), "", "", "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyAppServe(ctx, port, token, published); err == nil || !strings.Contains(err.Error(), "与磁盘索引不一致") {
		t.Fatalf("changed latest probe: %v", err)
	}
}
