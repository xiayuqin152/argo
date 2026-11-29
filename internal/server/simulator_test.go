package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"loom/internal/argocli"
	"loom/internal/control"
	"loom/internal/simulator"
)

func TestSimulatorWorkspaceAndApprovalBoundary(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	ws := e.workspace(sessionRoot(t, e, "simulator"))
	other := e.workspace(sessionRoot(t, e, "simulator-other"))
	calls := 0
	e.s.Simulator = &simulator.Service{Connected: func() bool { return true }, Request: func(ctx context.Context, op string, args any) (json.RawMessage, error) {
		calls++
		if args.(map[string]any)["workspace"] != ws {
			t.Errorf("workspace lost: %#v", args)
		}
		if op == "simulator.input" && control.CallerFromContext(ctx).Terminal != "own-terminal" {
			t.Error("Mac audit caller lost")
		}
		return json.RawMessage(`{"ok":true,"devices":[],"session":null}`), nil
	}}
	e.s.Handler()
	caller := cliCaller{Agent: true, Workspace: ws, Terminal: "own-terminal"}
	request := func(method, target, op, body string) argocli.Response {
		t.Helper()
		out, err := e.s.cliRequest(context.Background(), e.s.apiMux, argocli.Request{Method: method, Path: "/api/workspaces/" + target + "/simulator/" + op, Body: json.RawMessage(body)}, caller)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := request("GET", ws, "devices", ""); out.Status != 200 {
		t.Fatalf("devices: %+v", out)
	}
	for _, op := range []string{"devices", "status"} {
		if out := request("GET", other, op, ""); out.Status != 403 {
			t.Fatalf("cross-workspace read: %+v", out)
		}
	}
	const token = "11111111-1111-4111-8111-111111111111"
	if out := request("POST", ws, "input", `{"session":"`+token+`","kind":"tap","x":0.5,"y":0.5}`); out.Status != 200 {
		t.Fatalf("input: %+v", out)
	}
	before := calls
	for _, tc := range []struct{ op, body string }{{"connect", `{"udid":"` + token + `"}`}, {"install", `{"session":"` + token + `","path":"/apps/Fixture.app"}`}} {
		if out := request("POST", ws, tc.op, tc.body); out.Status != http.StatusAccepted || !strings.Contains(string(out.Body), `"pending":true`) {
			t.Fatalf("shared write did not request approval: %+v", out)
		}
	}
	if calls != before {
		t.Fatal("pending approval reached Mac")
	}
	if out := request("POST", other, "input", `{"session":"`+token+`","kind":"button","button":"home"}`); out.Status != 403 {
		t.Fatalf("cross-workspace write: %+v", out)
	}
	if calls != before {
		t.Fatal("foreign operation reached Mac")
	}
}
