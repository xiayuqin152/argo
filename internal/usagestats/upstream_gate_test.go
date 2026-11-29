package usagestats

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

func TestUpstreamGateHoldRecoveryOpenAndOptIn(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	if err := os.MkdirAll(filepath.Join(base, "config", "loom"), 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(base, "config", "loom", "config.json")
	writeFile(t, config, `{"tasks":{"upstream":true,"upstreamErrors":5,"upstreamSessions":3,"upstreamHold":"10m"}}`)
	claude := filepath.Join(base, "claude")
	now := fixedNow()
	for _, sid := range []string{"aaaaaaaa-0000-0000-0000-000000000001", "aaaaaaaa-0000-0000-0000-000000000002", "aaaaaaaa-0000-0000-0000-000000000003"} {
		writeFile(t, filepath.Join(claude, "projects", "-w", sid+".jsonl"),
			claudeUpstreamError("msg-"+sid+"-a", now.Add(-time.Minute).Format(time.RFC3339), "vendor/model-a", "503 no eligible upstream account")+
				claudeUpstreamError("msg-"+sid+"-b", now.Add(-time.Minute).Format(time.RFC3339), "vendor/model-a", "503 no eligible upstream account"))
	}
	svc, err := New(Options{StateFile: filepath.Join(t.TempDir(), "usage.json"), Location: fixedNow().Location(), Now: func() time.Time { return now },
		Homes: []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}}})
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)

	gate, err := svc.Gate()
	if err != nil {
		t.Fatal(err)
	}
	if gate.Allowed || gate.Mode != providers.UpstreamHold || gate.Limit != 0 || gate.WaitSec != 540 || !strings.Contains(gate.Reason, "上游异常，暂缓") {
		t.Fatalf("hold gate: %+v", gate)
	}
	if gate.Burst == nil || gate.Burst.Sessions != 3 || gate.Burst.Errors != 6 || gate.Burst.WindowSec != 600 || !strings.Contains(gate.Burst.Text, "10 分钟") {
		t.Fatalf("hold burst: %+v", gate.Burst)
	}

	now = now.Add(11 * time.Minute)
	gate, err = svc.Gate()
	if err != nil {
		t.Fatal(err)
	}
	if !gate.Allowed || gate.Mode != providers.UpstreamRecovery || gate.Limit != 1 || gate.Burst == nil {
		t.Fatalf("recovery gate: %+v", gate)
	}
	now = now.Add(10 * time.Minute)
	gate, err = svc.Gate()
	if err != nil {
		t.Fatal(err)
	}
	if !gate.Allowed || gate.Mode != providers.UpstreamOpen || gate.Burst != nil {
		t.Fatalf("open gate: %+v", gate)
	}
	events := svc.UpstreamTimeline(time.Time{}, now.Add(time.Hour))
	if len(events) != 3 || events[0].Mode != providers.UpstreamHold || events[1].Mode != providers.UpstreamRecovery || events[2].Mode != providers.UpstreamOpen {
		t.Fatalf("timeline: %+v", events)
	}

	// The same burst is advisory only when the opt-in switch is off.
	now = fixedNow()
	writeFile(t, config, `{}`)
	gate, err = svc.Gate()
	if err != nil {
		t.Fatal(err)
	}
	if !gate.Allowed || gate.Mode != providers.UpstreamOpen {
		t.Fatalf("disabled gate: %+v", gate)
	}
}

func TestGateReadsNewErrorsWithoutUsageDemand(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	if err := os.MkdirAll(filepath.Join(base, "config", "loom"), 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(base, "config", "loom", "config.json")
	writeFile(t, config, `{"tasks":{"upstream":true,"upstreamErrors":5,"upstreamSessions":3,"upstreamHold":"10m"}}`)
	claude := filepath.Join(base, "claude")
	now := fixedNow()
	runsCalled := false
	svc, err := New(Options{StateFile: filepath.Join(t.TempDir(), "usage.json"), Location: fixedNow().Location(), Now: func() time.Time { return now },
		Homes: []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}},
		Runs:  func() ([]Run, error) { runsCalled = true; return nil, nil }})
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc) // the initial scan, before any errors

	// No usage HTTP request and no Present: advance past presentTTL, then let
	// the daemon's queue admission path call Gate directly.
	now = now.Add(3 * time.Minute)
	for _, sid := range []string{"aaaaaaaa-0000-0000-0000-000000000011", "aaaaaaaa-0000-0000-0000-000000000012", "aaaaaaaa-0000-0000-0000-000000000013"} {
		writeFile(t, filepath.Join(claude, "projects", "-w", sid+".jsonl"),
			claudeUpstreamError("msg-"+sid+"-a", now.Format(time.RFC3339), "vendor/model-a", "503 no eligible upstream account")+
				claudeUpstreamError("msg-"+sid+"-b", now.Format(time.RFC3339), "vendor/model-a", "503 no eligible upstream account"))
	}
	gate, err := svc.Gate()
	if err != nil {
		t.Fatal(err)
	}
	if gate.Allowed || gate.Mode != providers.UpstreamHold || gate.Burst == nil || gate.Burst.Sessions != 3 {
		t.Fatalf("gate did not read the new errors without demand: %+v", gate)
	}
	if runsCalled {
		t.Fatal("Gate called Options.Runs; it can run under the providers queue lock")
	}
}

func TestGateIgnoresDefaultBurstForHigherCustomThreshold(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	if err := os.MkdirAll(filepath.Join(base, "config", "loom"), 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(base, "config", "loom", "config.json")
	writeFile(t, config, `{"tasks":{"upstream":true,"upstreamErrors":10,"upstreamSessions":3,"upstreamHold":"10m"}}`)
	claude := filepath.Join(base, "claude")
	now := fixedNow()
	for _, sid := range []string{"aaaaaaaa-0000-0000-0000-000000000021", "aaaaaaaa-0000-0000-0000-000000000022", "aaaaaaaa-0000-0000-0000-000000000023"} {
		writeFile(t, filepath.Join(claude, "projects", "-w", sid+".jsonl"),
			claudeUpstreamError("msg-"+sid+"-a", now.Add(-time.Minute).Format(time.RFC3339), "vendor/model-a", "503 no eligible upstream account")+
				claudeUpstreamError("msg-"+sid+"-b", now.Add(-time.Minute).Format(time.RFC3339), "vendor/model-a", "503 no eligible upstream account"))
	}
	svc, err := New(Options{StateFile: filepath.Join(t.TempDir(), "usage.json"), Location: fixedNow().Location(), Now: func() time.Time { return now },
		Homes: []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}}})
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)

	// The hint uses the fixed default 5/3/10m and sees this 6/3 burst.
	if hint := svc.Attention(); hint == nil || hint.Sessions != 3 {
		t.Fatalf("attention hint: %+v", hint)
	}
	// The gate's configured 10 errors must not turn that default-threshold
	// burst into a hold or a later recovery.
	gate, err := svc.Gate()
	if err != nil {
		t.Fatal(err)
	}
	if !gate.Allowed || gate.Mode != providers.UpstreamOpen {
		t.Fatalf("higher threshold held: %+v", gate)
	}
	now = now.Add(11 * time.Minute)
	gate, err = svc.Gate()
	if err != nil {
		t.Fatal(err)
	}
	if !gate.Allowed || gate.Mode != providers.UpstreamOpen {
		t.Fatalf("default-threshold burst leaked into gate recovery: %+v", gate)
	}
	now = fixedNow()

	// A hold actually decided at 5/3 seeds recovery; changing the threshold
	// after it must not reuse the old burst.
	writeFile(t, config, `{"tasks":{"upstream":true,"upstreamErrors":5,"upstreamSessions":3,"upstreamHold":"10m"}}`)
	gate, err = svc.Gate()
	if err != nil {
		t.Fatal(err)
	}
	if gate.Allowed || gate.Mode != providers.UpstreamHold {
		t.Fatalf("5/3 hold: %+v", gate)
	}
	now = now.Add(11 * time.Minute)
	gate, err = svc.Gate()
	if err != nil {
		t.Fatal(err)
	}
	if !gate.Allowed || gate.Mode != providers.UpstreamRecovery || gate.Limit != 1 {
		t.Fatalf("same-threshold recovery: %+v", gate)
	}
	writeFile(t, config, `{"tasks":{"upstream":true,"upstreamErrors":8,"upstreamSessions":3,"upstreamHold":"10m"}}`)
	gate, err = svc.Gate()
	if err != nil {
		t.Fatal(err)
	}
	if !gate.Allowed || gate.Mode != providers.UpstreamOpen {
		t.Fatalf("changed threshold reused old burst: %+v", gate)
	}
}

func TestGateDisabledClearsRecoveryState(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	if err := os.MkdirAll(filepath.Join(base, "config", "loom"), 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(base, "config", "loom", "config.json")
	writeFile(t, config, `{"tasks":{"upstream":true,"upstreamErrors":5,"upstreamSessions":3,"upstreamHold":"10m"}}`)
	claude := filepath.Join(base, "claude")
	now := fixedNow()
	for _, sid := range []string{"aaaaaaaa-0000-0000-0000-000000000031", "aaaaaaaa-0000-0000-0000-000000000032", "aaaaaaaa-0000-0000-0000-000000000033"} {
		writeFile(t, filepath.Join(claude, "projects", "-w", sid+".jsonl"),
			claudeUpstreamError("msg-"+sid+"-a", now.Add(-time.Minute).Format(time.RFC3339), "vendor/model-a", "503 no eligible upstream account")+
				claudeUpstreamError("msg-"+sid+"-b", now.Add(-time.Minute).Format(time.RFC3339), "vendor/model-a", "503 no eligible upstream account"))
	}
	svc, err := New(Options{StateFile: filepath.Join(t.TempDir(), "usage.json"), Location: fixedNow().Location(), Now: func() time.Time { return now },
		Homes: []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}}})
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	if gate, err := svc.Gate(); err != nil || gate.Mode != providers.UpstreamHold {
		t.Fatalf("hold: %+v %v", gate, err)
	}
	writeFile(t, config, `{}`)
	if gate, err := svc.Gate(); err != nil || !gate.Allowed || gate.Mode != providers.UpstreamOpen {
		t.Fatalf("disabled: %+v %v", gate, err)
	}
	now = now.Add(11 * time.Minute)
	writeFile(t, config, `{"tasks":{"upstream":true,"upstreamErrors":5,"upstreamSessions":3,"upstreamHold":"10m"}}`)
	gate, err := svc.Gate()
	if err != nil {
		t.Fatal(err)
	}
	if !gate.Allowed || gate.Mode != providers.UpstreamOpen {
		t.Fatalf("re-enabled gate reused a burst from before disabling: %+v", gate)
	}
}

func TestGateBurstTextUsesConfiguredWindow(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	if err := os.MkdirAll(filepath.Join(base, "config", "loom"), 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(base, "config", "loom", "config.json")
	writeFile(t, config, `{"tasks":{"upstream":true,"upstreamErrors":5,"upstreamSessions":3,"upstreamHold":"4s"}}`)
	claude := filepath.Join(base, "claude")
	now := fixedNow()
	for _, sid := range []string{"aaaaaaaa-0000-0000-0000-000000000041", "aaaaaaaa-0000-0000-0000-000000000042", "aaaaaaaa-0000-0000-0000-000000000043"} {
		writeFile(t, filepath.Join(claude, "projects", "-w", sid+".jsonl"),
			claudeUpstreamError("msg-"+sid+"-a", now.Add(-time.Second).Format(time.RFC3339), "vendor/model-a", "503 no eligible upstream account")+
				claudeUpstreamError("msg-"+sid+"-b", now.Add(-time.Second).Format(time.RFC3339), "vendor/model-a", "503 no eligible upstream account"))
	}
	svc, err := New(Options{StateFile: filepath.Join(t.TempDir(), "usage.json"), Location: fixedNow().Location(), Now: func() time.Time { return now },
		Homes: []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}}})
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	gate, err := svc.Gate()
	if err != nil {
		t.Fatal(err)
	}
	if gate.Burst == nil || gate.Burst.WindowSec != 4 || !strings.Contains(gate.Burst.Text, "4 秒") || strings.Contains(gate.Burst.Text, "10 分钟") {
		t.Fatalf("window text: %+v", gate.Burst)
	}
}

func TestAttentionRefreshesHintWithoutUsageHTTP(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	if err := os.MkdirAll(filepath.Join(base, "config", "loom"), 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(base, "config", "loom", "config.json")
	writeFile(t, config, `{}`)
	claude := filepath.Join(base, "claude")
	now := fixedNow()
	svc, err := New(Options{StateFile: filepath.Join(t.TempDir(), "usage.json"), Location: fixedNow().Location(), Now: func() time.Time { return now },
		Homes: []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}}})
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	now = now.Add(3 * time.Minute)
	for _, sid := range []string{"aaaaaaaa-0000-0000-0000-000000000051", "aaaaaaaa-0000-0000-0000-000000000052", "aaaaaaaa-0000-0000-0000-000000000053"} {
		writeFile(t, filepath.Join(claude, "projects", "-w", sid+".jsonl"),
			claudeUpstreamError("msg-"+sid+"-a", now.Format(time.RFC3339), "vendor/model-a", "503 no eligible upstream account")+
				claudeUpstreamError("msg-"+sid+"-b", now.Format(time.RFC3339), "vendor/model-a", "503 no eligible upstream account"))
	}
	if hint := svc.Attention(); hint == nil || hint.Sessions != 3 {
		t.Fatalf("attention did not refresh without usage HTTP: %+v", hint)
	}
}
