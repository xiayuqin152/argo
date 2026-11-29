package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"loom/internal/ptyd"
	"loom/internal/server"
)

func TestVersionJSONWriter(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	if err := versionCommand([]string{"--json"}, &out); err != nil {
		t.Fatal(err)
	}
	var v struct {
		Version string `json:"version"`
		Commit  string `json:"commit"`
		PTYD    int    `json:"ptyd"`
		Build   int    `json:"build"`
	}
	if err := json.Unmarshal(out.Bytes(), &v); err != nil || v.Version != server.Version || v.PTYD != ptyd.Version || v.Build != server.Build {
		t.Fatalf("%s %v", out.String(), err)
	}
	out.Reset()
	versionCommand(nil, &out)
	if !strings.HasPrefix(out.String(), "argo "+server.Version) {
		t.Fatal(out.String())
	}
}

func TestRgUsage(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	if rgCommand(nil, &out) == nil || rgCommand([]string{"install", "extra"}, &out) == nil {
		t.Fatal("bad usage accepted")
	}
}
