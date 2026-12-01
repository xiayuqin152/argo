package providers

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The process is isolated so /proc/self/io measures these real file reads,
// including the usage tail reads, rather than only the metadata offset.
func TestManualAnalysisCachesCompletedWarnings(t *testing.T) {
	if isolate(t) {
		return
	}
	rchar := func() uint64 {
		t.Helper()
		b, err := os.ReadFile("/proc/self/io")
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(b), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 && fields[0] == "rchar:" {
				n, err := strconv.ParseUint(fields[1], 10, 64)
				if err != nil {
					t.Fatal(err)
				}
				return n
			}
		}
		t.Fatal("rchar counter missing")
		return 0
	}
	for _, kind := range []string{"bad-json", "oversized"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "native.jsonl")
			writeLines(t, path, object{"type": "custom-title", "customTitle": "保留的原生标题"})
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}
			var body string
			if kind == "bad-json" {
				body = `{"type":"progress","data":"` + strings.Repeat("x", int(manualTailBytes)+1) + "\"}\n" + `{"type":"summary","summary":` + "\n"
				body += `{"type":"assistant","message":{"usage":{"input_tokens":42,"output_tokens":1}}}` + "\n"
			} else {
				body = `{"type":"summary","summary":"` + strings.Repeat("x", maxRecord+1) + "\"}\n"
			}
			if _, err := f.WriteString(body); err != nil {
				f.Close()
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			first := manualAnalysis("claude", path)
			if kind == "bad-json" && (!first.hasUsage || first.usage.Context != 42) {
				t.Fatalf("valid accounting beside the warning was lost: %+v", first)
			}
			before := rchar()
			for range 4 {
				if got := manualClaudeTitle(path); got != "保留的原生标题" {
					t.Fatalf("cached native title: %q", got)
				}
				manualUsage("claude", path)
			}
			if read := rchar() - before; read >= uint64(manualTailBytes) {
				t.Fatalf("quiet completed transcript reread %d bytes after warmup", read)
			}
			if first.usage.Compactions != -1 || !strings.Contains(first.usage.CompactionNote, "已跳过") || strings.Contains(first.usage.CompactionNote, "正在分段") {
				t.Fatalf("parse warning presented as scan progress: %+v", first.usage)
			}
		})
	}
}

func manualReadProcRchar(t *testing.T) uint64 {
	t.Helper()
	b, err := os.ReadFile("/proc/self/io")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "rchar:" {
			n, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
	}
	t.Fatal("rchar counter missing")
	return 0
}

func TestManualAnalysisDeltaAppendReadBytes(t *testing.T) {
	if isolate(t) {
		return
	}
	path := filepath.Join(t.TempDir(), "delta-large.jsonl")
	var b strings.Builder
	b.WriteString(`{"type":"custom-title","customTitle":"增量读取测试"}` + "\n")
	pad := strings.Repeat("a", 64<<10)
	for range 40 { // ~2.5 MiB (> manualTailBytes)
		b.WriteString(`{"type":"progress","data":"` + pad + `"}` + "\n")
	}
	b.WriteString(`{"type":"assistant","timestamp":"2026-11-01T00:00:01Z","message":{"model":"claude-opus-4","usage":{"input_tokens":111,"output_tokens":5}}}` + "\n")
	if err := os.WriteFile(path, []byte(b.String()), 0600); err != nil {
		t.Fatal(err)
	}

	// Warm up both usage tail and title/compaction scanner.
	first := manualAnalysis("claude", path)
	if !first.hasUsage || first.usage.Context != 111 || first.title != "增量读取测试" {
		t.Fatalf("warmup = %+v", first)
	}

	// Append a small new usage record and confirm manualAnalysis reads only the
	// anchor + appended delta instead of rereading the 2 MiB tail.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"type":"assistant","timestamp":"2026-11-01T00:00:02Z","message":{"model":"claude-sonnet-4","usage":{"input_tokens":777,"output_tokens":9}}}` + "\n"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	before := manualReadProcRchar(t)
	second := manualAnalysis("claude", path)
	read := manualReadProcRchar(t) - before
	if !second.hasUsage || second.usage.Context != 777 || second.usage.Model != "claude-sonnet-4" || second.title != "增量读取测试" {
		t.Fatalf("delta analysis = %+v", second)
	}
	if read >= 64<<10 {
		t.Fatalf("delta append read %d bytes, want < 64 KiB (not 2 MiB tail)", read)
	}
}

func TestManualAnalysisUnchangedIncompleteScanReusesUsage(t *testing.T) {
	if isolate(t) {
		return
	}
	path := filepath.Join(t.TempDir(), "incomplete-scan.jsonl")
	var b strings.Builder
	pad := strings.Repeat("b", 64<<10)
	for range 40 { // ~2.5 MiB (> manualTailBytes)
		b.WriteString(`{"type":"progress","data":"` + pad + `"}` + "\n")
	}
	b.WriteString(`{"type":"assistant","timestamp":"2026-11-01T00:00:01Z","message":{"model":"claude-opus-4","usage":{"input_tokens":333,"output_tokens":1}}}` + "\n")
	if err := os.WriteFile(path, []byte(b.String()), 0600); err != nil {
		t.Fatal(err)
	}

	// Seed a tiny-budget title reader so the first manualAnalysis leaves scanComplete == false.
	key := "claude\x00" + path
	manualCache.Lock()
	manualCache.files[key] = &manualFileEntry{
		titles: &manualTitleReader{file: jsonlFile{path: path, maxOffset: 1024}},
	}
	manualCache.Unlock()

	first := manualAnalysis("claude", path)
	if first.scanComplete || !first.hasUsage || first.usage.Context != 333 {
		t.Fatalf("first incomplete pass = scanComplete=%v hasUsage=%v context=%d", first.scanComplete, first.hasUsage, first.usage.Context)
	}

	// Second pass on unchanged file with !scanComplete must take fast-path 1:
	// advance titles scanner without rereading the 2 MiB usage tail.
	before := manualReadProcRchar(t)
	second := manualAnalysis("claude", path)
	read := manualReadProcRchar(t) - before
	if !second.hasUsage || second.usage.Context != 333 {
		t.Fatalf("second incomplete pass lost usage: %+v", second)
	}
	if read >= uint64(manualTailBytes) {
		t.Fatalf("unchanged incomplete scan reread %d bytes (should skip 2 MiB usage tail)", read)
	}
}
