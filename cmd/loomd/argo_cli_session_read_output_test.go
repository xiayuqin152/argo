package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"unicode/utf8"

	"loom/internal/argocli"
	"loom/internal/control"
)

func TestArgoCLISessionReadOutputRoundTrip(t *testing.T) {
	if isolate(t) {
		return
	}
	cliHome(t)
	const source = "synthetic-source/界+%?&="
	const profile = "Fixture 中"
	const start = int64(9007199254740993)
	const end = int64(9223372036854775807)
	text := strings.Repeat("界😀\n", 9000) + "完整输出尾部"
	want := struct {
		Source, Profile, Text string
		Start, End            int64
		Skipped               int
		PreviewTruncated      bool
	}{source, profile, text, start, end, 1, true}
	raw, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	c := control.NewServer()
	defer c.Close()
	requests := make(chan argocli.Request, 3)
	c.Handle("cli.request", func(_ context.Context, req control.Request) (any, error) {
		var request argocli.Request
		if err := json.Unmarshal(req.Params, &request); err != nil {
			return nil, err
		}
		requests <- request
		return argocli.Response{Status: http.StatusOK, Body: raw}, nil
	})
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(socket); err != nil {
		t.Fatal(err)
	}
	for _, action := range []struct{ cli, endpoint string }{
		{"show", "details"}, {"transcript", "transcript"}, {"handoff", "handoff"},
	} {
		args := []string{"session", action.cli, "synthetic-id", "--ws", "synthetic-workspace", "--engine", "codex", "--source", source, "--profile", profile}
		if action.cli == "transcript" {
			args = append(args, "--after", "9007199254740993")
		}
		var out strings.Builder
		if err := argoCLI(args, nil, &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		got := want
		got.Text, got.Source, got.Start, got.End = "", "", 0, 0
		if err := json.Unmarshal([]byte(out.String()), &got); err != nil || got != want || !utf8.ValidString(out.String()) {
			t.Fatalf("%s changed output: bytes=%d start=%d end=%d error=%v", action.cli, out.Len(), got.Start, got.End, err)
		}
		request := <-requests
		u, err := url.Parse(request.Path)
		if err != nil || request.Method != http.MethodGet || len(request.Body) != 0 || u.Path != "/api/sessions/synthetic-id/"+action.endpoint {
			t.Fatalf("%s dispatched an unexpected request: %+v %v", action.cli, request, err)
		}
		if q := u.Query(); q.Get("ws") != "synthetic-workspace" || q.Get("source") != source || q.Get("profile") != profile || q.Get("engine") != "codex" || action.cli == "transcript" && q.Get("after") != "9007199254740993" {
			t.Fatalf("%s changed source/profile/cursor: %s", action.cli, request.Path)
		}
	}
	if len(requests) != 0 {
		t.Fatal("read command dispatched an extra request")
	}
}
