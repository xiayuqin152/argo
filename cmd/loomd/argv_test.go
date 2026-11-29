package main

import "testing"

func TestRecordedServeFlagsUseRealFlagSemantics(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		args  []string
		want  recordedFlags
		fails bool
	}{
		{name: "local false", args: []string{"/v/argo", "serve", "--local=false", "--port", "3431"}, want: recordedFlags{role: "serve", port: 3431}},
		{name: "local true", args: []string{"/v/argo", "serve", "--local=true", "--port=3432"}, want: recordedFlags{role: "serve", port: 3432, local: true}},
		{name: "single dash", args: []string{"/v/argo", "serve", "-local", "-port=3433"}, want: recordedFlags{role: "serve", port: 3433, local: true}},
		{name: "last port wins", args: []string{"/v/argo", "serve", "--local", "--port", "3434", "--port", "3435"}, want: recordedFlags{role: "serve", port: 3435, local: true}},
		{name: "double dash ends flags", args: []string{"/v/argo", "serve", "--local", "--", "--port", "3436"}, fails: true},
		{name: "bool value is positional", args: []string{"/v/argo", "serve", "--local", "false", "--port", "3437"}, fails: true},
		{name: "bad port", args: []string{"/v/argo", "serve", "--local", "--port", "notaport"}, fails: true},
		{name: "unknown flag", args: []string{"/v/argo", "serve", "--local", "--nope"}, fails: true},
		{name: "role only", args: []string{"/v/argo"}, fails: true},
		{name: "wrong role", args: []string{"/v/argo", "ptyd"}, fails: true},
		{name: "daemon accepted", args: []string{"/v/argo", "serve", "--daemon", "--local", "--port", "3438"}, want: recordedFlags{role: "serve", port: 3438, local: true}},
		{name: "link", args: []string{"/v/argo", "serve", "--local", "--port", "3439", "--link", "/private/bin/argo"}, want: recordedFlags{role: "serve", port: 3439, local: true, link: "/private/bin/argo"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseRecordedLoomdArgs(tc.args)
			if tc.fails {
				if err == nil {
					t.Fatalf("accepted %v as %+v", tc.args, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("rejected %v: %v", tc.args, err)
			}
			if got != tc.want {
				t.Fatalf("parsed %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestParseServeCarriesLink(t *testing.T) {
	t.Parallel()
	tokenPath := t.TempDir() + "/token"
	o, err := parseServe([]string{"--local", "--port", "3441", "--link", "/private/bin/argo", "--token-file", tokenPath})
	if err != nil {
		t.Fatal(err)
	}
	if !o.local || o.port != 3441 || o.link != "/private/bin/argo" || o.tokenFile != tokenPath {
		t.Fatalf("parseServe = %+v", o)
	}
}

func TestRecordedSuperviseFlags(t *testing.T) {
	t.Parallel()
	got, err := parseRecordedLoomdArgs([]string{
		"/v/argo", "_supervise", "--port", "3440", "--token-file", "/t",
		"--local", "--link", "/private/bin/argo", "--upgrade-grace", "5s",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := recordedFlags{role: "_supervise", port: 3440, local: true, link: "/private/bin/argo", tokenFile: "/t"}
	if got != want {
		t.Fatalf("parsed %+v, want %+v", got, want)
	}
	if _, err := parseRecordedLoomdArgs([]string{"/v/argo", "_supervise", "--port", "3440", "--", "x"}); err == nil {
		t.Fatal("accepted trailing positional after --")
	}
}
