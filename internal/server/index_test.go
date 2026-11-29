package server

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"
)

func TestIndexStatusEndpoint(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	write(t, filepath.Join(b, "lib", "more.go"), "package lib\n\nfunc Long() {}\n")
	id := e.workspace(a, b)
	for _, root := range []string{a, b} {
		e.s.Index().Ensure(root)
	}
	if err := e.s.Index().Wait(context.Background(), a, b); err != nil {
		t.Fatal(err)
	}
	var status []struct {
		Root    string `json:"root"`
		State   string `json:"state"`
		Files   int    `json:"files"`
		Symbols int    `json:"symbols"`
	}
	e.api(http.MethodGet, "/api/index/status?ws="+id, nil, &status)
	if len(status) != 2 || status[0].Root != a || status[0].State != "ready" || status[1].Files != 2 || status[1].Symbols == 0 {
		t.Fatalf("status: %+v", status)
	}
}
