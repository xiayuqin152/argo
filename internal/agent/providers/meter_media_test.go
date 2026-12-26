package providers

import (
	"bytes"
	"encoding/base64"
	"path/filepath"
	"strings"
	"testing"
)

func TestManualUsageWaitsForLF(t *testing.T) {
	for _, tc := range []struct {
		engine, call string
		context      int
	}{
		{"claude", `{"type":"assistant","message":{"model":"B","usage":{"input_tokens":3,"cache_read_input_tokens":5,"cache_creation_input_tokens":2,"output_tokens":7}}}`, 10},
		{"codex", `{"type":"event_msg","payload":{"type":"token_count","info":{"model":"B","last_token_usage":{"total_tokens":17},"model_context_window":1000,"total_token_usage":{"input_tokens":10}}}}`, 17},
	} {
		t.Run(tc.engine, func(t *testing.T) {
			for _, warm := range []bool{false, true} {
				path := filepath.Join(t.TempDir(), "tail.jsonl")
				const prefix = "{\"type\":\"progress\"}\n"
				mustWrite(t, path, prefix)
				if warm {
					manualUsage(tc.engine, path)
				}
				appendRaw(t, path, tc.call+"\r")
				e := manualAnalysis(tc.engine, path)
				if e.hasUsage || e.usage.Context != 0 || e.usage.Model != "" || e.usage.Window != 0 || e.usage.Telemetry != nil || e.usageOffset != int64(len(prefix)) {
					t.Fatalf("warm=%t before LF: usage=%+v offset=%d", warm, e.usage, e.usageOffset)
				}
				appendRaw(t, path, "\n")
				e = manualAnalysis(tc.engine, path)
				if !e.hasUsage || e.usage.Context != tc.context || e.usage.Model != "B" || e.usageOffset != e.size {
					t.Fatalf("warm=%t after LF: usage=%+v offset=%d/%d", warm, e.usage, e.usageOffset, e.size)
				}
			}
		})
	}
}

// A raster with trailing padding, as in TestClaudeImageRecordAndRetention.
func meterPNG(t *testing.T, padding int) string {
	t.Helper()
	return base64.StdEncoding.EncodeToString(append(testPNGBytes(t, 2, 3), make([]byte, padding)...))
}

func TestManualUsagePickerAcrossImage(t *testing.T) {
	const selection = `{"type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{"model":"B","reasoning_effort":"high"}}}` + "\n"
	const initial = `{"type":"event_msg","payload":{"type":"token_count","info":{"model_context_window":1000,"last_token_usage":{"total_tokens":9},"total_token_usage":{"input_tokens":6,"cached_input_tokens":2,"output_tokens":3}}}}` + "\n"
	const call = `{"type":"event_msg","payload":{"type":"token_count","info":{"model":"A","model_context_window":null,"last_token_usage":{"total_tokens":17}}}}` + "\n"
	for _, tc := range []struct {
		name       string
		padding, n int
	}{{"over-2MiB", manualTailBytes, 1}, {"over-8MiB", 1 << 20, 7}} {
		msg := `{"type":"response_item","payload":{"type":"message","content":[{"type":"input_image","image_url":"data:image/png;base64,` + meterPNG(t, tc.padding) + `"},{"type":"input_text","text":"look"}]}}` + "\n"
		for _, mode := range []string{"cold", "batch", "step"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "rollout.jsonl")
				mustWrite(t, path, selection+initial)
				if mode != "cold" {
					manualUsage("codex", path)
				}
				for i := 1; i <= tc.n; i++ {
					appendRaw(t, path, msg)
					if mode == "step" {
						u, ok := manualUsage("codex", path)
						if u.Model != "B" || ok != (len(initial)+i*len(msg) <= manualWideTailBytes) || !ok && (u.Window != 0 || u.Telemetry != nil || u.Cache != nil) {
							t.Fatalf("after %d images: usage=%+v known=%t", i, u, ok)
						}
					}
				}
				appendRaw(t, path, call)
				e := manualAnalysis("codex", path)
				if !e.hasUsage || e.usage.Model != "B" || e.usage.Context != 17 || e.usage.Window != 1000 || e.effort != "high" ||
					e.usage.Telemetry == nil || e.usage.Telemetry.OutputTokens != 3 || e.usage.Cache == nil {
					t.Fatalf("picker lost across %d images: usage=%+v effort=%q", tc.n, e.usage, e.effort)
				}
			})
		}
	}
	// A larger rewrite on the same inode must discard the old selection.
	path := filepath.Join(t.TempDir(), "rewrite.jsonl")
	mustWrite(t, path, selection)
	manualUsage("codex", path)
	mustWrite(t, path, strings.Repeat(" ", 100)+call)
	if e := manualAnalysis("codex", path); e.usage.Model != "A" || e.effort != "" {
		t.Fatalf("stale selection after rewrite: usage=%+v effort=%q", e.usage, e.effort)
	}
}

func TestMeterLargeClaudeImage(t *testing.T) {
	// Both the real type and the accounting follow the image. Only the
	// assistant's usage should count, even if content has matching fields.
	const stamp = `"timestamp":"2026-11-12T12:00:10Z"`
	const text = `{"type":"text","text":"see image","extra":{"usage":{"output_tokens":999},"model":"wrong","isApiErrorMessage":true}}`
	data := meterPNG(t, 7<<20)
	// JSON escapes inside a base64 string are part of the native format.
	image := `{"source":{"data" : "\u0069` + data[1:100] + `\r\n` + data[100:] + `","type":"base64"},"type":"image"}`
	user := `{"message":{"role":"user","content":[` + text + "," + image + `]},"type":"user",` + stamp + "}\n"
	call := `{"message":{"role":"assistant","content":[` + image + "," + text + `],"id":"actual","model":"B","usage":{"input_tokens":3,"output_tokens":7,"cache_read_input_tokens":5,"cache_creation_input_tokens":2}},"type":"assistant",` + stamp + "}"
	path := filepath.Join(t.TempDir(), "large.jsonl")
	// Once the initial budgeted scan reaches EOF, a later poll should
	// process the whole append, including the call after the user image.
	const title = `{"type":"custom-title","customTitle":"kept"}` + "\n"
	mustWrite(t, path, title)
	manualCache.Lock()
	manualCache.files["claude\x00"+path] = &manualFileEntry{titles: &manualTitleReader{file: jsonlFile{path: path, maxOffset: 1}}}
	manualCache.Unlock()
	if e := manualAnalysis("claude", path); !e.scanComplete || e.title != "kept" {
		t.Fatalf("initial title = %q complete=%t", e.title, e.scanComplete)
	}
	appendRaw(t, path, user)
	appendRaw(t, path, call)
	before := int64(len(title) + len(user))
	u, r := NewUsageScanner("claude", path, 0, "", ""), NewRateScanner("claude", path, 0)
	if got, err := u.Read(); err != nil || len(got) != 0 || u.Offset() != before {
		t.Fatalf("before LF: usage=%+v offset=%d err=%v", got, u.Offset(), err)
	}
	if got, err := r.Read(); err != nil || len(got) != 1 || got[0].Kind != RateDispatch || r.Offset() != before {
		t.Fatalf("before LF: rates=%+v offset=%d err=%v", got, r.Offset(), err)
	}
	if e := manualAnalysis("claude", path); !e.scanComplete || e.hasUsage || e.usageOffset != before {
		t.Fatalf("before LF: manual=%+v offset=%d", e.usage, e.usageOffset)
	}
	appendRaw(t, path, "\n")
	end := before + int64(len(call)+1)
	if got, err := u.Read(); err != nil || len(got) != 1 || got[0].Key != "actual" || got[0].Model != "B" ||
		got[0].Input != 3 || got[0].Output != 7 || got[0].CacheRead != 5 || got[0].CacheWrite != 2 || len(u.UpstreamErrors()) != 0 || u.Offset() != end {
		t.Fatalf("after LF: usage=%+v offset=%d err=%v", got, u.Offset(), err)
	}
	if got, err := r.Read(); err != nil || len(got) != 1 || got[0].Kind != RateUsage || got[0].Key != "actual" || got[0].Model != "B" ||
		got[0].Input != 3 || got[0].Output != 7 || got[0].CacheRead != 5 || got[0].CacheWrite != 2 || r.Offset() != end {
		t.Fatalf("after LF: rates=%+v offset=%d err=%v", got, r.Offset(), err)
	}
	if e := manualAnalysis("claude", path); !e.hasUsage || e.usage.Context != 10 || e.usage.Model != "B" || e.usage.Compactions != 0 || e.usageOffset != end {
		t.Fatalf("after LF: manual=%+v offset=%d", e.usage, e.usageOffset)
	}
	appendRaw(t, path, `{"type":"assistant","message":{"model":"C","usage":{"input_tokens":21}}}`+"\n")
	if e := manualAnalysis("claude", path); e.usage.Context != 21 || e.usage.Model != "C" {
		t.Fatalf("newer call after image: %+v", e.usage)
	}
}

func TestMeterCodexImageSkipsMessageKeepsToolDispatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	const prefix = `{"type":"turn_context","payload":{"model":"B"}}
{"type":"event_msg","timestamp":"2026-11-12T12:00:09Z","payload":{"type":"token_count","info":{"model":"A","last_token_usage":{"total_tokens":17},"total_token_usage":{"total_tokens":17}}}}
`
	const item = `"type":"response_item","timestamp":"2026-11-12T12:00:10Z"`
	content := `"content":[{"type":"input_image","image_url":"data:image/png;base64,` + meterPNG(t, 7<<20) + `"},{"type":"input_text","text":"look"}]`
	late := `{"payload":{` + content + `,"type":"message"},` + item + `}`
	mustWrite(t, path, prefix+late)
	// The first pass ends before the last LF. On reaching EOF, the pending
	// image must not hide the preceding accounting, even on a quiet file.
	manualCache.Lock()
	manualCache.files["codex\x00"+path] = &manualFileEntry{scanner: newCompactionScannerWith("codex", path, 0, 1, compactScanDeadline)}
	manualCache.Unlock()
	var e manualFileEntry
	for range 3 {
		e = manualAnalysis("codex", path)
	}
	if !e.scanComplete || e.usage.Context != 17 || e.usage.Model != "B" || e.usageOffset != int64(len(prefix)) {
		t.Fatalf("pending image: usage=%+v offset=%d", e.usage, e.usageOffset)
	}
	early := `{` + item + `,"payload":{"type":"message",` + content + `}}` + "\n"
	tool := `{` + item + `,"payload":{"output":"` + strings.Repeat("x", 300<<10) + `","type":"custom_tool_call_output"}}` + "\n"
	appendRaw(t, path, "\n"+early+tool)
	end := int64(len(prefix) + len(late) + 1 + len(early) + len(tool))
	u := NewUsageScanner("codex", path, 0, "", "")
	if got, err := u.Read(); err != nil || len(got) != 1 || got[0].Model != "B" || u.Offset() != end {
		t.Fatalf("usage=%+v offset=%d err=%v", got, u.Offset(), err)
	}
	r := NewRateScanner("codex", path, 0)
	if got, err := r.Read(); err != nil || len(got) != 2 || got[0].Kind != RateUsage || got[1].Kind != RateDispatch || r.Offset() != end {
		t.Fatalf("rates=%+v offset=%d err=%v", got, r.Offset(), err)
	}
	if e := manualAnalysis("codex", path); e.usage.Model != "B" || e.hasUsage || e.usage.Compactions != 0 || e.usageOffset != end {
		t.Fatalf("only selection survives outside the tail: usage=%+v offset=%d", e.usage, e.usageOffset)
	}
}

func TestMeterOversizedClaudeNonImages(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large.jsonl")
	const tail = `],"usage":{"output_tokens":7}},"timestamp":"2026-11-12T12:00:10Z"}` + "\n"
	const prefix = `{"type":"assistant","message":{"id":"bad","content":[`
	padding := strings.Repeat("x", maxRecord)
	mustWrite(t, path, prefix+`{"type":"text","text":"`+padding+`"}`+tail)
	appendRaw(t, path, prefix+`{"type":"image","source":{"type":"base64","data":"`+padding+`"}}`+tail)
	appendRaw(t, path, `{"type":"assistant","message":{"id":"ok","content":[`+tail)
	bill, berr := NewUsageScanner("claude", path, 0, "", "").Read()
	live, lerr := NewRateScanner("claude", path, 0).Read()
	if berr == nil || lerr == nil || len(bill) != 1 || len(live) != 1 || bill[0].Key != "ok" || live[0].Key != "ok" {
		t.Fatalf("usage=%+v err=%v live=%+v err=%v", bill, berr, live, lerr)
	}
}

func TestMeterImageProjection(t *testing.T) {
	// Force key, header, escaped digits and padding across chunk boundaries.
	raw := append(testJPEGWithLargeEXIF(t, 5, 7, 36<<10), make([]byte, 2<<20)...)
	data := base64.StdEncoding.EncodeToString(raw)
	data = strings.NewReplacer("/", `\/`, "+", `\u002b`).Replace(data)
	for _, tc := range []struct {
		name, insert string
		valid        bool
	}{
		{"wrapped", `\r\n`, true},
		{"bad digit", "!", false},
		{"bad padding", "====", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line := []byte(`{"message":{"content":[{"type":"image","source":{"type":"base64","data":"` + data[:2<<20] + tc.insert + data[2<<20:] + `"}}]}}` + "\n")
			for _, step := range []int{1, 4093, 256 << 10} {
				var dst bytes.Buffer
				var image meterImageData
				for start := 0; start < len(line); start += step {
					if !image.write(&dst, line[start:min(start+step, len(line))]) {
						t.Fatalf("unexpected overflow at chunk size %d", step)
					}
				}
				if acceptMeterImage(dst.Bytes(), 0) != tc.valid || tc.valid && dst.Len() >= len(line)/2 {
					t.Fatalf("chunk size %d, projected %d of %d bytes", step, dst.Len(), len(line))
				}
			}
		})
	}
}

func TestMeterImageProjectionSize(t *testing.T) {
	// Stream the common prefix once, stopping at the final padding byte
	// of a 20 MiB PNG. The full encoded value would be about 28 MB.
	const block = `{"type":"image","source":{"type":"base64","data":"`
	const end = `"}}`
	header := strings.TrimRight(meterPNG(t, 0), "=")
	var dst bytes.Buffer
	var image meterImageData
	if !image.write(&dst, []byte(`{"message":{"content":[`+block+header)) {
		t.Fatal("header rejected")
	}
	chunk := bytes.Repeat([]byte("A"), 256<<10)
	for left := maxImageBase64Len - len(header) - 1; left > 0; left -= len(chunk) {
		if !image.write(&dst, chunk[:min(len(chunk), left)]) {
			t.Fatal("valid image exceeded the metadata limit")
		}
	}
	for _, tc := range []struct {
		suffix string
		valid  bool
	}{
		{"=", true},
		{`\u003d`, true},
		{`=\r\n`, false},
		{`\u003d\u000a`, false},
		{`\r\n=`, false},  // encoded size
		{`\u0041`, false}, // decoded size
		{"A" + end + "," + block + meterPNG(t, 0), true}, // valid companion
	} {
		b, state := bytes.NewBuffer(bytes.Clone(dst.Bytes())), image
		if !state.write(b, []byte(tc.suffix+end+`]}}`)) || acceptMeterImage(b.Bytes(), 0) != tc.valid {
			t.Errorf("suffix %q: want accepted=%v", tc.suffix, tc.valid)
		}
	}
}
