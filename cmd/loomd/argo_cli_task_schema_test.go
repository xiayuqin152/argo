package main

import (
	"bytes"
	"encoding/json"
	"io"
	"testing"
)

// Agents discover compact observation and report retrieval through commands,
// without having to parse the native task help prose.
func TestArgoTaskObservationSchema(t *testing.T) {
	for _, args := range [][]string{nil, {"--group", "task"}} {
		var out bytes.Buffer
		if err := argoAgentContext(args, &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		var schema struct {
			Commands []struct {
				Command string `json:"command"`
				Flags   []struct {
					Name       string `json:"name"`
					Type       string `json:"type"`
					TakesValue bool   `json:"takesValue"`
				} `json:"flags"`
			} `json:"commands"`
		}
		if err := json.Unmarshal(out.Bytes(), &schema); err != nil {
			t.Fatal(err)
		}
		for command, compactFlag := range map[string]string{
			"task list": "--summary", "task status": "--summary",
			"task wait": "--summary", "task read": "--report",
			"task compare-reports": "--json", "task du": "--json",
		} {
			found := 0
			for _, spec := range schema.Commands {
				if spec.Command != command {
					continue
				}
				for _, flag := range spec.Flags {
					if flag.Name == compactFlag && flag.Type == "boolean" && !flag.TakesValue {
						found++
					}
				}
			}
			if found != 1 {
				t.Errorf("agent-context %v: %s must advertise %s exactly once, got %d", args, command, compactFlag, found)
			}
		}
	}
}
