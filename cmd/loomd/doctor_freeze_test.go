package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// writeFreezeReport stores one report the way perfdiag.go does: the page's
// body under "client", loomd's time beside it.
func writeFreezeReport(t *testing.T, dir, name string, savedAt time.Time, client string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	body := fmt.Sprintf(`{"savedAt":%q,"server":{"pid":1},"client":%s}`, savedAt.Format(time.RFC3339), client)
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDoctorFreezes(t *testing.T) {
	now := time.Date(2026, 11, 6, 20, 0, 0, 0, time.Local)
	at := func(d time.Duration) time.Time { return now.Add(-d) }
	stamp := func(d time.Duration) string { return at(d).UTC().Format(time.RFC3339) }

	if got := doctorFreezes(filepath.Join(t.TempDir(), "diag"), now); len(got) != 0 {
		t.Fatalf("no diag directory must show nothing: %+v", got)
	}

	// The state directory is reached through a symlink and its name holds
	// glob characters: neither may change what is read.
	base := t.TempDir()
	real := filepath.Join(base, "st[a]*?")
	if err := os.MkdirAll(filepath.Join(real, "diag"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(base, "link", "diag")
	long := strings.Repeat("卡", 300)
	hang := writeFreezeReport(t, dir, "perf-20261106-150405.json", at(2*time.Hour),
		`{"schema":1,"kind":"page-hang","startedAt":"`+stamp(5*time.Hour)+`","durationMs":12300,"recovered":true,
		  "findings":["壳在某时起约 12.3 s 没有收到页面的回复，之后页面恢复了","`+long+`"],
		  "pageStateAtHang":{"ws":"ws-a","editor":{"shown":true,"frames":2},"browserPanes":1,"terminals":3}}`)
	busy := writeFreezeReport(t, dir, "perf-20261106-180000.json", at(time.Hour),
		`{"schema":1,"kind":"page-busy","startedAt":"`+stamp(time.Hour)+`","durationMs":30000,"busyPct":91,
		  "findings":["页面主线程在连续 30 s 里有 91% 的时间被占住"],"page":{"ws":"ws-b","editor":{"shown":false,"frames":0},"browserPanes":0,"terminals":1}}`)
	manual := writeFreezeReport(t, dir, "perf-20261106-190000.json", at(30*time.Minute),
		`{"schema":1,"startedAt":"`+stamp(30*time.Minute)+`","durationMs":20000,"findings":[],"page":{"wsId":"ws-c"}}`)
	old := writeFreezeReport(t, dir, "perf-20261029-100000.json", at(8*24*time.Hour),
		`{"schema":1,"kind":"page-hang","startedAt":"`+stamp(8*24*time.Hour)+`","findings":[]}`)
	broken := filepath.Join(dir, "perf-20261106-191000.json")
	os.WriteFile(broken, []byte(`{"savedAt":`), 0600)
	os.Chtimes(broken, at(10*time.Minute), at(10*time.Minute)) // cut short: only its mtime dates it
	brokenOld := filepath.Join(dir, "perf-20261001-000000.json")
	os.WriteFile(brokenOld, []byte(`not json`), 0600)
	os.Chtimes(brokenOld, at(30*24*time.Hour), at(30*24*time.Hour))
	os.Symlink(busy, filepath.Join(dir, "perf-20261106-195000.json")) // not a report loomd wrote
	os.WriteFile(filepath.Join(dir, "other.json"), []byte(`{}`), 0600)

	got := doctorFreezes(dir, now)
	if len(got) != 1 {
		t.Fatalf("checks: %+v", got)
	}
	c := got[0]
	if c.ID != "freezes" || c.Status != "warn" || c.Remedy == "" {
		t.Fatalf("a hang or busy report needs attention: %+v", c)
	}
	for _, want := range []string{"页面无响应 1 次", "主线程持续忙 1 次", "手动诊断 1 次", "1 份读不了",
		"最近一次 " + at(time.Hour).Format("01-02 15:04:05") + " 主线程持续忙", "工作区 ws-b"} {
		if !strings.Contains(c.Detail, want) {
			t.Errorf("detail lacks %q: %s", want, c.Detail)
		}
	}
	// Newest first; every entry names its file; the old one and links are not listed.
	order := []string{broken, manual, busy, hang}
	last := -1
	for _, p := range order {
		i := strings.Index(c.More, p)
		if i <= last {
			t.Fatalf("%s missing or out of order in:\n%s", p, c.More)
		}
		last = i
	}
	for _, p := range []string{old, brokenOld, "perf-20261106-195000.json", "other.json"} {
		if strings.Contains(c.More, filepath.Base(p)) {
			t.Errorf("listed %s:\n%s", p, c.More)
		}
	}
	for _, want := range []string{at(5*time.Hour).Format("01-02 15:04:05") + " 页面无响应 · 12.3 s 后恢复",
		"编辑器显示中（2 个窗口）", "浏览器面板 1 个", "终端窗格 3 个", "主线程持续忙 · 30 s 里 91% 被占住", "工作区 ws-c"} {
		if !strings.Contains(c.More, want) {
			t.Errorf("more lacks %q:\n%s", want, c.More)
		}
	}
	if !utf8.ValidString(c.More) || strings.Contains(c.More, long) || !strings.Contains(c.More, "卡…") {
		t.Errorf("a long finding must be clipped on a rune boundary:\n%s", c.More)
	}

	// Only manual samples: listed, nothing to look at.
	only := filepath.Join(t.TempDir(), "diag")
	writeFreezeReport(t, only, "perf-20261106-190000.json", at(time.Minute), `{"schema":1,"startedAt":"`+stamp(time.Minute)+`"}`)
	if got := doctorFreezes(only, now); len(got) != 1 || got[0].Status != "ok" || got[0].Remedy != "" || !strings.Contains(got[0].Detail, "手动诊断 1 次") {
		t.Fatalf("manual only: %+v", got)
	}
	// More than the fold shows: the rest is counted, not dropped silently.
	many := filepath.Join(t.TempDir(), "diag")
	for i := range doctorFreezeShown + 2 {
		writeFreezeReport(t, many, fmt.Sprintf("perf-20261106-1900%02d.json", i), at(time.Minute),
			`{"schema":1,"kind":"page-busy","startedAt":"`+stamp(time.Duration(i+1)*time.Minute)+`"}`)
	}
	if got := doctorFreezes(many, now); len(got) != 1 || !strings.Contains(got[0].Detail, fmt.Sprintf("主线程持续忙 %d 次", doctorFreezeShown+2)) ||
		!strings.Contains(got[0].More, "另有 2 份") {
		t.Fatalf("cap: %+v", got)
	}
	// A directory that cannot be read is not "no freezes" (D68).
	locked := filepath.Join(t.TempDir(), "diag")
	os.Mkdir(locked, 0)
	t.Cleanup(func() { os.Chmod(locked, 0700) })
	if got := doctorFreezes(locked, now); len(got) != 1 || got[0].Status != "unknown" || !strings.Contains(got[0].Detail, "读不了") {
		t.Fatalf("unreadable directory: %+v", got)
	}
}

// Both entries of loomd doctor carry the row: the CLI text (with its list)
// and the JSON the page and the Mac read through GET /api/doctor.
func TestDoctorCommandListsFreezes(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := setupTestHome(t)
	t.Setenv("LOOM_CLI_PATH", filepath.Join(dir, "empty"))
	t.Setenv("PATH", filepath.Join(dir, "empty"))
	now := time.Now()
	path := writeFreezeReport(t, filepath.Join(dir, "s", "loom", "diag"), "perf-20261106-150405.json", now,
		`{"schema":1,"kind":"page-hang","startedAt":"`+now.UTC().Format(time.RFC3339)+`","findings":["用户点了「重新载入」"]}`)
	var text, js bytes.Buffer
	doctorCommand(nil, &text)
	doctorCommand([]string{"--json"}, &js)
	if !strings.Contains(text.String(), "[warn] 最近 7 天界面卡顿：页面无响应 1 次") || !strings.Contains(text.String(), "\n    "+path) ||
		!strings.Contains(text.String(), "用户点了「重新载入」") {
		t.Fatalf("CLI text:\n%s", text.String())
	}
	var report diagnosticReport
	if err := json.Unmarshal(js.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if c := doctorFindCheck(report, "freezes"); c.Status != "warn" || !strings.Contains(c.More, path) {
		t.Fatalf("JSON: %+v", c)
	}
}
