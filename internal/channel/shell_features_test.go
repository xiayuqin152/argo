package channel

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestShellOldADBFeatures(t *testing.T) {
	for _, serial := range []string{"", "phone-123"} {
		for _, reply := range []string{"unknown host service", "unknown host service: features", "unknown service: features"} {
			t.Run(serial+"/"+reply, func(t *testing.T) {
				f := newFakePhoneADB(t)
				f.legacy, f.featuresError = true, reply
				f.script = func(string) *phoneCmd {
					return &phoneCmd{stdout: []byte("legacy-ok\n"), stderr: []byte("legacy-stderr\n"), exit: 7}
				}
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				out, err := Run(ctx, f.path, serial, "echo legacy-ok")
				if err != nil {
					t.Fatal(err)
				}
				if out.Stdout != "legacy-ok\nlegacy-stderr\n" || out.Stderr != "" || out.ExitKnown {
					t.Fatalf("legacy output must retain unknown exit: %+v", out)
				}
				if got := f.commands(); len(got) != 1 || got[0] != "echo legacy-ok" {
					t.Fatalf("legacy not executed once: %v", got)
				}
			})
		}
	}
}

func TestShellFeaturesFailureDoesNotExecute(t *testing.T) {
	for _, reply := range []string{"device offline", "device unauthorized", "more than one device/emulator", "device not found", "closed", "disconnect"} {
		t.Run(reply, func(t *testing.T) {
			f := newFakePhoneADB(t)
			f.legacy = true
			f.featuresError = reply
			f.featuresDisconnect = reply == "disconnect"
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if _, err := Run(ctx, f.path, "", "echo must-not-run"); err == nil {
				t.Fatal("features failure was ignored")
			}
			for _, req := range f.requests() {
				if strings.HasPrefix(req, "host:transport") || strings.HasPrefix(req, "exec:") {
					t.Fatalf("query failure opened a device: %v", f.requests())
				}
			}
		})
	}
}
