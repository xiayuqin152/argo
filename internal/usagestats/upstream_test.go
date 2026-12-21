package usagestats

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

func claudeUpstreamError(id, stamp, model, text string) string {
	return line(map[string]any{
		"type": "assistant", "timestamp": stamp, "cwd": "/work/upstream", "uuid": "u-" + id, "isApiErrorMessage": true,
		"message": map[string]any{"id": id, "model": model, "role": "assistant", "content": []any{map[string]any{"type": "text", "text": text}}},
	})
}

func TestUpstreamStatusAcrossEnginesAndBurstLifecycle(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	now := fixedNow()
	opts := Options{
		StateFile: filepath.Join(t.TempDir(), "usage.json"), Location: fixedNow().Location(), Now: func() time.Time { return now },
		Homes: []Home{
			{Path: claude, Engine: "claude", Label: "Claude Code", Wrappers: []Wrapper{{Name: "Shared CC", Command: "sharedcc", Models: []string{"vendor/*"}}}},
			{Path: codex, Engine: "codex", Label: "Codex"},
		},
	}
	const noEligible = "API Error: 503 no eligible upstream account"
	for i, sid := range []string{
		"aaaaaaaa-0000-0000-0000-000000000001",
		"aaaaaaaa-0000-0000-0000-000000000002",
		"aaaaaaaa-0000-0000-0000-000000000003",
	} {
		path := filepath.Join(claude, "projects", "-work-upstream", sid+".jsonl")
		stamp := now.Add(-time.Duration(i+1) * time.Minute).Format(time.RFC3339)
		writeFile(t, path,
			claudeUpstreamError("msg-"+sid+"-a", stamp, "vendor/model-a", noEligible)+
				claudeUpstreamError("msg-"+sid+"-b", stamp, "vendor/model-a", noEligible))
		if i == 0 {
			// A duplicate in this file and another copy in a fork count once.
			appendFile(t, path, claudeUpstreamError("msg-"+sid+"-a", stamp, "vendor/model-a", noEligible))
			writeFile(t, filepath.Join(claude, "projects", "-work-upstream", "fork.jsonl"), claudeUpstreamError("msg-"+sid+"-a", stamp, "vendor/model-a", noEligible))
			appendFile(t, path, claudeRecord("success-1", now.Add(-20*time.Minute).Format(time.RFC3339), "/work/upstream", "vendor/model-a", 10, 2, 0, 0))
		}
	}
	rollout := filepath.Join(codex, "sessions", "2026", "11", "02", "rollout-2026-11-02T10-00-00-019a2b3c-4d5e-7f60-8a9b-0c1d2e3f4a5b.jsonl")
	writeFile(t, rollout,
		codexTurn(now.Add(-30*time.Minute).Format(time.RFC3339), "/work/upstream", "vendor/model-b")+
			codexTokens(now.Add(-29*time.Minute).Format(time.RFC3339), 20, 0, 3)+
			line(map[string]any{"type": "event_msg", "timestamp": now.Add(-2 * time.Minute).Format(time.RFC3339), "payload": map[string]any{"type": "task_complete", "turn_id": "turn-1", "error": map[string]any{"message": "exceeded retry limit, last status: 429 Too Many Requests"}}})+
			line(map[string]any{"type": "event_msg", "timestamp": now.Add(-time.Minute).Format(time.RFC3339), "payload": map[string]any{"type": "task_complete", "turn_id": "turn-2", "error": map[string]any{"message": "400 invalid request"}}}))

	svc, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	status := svc.UpstreamStatus(1)
	if status.Requests != 2 || status.Errors != 7 || status.ErrorRate < 77.7 || status.ErrorRate > 77.8 {
		t.Fatalf("totals: %+v", status)
	}
	if status.Burst == nil || status.Burst.Kind != providers.UpstreamNoEligible || status.Burst.Errors != 6 || status.Burst.Sessions != 3 || !strings.Contains(status.Burst.Text, "3 个会话") {
		t.Fatalf("burst: %+v", status.Burst)
	}
	if got := svc.Attention(); got == nil || got.Text != status.Burst.Text {
		t.Fatalf("attention: %+v", got)
	}
	byKind := map[string]int{}
	for _, r := range status.ByKind {
		byKind[r.Name] = r.Errors
	}
	if byKind[providers.UpstreamNoEligible] != 6 || byKind[providers.UpstreamRateLimit] != 1 || len(byKind) != 2 {
		t.Fatalf("by kind: %+v", status.ByKind)
	}
	byCLI := map[string]UpstreamRank{}
	for _, r := range status.ByCLI {
		byCLI[r.Name] = r
	}
	if byCLI["Shared CC"].Errors != 6 || byCLI["Shared CC"].Sessions != 3 || byCLI["Codex"].Errors != 1 {
		t.Fatalf("by cli: %+v", status.ByCLI)
	}
	byModel := map[string]UpstreamRank{}
	for _, r := range status.ByModel {
		byModel[r.Name] = r
	}
	if byModel["vendor/model-a"].Errors != 6 || byModel["vendor/model-b"].Errors != 1 {
		t.Fatalf("by model: %+v", status.ByModel)
	}
	hourErrors := 0
	for _, h := range status.Hourly {
		hourErrors += h.Errors
	}
	if len(status.Hourly) != 24 || hourErrors != 7 {
		t.Fatalf("hourly: %+v", status.Hourly)
	}

	// Incremental append counts a new native id once; cache reload preserves it.
	appendFile(t, rollout, line(map[string]any{"type": "event_msg", "timestamp": now.Format(time.RFC3339), "payload": map[string]any{"type": "task_complete", "turn_id": "turn-3", "error": map[string]any{"message": "503 the upstream request failed"}}}))
	scan(t, svc)
	if got := svc.UpstreamStatus(1).Errors; got != 8 {
		t.Fatalf("after append: %d", got)
	}
	if err := svc.Flush(); err != nil {
		t.Fatal(err)
	}
	svc2, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc2)
	if got := svc2.UpstreamStatus(1).Errors; got != 8 {
		t.Fatalf("after cache reload: %d", got)
	}

	now = now.Add(11 * time.Minute)
	if got := svc2.UpstreamStatus(1).Burst; got != nil {
		t.Fatalf("expired burst: %+v", got)
	}
}

func TestUpstreamErrorsSurviveForkAndSeparateHomes(t *testing.T) {
	base := t.TempDir()
	a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
	const sid = "aaaaaaaa-0000-0000-0000-000000000001"
	stamp := fixedNow().Add(-time.Minute).Format(time.RFC3339)
	const text = "API Error: 503 no eligible upstream account"
	first := filepath.Join(a, "projects", "-w", sid+".jsonl")
	writeFile(t, first, claudeUpstreamError("one", stamp, "m", text))
	writeFile(t, filepath.Join(b, "projects", "-w", sid+".jsonl"), claudeUpstreamError("two", stamp, "m", text))
	writeFile(t, filepath.Join(b, "projects", "-w", sid, "subagents", "a.jsonl"), claudeUpstreamError("one", stamp, "m", text))
	svc, err := New(Options{StateFile: filepath.Join(base, "state", "usage.json"), Location: fixedNow().Location(), Now: fixedNow,
		Homes: []Home{{Path: a, Engine: "claude", Label: "A"}, {Path: b, Engine: "claude", Label: "B"}}})
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	if got := svc.upstreamStatus(1, time.Hour, 2, 2); got.Errors != 2 || got.ByKind[0].Sessions != 2 || got.Burst == nil || svc.upstreamBurst(time.Hour, 2, 2) == nil {
		t.Errorf("independent error sessions across homes: %+v burst=%v", got.ByKind, got.Burst)
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	again, err := New(svc.opts)
	if err != nil {
		t.Fatal(err)
	}
	scan(t, again)
	if got := again.UpstreamStatus(1); got.Errors != 2 || len(got.ByCLI) != 1 || got.ByCLI[0].Name != "B" || got.ByCLI[0].Sessions != 1 {
		t.Errorf("surviving error copy: %+v", got.ByCLI)
	}
}

func TestUpstreamWorkflowSubagentsCountAsOneSession(t *testing.T) {
	base := t.TempDir()
	claude := filepath.Join(base, "claude")
	const sid = "dddddddd-0000-0000-0000-000000000001"
	stamp := fixedNow().Add(-time.Minute).Format(time.RFC3339)
	const text = "API Error: 503 no eligible upstream account"

	proj := filepath.Join(claude, "projects", "-w")
	writeFile(t, filepath.Join(proj, sid+".jsonl"), claudeRecord("main-1", stamp, "/w", "vendor/model-a", 10, 2, 0, 0))
	wfDir := filepath.Join(proj, sid, "subagents", "workflows", "wf_1")
	writeFile(t, filepath.Join(wfDir, "agent-a1.jsonl"),
		claudeUpstreamError("wf-e1", stamp, "vendor/model-a", text)+
			claudeUpstreamError("wf-e2", stamp, "vendor/model-a", text))
	writeFile(t, filepath.Join(wfDir, "agent-a2.jsonl"),
		claudeUpstreamError("wf-e3", stamp, "vendor/model-a", text)+
			claudeUpstreamError("wf-e4", stamp, "vendor/model-a", text))
	writeFile(t, filepath.Join(wfDir, "journal.jsonl"), claudeUpstreamError("wf-journal", stamp, "vendor/model-a", text))

	svc, err := New(Options{
		StateFile: filepath.Join(base, "usage.json"),
		Location:  fixedNow().Location(),
		Now:       fixedNow,
		Homes:     []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)

	status := svc.upstreamStatus(1, time.Hour, 4, 2)
	if status.Errors != 4 {
		t.Fatalf("Errors = %d, want 4", status.Errors)
	}
	if len(status.ByKind) != 1 || status.ByKind[0].Sessions != 1 {
		t.Fatalf("parallel workflow subagents inflated session count: %+v", status.ByKind)
	}
	if status.Burst != nil || svc.upstreamBurst(time.Hour, 4, 2) != nil {
		t.Fatalf("single session workflow agents falsely tripped 2-session burst: status=%+v", status.Burst)
	}
	if single := svc.upstreamBurst(time.Hour, 4, 1); single == nil || single.Sessions != 1 || single.Errors != 4 {
		t.Fatalf("1-session burst check = %+v, want sessions=1 errors=4", single)
	}
}

func TestUpstreamClaudeSyntheticModelAttributionAndCacheSelfHeal(t *testing.T) {
	base := t.TempDir()
	claude := filepath.Join(base, "claude")
	statePath := filepath.Join(base, "usage-stats.json")
	now := fixedNow()
	const sid1 = "eeeeeeee-0000-0000-0000-000000000001"
	const sid2 = "eeeeeeee-0000-0000-0000-000000000002"
	const cleanSID = "eeeeeeee-0000-0000-0000-000000000003"
	const errText = "API Error: 503 no eligible upstream account"

	proj := filepath.Join(claude, "projects", "-w")
	path1 := filepath.Join(proj, sid1+".jsonl")
	path2 := filepath.Join(proj, sid2+".jsonl")
	cleanPath := filepath.Join(proj, cleanSID+".jsonl")

	synthErr := func(id, stamp string) string {
		return line(map[string]any{
			"type": "assistant", "timestamp": stamp, "cwd": "/work/upstream", "uuid": "u-" + id,
			"isApiErrorMessage": true, "error": "server_error",
			"message": map[string]any{
				"id": id, "model": "<synthetic>", "role": "assistant",
				"usage":   map[string]any{"input_tokens": 50, "output_tokens": 25},
				"content": []any{map[string]any{"type": "text", "text": errText}},
			},
		})
	}

	writeFile(t, path1,
		claudeRecord("ok-1", now.Add(-2*time.Minute).Format(time.RFC3339), "/work/upstream", "vendor/model-a", 10, 5, 0, 0)+
			synthErr("err-1", now.Add(-time.Minute).Format(time.RFC3339)))
	writeFile(t, path2, synthErr("err-2", now.Add(-time.Minute).Format(time.RFC3339)))
	writeFile(t, cleanPath, claudeRecord("clean-1", now.Add(-3*time.Minute).Format(time.RFC3339), "/work/upstream", "vendor/model-a", 7, 1, 0, 0))

	opts := Options{
		StateFile: statePath,
		Location:  now.Location(),
		Now:       func() time.Time { return now },
		Homes: []Home{
			{Path: claude, Engine: "claude", Label: "Claude Code", Wrappers: []Wrapper{{Name: "Shared CC", Command: "sharedcc", Models: []string{"vendor/*"}}}},
		},
	}
	svc, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)

	status := svc.UpstreamStatus(1)
	byModel := map[string]UpstreamRank{}
	for _, r := range status.ByModel {
		byModel[r.Name] = r
	}
	if _, poisoned := byModel["<synthetic>"]; poisoned {
		t.Fatalf("UpstreamStatus.ByModel poisoned with <synthetic>: %+v", status.ByModel)
	}
	if got := byModel["vendor/model-a"]; got.Errors != 1 || got.Requests != 2 {
		t.Fatalf("ByModel[vendor/model-a] = %+v, want errors=1 requests=2", got)
	}
	if got := byModel["未知"]; got.Errors != 1 || got.Requests != 0 {
		t.Fatalf("ByModel[未知] = %+v, want errors=1 requests=0", got)
	}
	byCLI := map[string]UpstreamRank{}
	for _, r := range status.ByCLI {
		byCLI[r.Name] = r
	}
	if got := byCLI["Shared CC"]; got.Errors != 1 || got.Requests != 2 {
		t.Fatalf("ByCLI[Shared CC] = %+v, want errors=1 requests=2 (all=%+v)", got, status.ByCLI)
	}
	if sum := svc.Summary(1); sum.Totals.Requests != 2 || sum.Totals.Input != 17 || sum.Totals.Output != 6 {
		t.Fatalf("synthetic error record billed into Summary: %+v", sum.Totals)
	}

	if err := svc.Flush(); err != nil {
		t.Fatal(err)
	}
	rawCache, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawCache), "<synthetic>") {
		t.Fatalf("persisted cache contains <synthetic>: %s", rawCache)
	}
	svc.mu.RLock()
	if got := svc.files[path1].Model; got != "vendor/model-a" {
		svc.mu.RUnlock()
		t.Fatalf("fileState[%s].Model = %q, want vendor/model-a", path1, got)
	}
	svc.mu.RUnlock()

	// Poison the persisted cache with a legacy "<synthetic>" fileState and verify
	// loadCache evicts only the poisoned entry, marks dirty, and self-heals on rescan.
	svc.mu.Lock()
	poisoned := *svc.files[path1]
	poisoned.Model = "<synthetic>"
	poisoned.Errors = []UpstreamError{{At: now.Add(-time.Minute), Kind: providers.UpstreamNoEligible, Model: "<synthetic>"}}
	filesCopy := map[string]*fileState{
		path1:     &poisoned,
		cleanPath: svc.files[cleanPath],
	}
	svc.mu.Unlock()
	if err := svc.saveCache(filesCopy, svc.opts.Timezone); err != nil {
		t.Fatal(err)
	}

	svc2, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	loc, tz, _ := svc2.zone()
	loaded := svc2.loadCache(loc, tz)
	if _, exists := loaded[path1]; exists {
		t.Fatalf("loadCache failed to evict poisoned Claude entry")
	}
	if _, exists := loaded[cleanPath]; !exists {
		t.Fatalf("loadCache evicted unpoisoned Claude entry")
	}
	svc2.mu.RLock()
	dirty := svc2.dirty
	svc2.mu.RUnlock()
	if !dirty {
		t.Fatalf("loadCache did not mark service dirty after evicting poisoned entry")
	}

	scan(t, svc2)
	healed := svc2.UpstreamStatus(1)
	for _, r := range healed.ByModel {
		if r.Name == "<synthetic>" {
			t.Fatalf("healed UpstreamStatus still has <synthetic>: %+v", healed.ByModel)
		}
	}
	foundVendor := false
	for _, r := range healed.ByModel {
		if r.Name == "vendor/model-a" && r.Errors == 1 && r.Requests == 2 {
			foundVendor = true
		}
	}
	if !foundVendor {
		t.Fatalf("healed UpstreamStatus missing vendor/model-a attribution: %+v", healed.ByModel)
	}
}

func TestUpstreamHourlyBucketsAlignToLocalHourInNonWholeTimezones(t *testing.T) {
	const errText = "API Error: 503 no eligible upstream account"
	ist := time.FixedZone("IST", 5*3600+30*60)
	npt := time.FixedZone("NPT", 5*3600+45*60)
	nst := time.FixedZone("NST", -(3*3600 + 30*60))

	cases := []struct {
		name         string
		loc          *time.Location
		now          time.Time
		errors       []time.Time
		wantFirstAt  time.Time
		wantPrevAt   time.Time
		wantCurrAt   time.Time
		wantFirstErr int
		wantPrevErr  int
		wantCurrErr  int
	}{
		{
			name: "ist-quarter-past-separates-adjacent-hours",
			loc:  ist,
			now:  time.Date(2026, 11, 2, 14, 15, 30, 500_000_000, ist),
			errors: []time.Time{
				time.Date(2026, 11, 1, 14, 59, 59, 0, ist), // just outside 24h window
				time.Date(2026, 11, 1, 15, 10, 0, 0, ist),  // Hourly[0]
				time.Date(2026, 11, 2, 13, 45, 0, 0, ist),  // Hourly[22]
				time.Date(2026, 11, 2, 14, 5, 0, 0, ist),   // Hourly[23]
			},
			wantFirstAt:  time.Date(2026, 11, 1, 15, 0, 0, 0, ist),
			wantPrevAt:   time.Date(2026, 11, 2, 13, 0, 0, 0, ist),
			wantCurrAt:   time.Date(2026, 11, 2, 14, 0, 0, 0, ist),
			wantFirstErr: 1,
			wantPrevErr:  1,
			wantCurrErr:  1,
		},
		{
			name: "ist-forty-five-past-keeps-same-hour-together",
			loc:  ist,
			now:  time.Date(2026, 11, 2, 14, 45, 0, 0, ist),
			errors: []time.Time{
				time.Date(2026, 11, 2, 14, 5, 0, 0, ist),  // Hourly[23]
				time.Date(2026, 11, 2, 14, 35, 0, 0, ist), // Hourly[23]
			},
			wantFirstAt:  time.Date(2026, 11, 1, 15, 0, 0, 0, ist),
			wantPrevAt:   time.Date(2026, 11, 2, 13, 0, 0, 0, ist),
			wantCurrAt:   time.Date(2026, 11, 2, 14, 0, 0, 0, ist),
			wantFirstErr: 0,
			wantPrevErr:  0,
			wantCurrErr:  2,
		},
		{
			name: "npt-plus-0545-aligns-to-local-hour",
			loc:  npt,
			now:  time.Date(2026, 11, 2, 14, 10, 0, 0, npt),
			errors: []time.Time{
				time.Date(2026, 11, 2, 13, 50, 0, 0, npt), // Hourly[22]
				time.Date(2026, 11, 2, 14, 5, 0, 0, npt),  // Hourly[23]
			},
			wantFirstAt:  time.Date(2026, 11, 1, 15, 0, 0, 0, npt),
			wantPrevAt:   time.Date(2026, 11, 2, 13, 0, 0, 0, npt),
			wantCurrAt:   time.Date(2026, 11, 2, 14, 0, 0, 0, npt),
			wantFirstErr: 0,
			wantPrevErr:  1,
			wantCurrErr:  1,
		},
		{
			name: "nst-minus-0330-aligns-to-local-hour",
			loc:  nst,
			now:  time.Date(2026, 11, 2, 14, 15, 0, 0, nst),
			errors: []time.Time{
				time.Date(2026, 11, 2, 13, 45, 0, 0, nst), // Hourly[22]
				time.Date(2026, 11, 2, 14, 5, 0, 0, nst),  // Hourly[23]
			},
			wantFirstAt:  time.Date(2026, 11, 1, 15, 0, 0, 0, nst),
			wantPrevAt:   time.Date(2026, 11, 2, 13, 0, 0, 0, nst),
			wantCurrAt:   time.Date(2026, 11, 2, 14, 0, 0, 0, nst),
			wantFirstErr: 0,
			wantPrevErr:  1,
			wantCurrErr:  1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			claude := filepath.Join(base, "claude")
			var lines strings.Builder
			for i, at := range tc.errors {
				lines.WriteString(claudeUpstreamError("err-"+string(rune('a'+i)), at.Format(time.RFC3339Nano), "vendor/model-a", errText))
			}
			writeFile(t, filepath.Join(claude, "projects", "-work-upstream", "s1.jsonl"), lines.String())

			svc, err := New(Options{
				StateFile: filepath.Join(base, "usage.json"),
				Location:  tc.loc,
				Now:       func() time.Time { return tc.now },
				Homes:     []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer svc.Close()
			scan(t, svc)

			status := svc.UpstreamStatus(2)
			if len(status.Hourly) != 24 {
				t.Fatalf("len(Hourly) = %d, want 24", len(status.Hourly))
			}
			for i, h := range status.Hourly {
				local := h.At.In(tc.loc)
				if local.Minute() != 0 || local.Second() != 0 || local.Nanosecond() != 0 {
					t.Fatalf("Hourly[%d].At = %s, want exact local hour boundary", i, local.Format(time.RFC3339Nano))
				}
			}
			if !status.Hourly[0].At.Equal(tc.wantFirstAt) || status.Hourly[0].Errors != tc.wantFirstErr {
				t.Fatalf("Hourly[0] = (%s, %d), want (%s, %d)", status.Hourly[0].At.In(tc.loc), status.Hourly[0].Errors, tc.wantFirstAt, tc.wantFirstErr)
			}
			if !status.Hourly[22].At.Equal(tc.wantPrevAt) || status.Hourly[22].Errors != tc.wantPrevErr {
				t.Fatalf("Hourly[22] = (%s, %d), want (%s, %d)", status.Hourly[22].At.In(tc.loc), status.Hourly[22].Errors, tc.wantPrevAt, tc.wantPrevErr)
			}
			if !status.Hourly[23].At.Equal(tc.wantCurrAt) || status.Hourly[23].Errors != tc.wantCurrErr {
				t.Fatalf("Hourly[23] = (%s, %d), want (%s, %d)", status.Hourly[23].At.In(tc.loc), status.Hourly[23].Errors, tc.wantCurrAt, tc.wantCurrErr)
			}
		})
	}
}
