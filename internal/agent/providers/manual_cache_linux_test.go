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
