package main

import (
	"context"
	"encoding/json"
	"io"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"loom/internal/argocli"
	"loom/internal/control"
)

func TestArgoCLISessionListSearchPages(t *testing.T) {
	if isolate(t) {
		return
	}
	cliHome(t)
	for _, key := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
		t.Setenv(key, "")
	}
	requests := make(chan argocli.Request, 1)
	c := control.NewServer()
	defer c.Close()
	c.Handle("cli.request", func(_ context.Context, req control.Request) (any, error) {
		var p argocli.Request
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, err
		}
		requests <- p
		u, err := url.Parse(p.Path)
		if err != nil {
			return nil, err
		}
		page := `{"sessions":[{"id":"same-native-id","source":"physical-a"}],"offset":0,"nextOffset":1,"total":2}`
		if u.Query().Get("offset") == "1" {
			page = `{"sessions":[{"id":"same-native-id","source":"physical-b"}],"offset":1,"nextOffset":0,"total":2}`
		}
		return argocli.Response{Status: 200, Body: json.RawMessage(page)}, nil
	})
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(socket); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, body, query string
		args              []string
	}{
		{"list", "", "private needle", []string{"session", "list"}},
		{"list body", "1", "private needle", []string{"session", "list", "--body"}},
		{"search", "1", " \tprivate needle\u3000 ", []string{"session", "search"}},
		{"search alias", "1", " \tprivate needle\u3000 ", []string{"sessions", "search"}},
		{"list empty query", "", "", []string{"session", "list"}},
		{"list whitespace query", "", " \t\u3000 ", []string{"session", "list"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sources []string
			for offset := 0; ; {
				args := append(append([]string(nil), tc.args...), "--q", tc.query, "--workspace", "fixture-ws", "--limit", "1", "--offset", strconv.Itoa(offset))
				var out strings.Builder
				if err := argoCLI(args, nil, &out, io.Discard); err != nil {
					t.Fatal(err)
				}
				p := <-requests
				u, err := url.Parse(p.Path)
				want := url.Values{"q": {tc.query}, "ws": {"fixture-ws"}, "limit": {"1"}, "offset": {strconv.Itoa(offset)}}
				if tc.body != "" {
					want.Set("body", tc.body)
				}
				if err != nil || p.Method != "GET" || u.Path != "/api/sessions/vault" || u.RawQuery != want.Encode() || len(p.Body) != 0 {
					t.Fatalf("pagination/filter dispatch: %+v err=%v want=%s", p, err, want.Encode())
				}
				var page struct {
					Sessions                  []struct{ ID, Source string }
					Total, Offset, NextOffset int
				}
				if err := json.Unmarshal([]byte(out.String()), &page); err != nil {
					t.Fatal(err)
				}
				if page.Total != 2 || page.Offset != offset || len(page.Sessions) != 1 || page.Sessions[0].ID != "same-native-id" || page.NextOffset != 1-offset {
					t.Fatalf("page response changed: %s", out.String())
				}
				sources = append(sources, page.Sessions[0].Source)
				if page.NextOffset == 0 {
					break
				}
				offset = page.NextOffset
			}
			if !reflect.DeepEqual(sources, []string{"physical-a", "physical-b"}) {
				t.Fatalf("duplicate native ID lost its physical sources: %v", sources)
			}
		})
	}
	// Existing API syntax expresses the older-days filter without new flags.
	path := "/api/sessions/vault?older=7&body=1&q=private+needle&limit=1&offset=1&end=any"
	if err := argoCLI([]string{"api", "GET", path}, nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if p := <-requests; p.Path != path || p.Method != "GET" {
		t.Fatalf("existing time-filter API changed: %+v", p)
	}
}

func TestArgoCLISessionSearchBlankQuery(t *testing.T) {
	if isolate(t) {
		return
	}
	cliHome(t)
	var requests atomic.Int32
	c := control.NewServer()
	defer c.Close()
	c.Handle("cli.request", func(context.Context, control.Request) (any, error) {
		requests.Add(1)
		return argocli.Response{Status: 200, Body: json.RawMessage(`{"sessions":[],"total":0,"nextOffset":0}`)}, nil
	})
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(socket); err != nil {
		t.Fatal(err)
	}
	for _, group := range []string{"session", "sessions"} {
		for _, tc := range []struct {
			name string
			args []string
		}{
			{"missing", nil},
			{"empty", []string{"--q", ""}},
			{"spaces", []string{"--q", "   "}},
			{"tab", []string{"--q", "\t"}},
			{"newline", []string{"--q", "\n"}},
			{"ideographic space", []string{"--q", "\u3000"}},
			{"mixed whitespace", []string{"--q", " \t\u3000\n"}},
		} {
			t.Run(group+"/"+tc.name, func(t *testing.T) {
				before := requests.Load()
				var out strings.Builder
				args := append([]string{group, "search", "--workspace", "fixture-ws"}, tc.args...)
				err := argoCLI(args, nil, &out, io.Discard)
				if err == nil || commandExitCode(err) != control.CodeUsage || !strings.Contains(err.Error(), "--q") || out.Len() != 0 || requests.Load() != before {
					t.Fatalf("blank query escaped search guard: exit=%d cli.request=%d stdout=%q err=%v", commandExitCode(err), requests.Load()-before, out.String(), err)
				}
			})
		}
	}
}
