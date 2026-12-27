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
	"syscall"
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
	if _, _, err := runningServeTarget(); err == nil {
		t.Fatal("missing serve accepted")
	}
	if _, err := readServeToken(filepath.Join(state, "loom", "token")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing token: %v", err)
	}
	if _, err := os.Stat(state); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("probe setup created state directory: %v", err)
	}
}

func TestAppVerifyServeTarget(t *testing.T) {
	for _, mode := range []string{"default", "local"} {
		t.Run(mode, func(t *testing.T) {
			var flags []string
			if mode == "local" {
				flags = []string{"--local", "--token-file", "custom token"}
			}
			cwd := t.TempDir()
			t.Chdir(cwd)
			s := holdStartingServe(t, flags...)
			t.Chdir(t.TempDir())
			state := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom")
			token, record := filepath.Join(state, "token"), "loomd.exec"
			// The digest CLI must select the same instance before issuing a request.
			transport := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = transport })
			requests := 0
			wantToken := strings.Repeat("a", 64)
			http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests++
				if r.URL.Port() != strconv.Itoa(s.Port) || r.Header.Get("Authorization") != "Bearer "+wantToken {
					t.Error("digest used another port or token")
				}
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			})
			digest := func() error {
				_, err := digestRequest(0, "", http.MethodGet, "/api/digest", nil, nil)
				return err
			}
			if mode == "local" {
				const want = "本地 serve 尚未就绪"
				if err := digest(); err == nil || !strings.Contains(err.Error(), want) || requests != 0 || exists(token) {
					t.Errorf("unpublished digest: err=%v requests=%d default token created=%t", err, requests, exists(token))
				}
				if port, path, err := runningServeTarget(); port != 0 || path != "" || err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("unpublished local serve: port=%d path=%q err=%v", port, path, err)
				}
				if _, err := appupdate.Publish(cliZip(t, "93"), "", "", "", false); err != nil {
					t.Fatal(err)
				}
				var out bytes.Buffer
				if err := appCommand([]string{"verify", "--serve", "--json"}, &out); err == nil || !strings.Contains(err.Error(), want) || out.Len() != 0 {
					t.Fatalf("verify --serve returned %q, err=%v", out.String(), err)
				}
				if err := writeLocalStatus(s); err != nil {
					t.Fatal(err)
				}
				token, record = filepath.Join(cwd, "custom token"), "serve-local.json"
			}
			if port, path, err := runningServeTarget(); err != nil || port != s.Port || path != token {
				t.Fatalf("ready: port=%d path=%q err=%v", port, path, err)
			}
			if err := digest(); !errors.Is(err, os.ErrNotExist) || exists(token) || requests != 0 {
				t.Errorf("missing digest token: err=%v requests=%d", err, requests)
			}
			if err := os.WriteFile(token, []byte(wantToken), 0600); err != nil {
				t.Fatal(err)
			}
			if err := digest(); err != nil || requests != 1 {
				t.Errorf("ready digest: err=%v requests=%d", err, requests)
			}
			override := filepath.Join(cwd, "override")
			wantToken = strings.Repeat("b", 64)
			if err := os.WriteFile(override, []byte(wantToken), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := digestRequest(0, override, http.MethodGet, "/api/digest", nil, nil); err != nil || requests != 2 {
				t.Errorf("digest token override: err=%v requests=%d", err, requests)
			}
			// A missing exec record and a corrupt local status must each
			// surface their own cause, even when the PID record is valid.
			path := filepath.Join(state, record)
			if err := os.Rename(path, path+".fixture"); err != nil {
				t.Fatal(err)
			}
			if mode == "default" {
				if _, _, err := runningServeTarget(); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("missing loomd.exec: %v", err)
				}
			}
			if err := os.Symlink(path+".fixture", path); err != nil {
				t.Fatal(err)
			}
			if port, token, err := runningServeTarget(); port != 0 || token != "" || !errors.Is(err, syscall.ELOOP) {
				t.Fatalf("redirected %s: port=%d path=%q err=%v", record, port, token, err)
			}
			if mode == "default" {
				if err := os.WriteFile(filepath.Join(state, "serve-local.json"), []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
				var syntax *json.SyntaxError
				if _, _, err := runningServeTarget(); !errors.As(err, &syntax) {
					t.Fatalf("malformed local status: %v", err)
				}
			}
		})
	}
}

func TestAppVerifyServeTargetLockedPIDNotReady(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	lock, err := lockServePID(syscall.LOCK_EX)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
	if port, path, err := runningServeTarget(); port != 0 || path != "" || err == nil || !strings.Contains(err.Error(), "PID 尚未就绪") {
		t.Fatalf("empty locked PID file: port=%d path=%q err=%v", port, path, err)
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
