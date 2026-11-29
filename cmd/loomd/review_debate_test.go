package main

import (
	"errors"
	"flag"
	"io"
	"strings"
	"testing"
)

func TestReviewDebateFlagsAfterID(t *testing.T) {
	for _, action := range []string{"status", "stop"} {
		if err := reviewDebateShow(action, []string{"d123", "--json", "--help"}, io.Discard, io.Discard); !errors.Is(err, flag.ErrHelp) {
			t.Fatalf("%s ID --json: %v", action, err)
		}
	}
}

func TestReviewDebateCLIHelpAndSummary(t *testing.T) {
	var out strings.Builder
	if err := argoCLI([]string{"review", "debate", "--help"}, nil, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"--max-rounds", "--quiet-rounds", "--argue-suggestions", "--token-budget", "--brief-file"} {
		if !strings.Contains(out.String(), flag) {
			t.Fatalf("help missing %s", flag)
		}
	}
	out.Reset()
	raw := []byte(`{"item":{"id":"d1","status":"stopped","config":{"maxRounds":3,"quietRounds":1},"reasonText":"达到最多轮数","summary":{"disputed":[{"id":"F1","text":"rate.go:7 仍未限流"}]}}}`)
	if err := reviewDebatePrint(&out, raw, false, false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"d1：已结束", "最多 3 轮", "连续 1 轮", "待裁决 [F1]", "rate.go:7", "达到最多轮数"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q: %s", want, out.String())
		}
	}
}
