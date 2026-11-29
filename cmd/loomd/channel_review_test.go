package main

import (
	"strings"
	"testing"
)

func TestChannelUsageKeepsInvokedCLIName(t *testing.T) {
	for _, command := range []string{"argo", "argo-cli"} {
		for _, args := range [][]string{{"edit"}, {"close"}, {"unknown"}} {
			err := channelMain(args, command)
			if err == nil || !strings.Contains(err.Error(), command+" channel") {
				t.Fatalf("%s %v: %v", command, args, err)
			}
			if command == "argo-cli" && strings.Contains(err.Error(), "argo channel") {
				t.Fatalf("wrong CLI hint: %v", err)
			}
		}
	}
}
