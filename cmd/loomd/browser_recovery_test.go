package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"loom/internal/browser"
	"loom/internal/control"
)

// The host's public error carries the recovery text. Both CLI and MCP must
// keep it, together with the existing failure exit/code, on the failed tab.
func TestBrowserRecoveryMessageReachesCLIAndMCP(t *testing.T) {
	cliHome(t)
	message := "fill @f2e15 无法执行（已等待 5 秒）：元素滚动后仍不在可见区域内；下一步：argo-cli browser --tab t7 snapshot --max 80 确认目标与滚动容器；用同一 --tab 的 scroll 主动滚动后，重新 find/snapshot 获取当前 ref，再重试原操作"
	calls := make(chan browser.Params, 2)
	srv := control.NewServer()
	srv.Handle(browser.Method, func(_ context.Context, r control.Request) (any, error) {
		var p browser.Params
		if err := json.Unmarshal(r.Params, &p); err != nil {
			return nil, err
		}
		calls <- p
		return nil, &control.Error{Msg: message, Code: control.CodeFailed}
	})
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Listen(socket); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	_, err = capture(t, func() error {
		return browserCommand([]string{"--tab", "t7", "fill", "@f2e15", "private-input"})
	})
	var cliError *control.Error
	if !errors.As(err, &cliError) || cliError.Code != control.CodeFailed || cliError.Msg != message {
		t.Fatalf("CLI changed actionability error: %#v", err)
	}
	if p := <-calls; p.Op != "fill" || p.Tab != "t7" {
		t.Fatalf("CLI targeted another tab: %+v", p)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	finished := make(chan struct{})
	m := &browser.MCP{Call: browserCall}
	go func() {
		defer close(finished)
		m.Serve(ctx, inR, outW)
		outW.Close()
	}()
	t.Cleanup(func() {
		cancel()
		inW.Close()
		inR.Close()
		outR.Close()
		outW.Close()
		select {
		case <-finished:
		case <-time.After(time.Second):
			t.Error("MCP recovery fixture did not exit")
		}
	})
	if _, err := fmt.Fprintln(inW, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"browser_fill","arguments":{"tab":"t7","ref":"@f2e15","text":"private-input"}}}`); err != nil {
		t.Fatal(err)
	}
	var reply struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.NewDecoder(outR).Decode(&reply); err != nil {
		t.Fatal(err)
	}
	if !reply.Result.IsError || len(reply.Result.Content) != 1 || reply.Result.Content[0].Text != cliError.Msg {
		t.Fatalf("MCP changed CLI recovery message: %+v", reply)
	}
	if strings.Contains(reply.Result.Content[0].Text, "private-input") {
		t.Fatal("action input leaked into recovery text")
	}
	if p := <-calls; p.Op != "fill" || p.Tab != "t7" {
		t.Fatalf("MCP targeted another tab: %+v", p)
	}
}

// An access denial is an operation failure, not a CLI syntax error. Exercise
// argo-cli's real browser route over the private control transport; no Mac,
// page, authorization grant or browser routing state is involved.
func TestArgoCLIBrowserOpenPreservesAccessDenial(t *testing.T) {
	cliHome(t)
	const denial = "这台远程的浏览器没有经远程出网，不能打开远程上的环回地址（127.0.0.1）。请用系统浏览器经隧道打开。"
	calls := make(chan browser.Params, 2)
	srv := control.NewServer()
	srv.Handle(browser.Method, func(_ context.Context, r control.Request) (any, error) {
		var p browser.Params
		if err := json.Unmarshal(r.Params, &p); err != nil {
			return nil, err
		}
		calls <- p
		var args struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(p.Args, &args); err != nil {
			return nil, err
		}
		if args.URL == "http://127.0.0.1:34300" {
			return nil, &control.Error{Msg: denial, Code: control.CodeFailed}
		}
		return nil, &control.Error{Msg: "命令格式不对", Code: control.CodeUsage}
	})
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Listen(socket); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })

	_, err = capture(t, func() error {
		return argoCLI([]string{"browser", "open", "http://127.0.0.1:34300"}, strings.NewReader(""), io.Discard, io.Discard)
	})
	var cliError *control.Error
	if !errors.As(err, &cliError) || cliError.Code != control.CodeFailed || cliError.Msg != denial || commandExitCode(err) != 1 {
		t.Fatalf("CLI folded the access denial into usage: %#v", err)
	}
	if p := <-calls; p.Op != "open" || !strings.Contains(string(p.Args), `"url":"http://127.0.0.1:34300"`) {
		t.Fatalf("CLI changed open params: %+v", p)
	}

	_, err = capture(t, func() error {
		return argoCLI([]string{"browser", "open", "https://malformed.test/"}, strings.NewReader(""), io.Discard, io.Discard)
	})
	if !errors.As(err, &cliError) || cliError.Code != control.CodeUsage || cliError.Msg != "命令格式不对" || commandExitCode(err) != 2 {
		t.Fatalf("genuine downstream format error lost usage: %#v", err)
	}
	<-calls

	// A genuinely malformed CLI invocation fails locally and never reaches the
	// transport; it must remain distinguishable from the semantic denial above.
	_, err = capture(t, func() error {
		return argoCLI([]string{"browser", "open"}, strings.NewReader(""), io.Discard, io.Discard)
	})
	if !errors.As(err, &cliError) || cliError.Code != control.CodeUsage || !strings.Contains(cliError.Msg, "open") || commandExitCode(err) != 2 {
		t.Fatalf("malformed CLI open lost usage: %#v", err)
	}
	select {
	case p := <-calls:
		t.Fatalf("malformed CLI open reached transport: %+v", p)
	default:
	}
}
