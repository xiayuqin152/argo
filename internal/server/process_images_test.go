package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/sessions"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

func TestLiteProcessKeepsMetadataOrderAndSharedSource(t *testing.T) {
	img := model.Image{Type: "image/png", Data: "YWJj"}
	items := []processItem{
		{Type: "steps", Steps: []model.Entry{{Role: "step", Text: "rg"}, {Role: "step", Text: "shot", Images: []model.Image{img}}}},
		{Type: "message", Role: "user", Images: []model.Image{img, img}},
		{Type: "message", Role: "error", Label: "错误", Text: "original failure"},
		{Type: "event", Name: "persona_relay", Role: "system", Text: "relay"},
	}
	lite := liteProcess(items)
	if len(lite) != len(items) || lite[2].Text != "original failure" || lite[3].Text != "relay" {
		t.Fatalf("lite changed order or text: %+v", lite)
	}
	if len(lite[1].Images) != 2 || lite[1].Images[0].Type != "image/png" || lite[1].Images[0].Data != "" || lite[1].Text != "" {
		t.Fatalf("image-only message metadata lost: %+v", lite[1])
	}
	if len(lite[0].Steps) != 2 || lite[0].Steps[1].Images[0].Type != "image/png" || lite[0].Steps[1].Images[0].Data != "" {
		t.Fatalf("step image metadata lost: %+v", lite[0].Steps)
	}
	if items[1].Images[0].Data != "YWJj" || items[0].Steps[1].Images[0].Data != "YWJj" {
		t.Fatal("liteProcess mutated shared source images")
	}
	raw, err := json.Marshal(lite[1])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"data"`) {
		t.Fatalf("lite JSON still includes image data: %s", raw)
	}
	if len(liteProcess(nil)) != 0 {
		t.Fatal("nil process changed")
	}
}

func TestProcessImageDataCompactDefaultAndFullQueries(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	root, _ := e.repos()
	ws := e.workspace(root)
	_, m := notificationAgent(t, e, ws, root)
	now := time.Now().UTC()
	record := func(o map[string]any) string { b, _ := json.Marshal(o); return string(b) }
	png := serverTestPNG(t, 4, 3)
	b64 := base64.StdEncoding.EncodeToString(png)
	imageBlock := map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": b64}}
	lines := []string{
		record(map[string]any{"type": "user", "uuid": "u-img", "timestamp": now.Add(-10 * time.Second), "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "看截图"}}}}),
		record(map[string]any{"type": "assistant", "uuid": "a-tool", "timestamp": now.Add(-9 * time.Second), "message": map[string]any{"content": []any{map[string]any{"type": "tool_use", "id": "tool-shot", "name": "Read", "input": map[string]any{"file_path": "shot.png"}}}}}),
		record(map[string]any{"type": "user", "uuid": "tr-shot", "timestamp": now.Add(-8 * time.Second), "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "tool-shot", "content": []any{imageBlock}}}}}),
		record(map[string]any{"type": "assistant", "uuid": "a-answer", "timestamp": now.Add(-7 * time.Second), "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "看到了"}}}}),
	}
	transcript := providers.ClaudeTranscriptPath(providers.NativeHome(m), root, m.RootSessionID)
	write(t, transcript, strings.Join(lines, "\n")+"\n")

	teamPath := "/api/agents/" + m.ID
	deadline := time.Now().Add(10 * time.Second)
	var full teamView
	for {
		w := e.do(http.MethodGet, teamPath, nil, bearer)
		if w.Code == http.StatusOK {
			_ = json.Unmarshal(w.Body.Bytes(), &full)
			if hasProcessImageData(full.Process) {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("team process never exposed the native image: %+v", full.Process)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !hasProcessImageData(full.Process) {
		t.Fatal("full team view missing image data")
	}

	// Default team response remains the full compatible representation.
	wFull := e.do(http.MethodGet, teamPath, nil, bearer)
	if wFull.Code != http.StatusOK || !strings.Contains(wFull.Body.String(), b64) {
		t.Fatalf("default team read lost image data: %d", wFull.Code)
	}
	fullETag := wFull.Header().Get("ETag")
	if fullETag == "" {
		t.Fatal("full team response has no ETag")
	}

	wLite := e.do(http.MethodGet, teamPath+"?images=0", nil, bearer)
	if wLite.Code != http.StatusOK {
		t.Fatalf("compact team read = %d %s", wLite.Code, wLite.Body)
	}
	liteETag := wLite.Header().Get("ETag")
	if liteETag == "" || liteETag == fullETag {
		t.Fatalf("compact/full ETags must both exist and differ: lite=%q full=%q", liteETag, fullETag)
	}
	if strings.Contains(wLite.Body.String(), b64) {
		t.Fatal("compact team response leaked embedded base64 data")
	}
	var lite teamView
	if err := json.Unmarshal(wLite.Body.Bytes(), &lite); err != nil {
		t.Fatal(err)
	}
	assertSameProcessShape(t, full.Process, lite.Process)
	if !hasProcessImageType(lite.Process, "image/png") {
		t.Fatal("compact team view dropped image metadata")
	}
	if err := jsonAbsentImageData(wLite.Body.Bytes()); err != nil {
		t.Fatal(err)
	}

	// Conditional revalidation stays per representation and cached view data is
	// never mutated by a compact reader.
	w304 := e.do(http.MethodGet, teamPath+"?images=0", nil, bearer, func(r *http.Request) { r.Header.Set("If-None-Match", liteETag) })
	if w304.Code != http.StatusNotModified || w304.Body.Len() != 0 {
		t.Fatalf("compact conditional read = %d body=%d", w304.Code, w304.Body.Len())
	}
	wFullAfter := e.do(http.MethodGet, teamPath, nil, bearer, func(r *http.Request) { r.Header.Set("If-None-Match", liteETag) })
	if wFullAfter.Code != http.StatusOK || !strings.Contains(wFullAfter.Body.String(), b64) {
		t.Fatalf("full read after compact lost data or wrongly revalidated: %d", wFullAfter.Code)
	}
	wLiteAfter := e.do(http.MethodGet, teamPath+"?images=0", nil, bearer)
	if wLiteAfter.Code != http.StatusOK || strings.Contains(wLiteAfter.Body.String(), b64) {
		t.Fatal("compact read after full leaked image data")
	}

	// Member detail endpoint follows the same contract.
	memberPath := teamPath + "/members/" + m.RootSessionID
	wMemberFull := e.do(http.MethodGet, memberPath, nil, bearer)
	if wMemberFull.Code != http.StatusOK || !strings.Contains(wMemberFull.Body.String(), b64) {
		t.Fatalf("default member read lost image data: %d %.200s", wMemberFull.Code, wMemberFull.Body)
	}
	wMemberLite := e.do(http.MethodGet, memberPath+"?images=0", nil, bearer)
	if wMemberLite.Code != http.StatusOK || strings.Contains(wMemberLite.Body.String(), b64) {
		t.Fatalf("compact member read leaked data: %d %.200s", wMemberLite.Code, wMemberLite.Body)
	}
	var memberFull, memberLite memberDetail
	if err := json.Unmarshal(wMemberFull.Body.Bytes(), &memberFull); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(wMemberLite.Body.Bytes(), &memberLite); err != nil {
		t.Fatal(err)
	}
	assertSameProcessShape(t, memberFull.Process, memberLite.Process)
	if !hasProcessImageType(memberLite.Process, "image/png") {
		t.Fatal("compact member view dropped image metadata")
	}
	if err := jsonAbsentImageData(wMemberLite.Body.Bytes()); err != nil {
		t.Fatal(err)
	}
	if tag := wMemberLite.Header().Get("ETag"); tag == "" {
		t.Fatal("compact member response has no ETag")
	} else if w := e.do(http.MethodGet, memberPath+"?images=0", nil, bearer, func(r *http.Request) { r.Header.Set("If-None-Match", tag) }); w.Code != http.StatusNotModified || w.Body.Len() != 0 {
		t.Fatalf("compact member conditional read = %d", w.Code)
	}

	// Answer endpoint exposes the same process images compactly and fully.
	answerPath := teamPath + "/answer"
	deadline = time.Now().Add(10 * time.Second)
	var answerFull answerView
	for {
		w := e.do(http.MethodGet, answerPath, nil, bearer)
		if w.Code == http.StatusOK {
			_ = json.Unmarshal(w.Body.Bytes(), &answerFull)
			if answerFull.Text == "看到了" && hasProcessImageData(answerFull.Process) {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("answer never exposed image data: text=%q process=%+v", answerFull.Text, answerFull.Process)
		}
		time.Sleep(20 * time.Millisecond)
	}
	wAnswerLite := e.do(http.MethodGet, answerPath+"?images=0", nil, bearer)
	if wAnswerLite.Code != http.StatusOK || strings.Contains(wAnswerLite.Body.String(), b64) {
		t.Fatalf("compact answer leaked data: %d %.200s", wAnswerLite.Code, wAnswerLite.Body)
	}
	var answerLite answerView
	if err := json.Unmarshal(wAnswerLite.Body.Bytes(), &answerLite); err != nil {
		t.Fatal(err)
	}
	assertSameProcessShape(t, answerFull.Process, answerLite.Process)
	if !hasProcessImageType(answerLite.Process, "image/png") {
		t.Fatal("compact answer dropped image metadata")
	}
	if err := jsonAbsentImageData(wAnswerLite.Body.Bytes()); err != nil {
		t.Fatal(err)
	}

	// Seen keeps the compatible default and honors the compact opt-in.
	wSeenFull := e.do(http.MethodPost, teamPath+"/seen", map[string]any{}, bearer)
	if wSeenFull.Code != http.StatusOK || !strings.Contains(wSeenFull.Body.String(), b64) {
		t.Fatalf("default seen response lost data: %d", wSeenFull.Code)
	}
	wSeenLite := e.do(http.MethodPost, teamPath+"/seen?images=0", map[string]any{}, bearer)
	if wSeenLite.Code != http.StatusOK || strings.Contains(wSeenLite.Body.String(), b64) {
		t.Fatalf("compact seen response leaked data: %d", wSeenLite.Code)
	}

	// Authentication still guards compact and full reads.
	for _, path := range []string{teamPath, teamPath + "?images=0", memberPath, memberPath + "?images=0", answerPath, answerPath + "?images=0"} {
		if w := e.do(http.MethodGet, path, nil); w.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s = %d", path, w.Code)
		}
	}
}

func TestExternalSessionAnswerCompactProcessImages(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	root := filepath.Join(home, "work", "external-answer-images")
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatal(err)
	}
	ws, err := workspacetest.Create(s.WS, "external answer", []workspace.Root{{Path: root}})
	if err != nil {
		t.Fatal(err)
	}
	const id = "5f0c6a7e-4444-4000-8000-000000000001"
	now := time.Now().UTC()
	record := func(o map[string]any) string { b, _ := json.Marshal(o); return string(b) }
	b64 := base64.StdEncoding.EncodeToString(serverTestPNG(t, 4, 3))
	imageBlock := map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": b64}}
	lines := []string{
		record(map[string]any{"type": "user", "sessionId": id, "cwd": root, "uuid": "u-img", "timestamp": now.Add(-10 * time.Second), "message": map[string]any{"role": "user", "content": "看截图"}}),
		record(map[string]any{"type": "assistant", "sessionId": id, "cwd": root, "uuid": "a-tool", "timestamp": now.Add(-9 * time.Second), "message": map[string]any{"content": []any{map[string]any{"type": "tool_use", "id": "tool-shot", "name": "Read", "input": map[string]any{"file_path": "shot.png"}}}}}),
		record(map[string]any{"type": "user", "sessionId": id, "cwd": root, "uuid": "tr-shot", "timestamp": now.Add(-8 * time.Second), "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "tool-shot", "content": []any{imageBlock}}}}}),
		record(map[string]any{"type": "assistant", "sessionId": id, "cwd": root, "uuid": "a-answer", "timestamp": now.Add(-7 * time.Second), "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "看到了"}}}}),
	}
	transcript := providers.ClaudeTranscriptPath(filepath.Join(home, ".claude"), root, id)
	write(t, transcript, strings.Join(lines, "\n")+"\n")
	row := sessions.External{Engine: "claude", ID: id, CWD: root, Home: filepath.Join(home, ".claude"), Transcript: transcript}
	rep := sessions.ExternalReport{Observation: 1, Supported: true, Sessions: []sessions.External{row}}
	s.wakes = &terminalWakes{}
	s.external = &externalWatch{s: s, observe: func(context.Context) (sessions.ExternalReport, error) { return rep, nil }}
	answer := func(query string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/api/sessions/"+id+"/answer?ws="+ws.ID+"&engine=claude&external=1"+query, nil)
		r.SetPathValue("id", id)
		w := httptest.NewRecorder()
		s.sessionAnswer(w, r)
		return w
	}
	fullW := answer("")
	if fullW.Code != http.StatusOK || !strings.Contains(fullW.Body.String(), b64) {
		t.Fatalf("default external answer lost image data: %d %.200s", fullW.Code, fullW.Body)
	}
	liteW := answer("&images=0")
	if liteW.Code != http.StatusOK || strings.Contains(liteW.Body.String(), b64) {
		t.Fatalf("compact external answer leaked image data: %d %.200s", liteW.Code, liteW.Body)
	}
	var full, lite answerView
	if err := json.Unmarshal(fullW.Body.Bytes(), &full); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(liteW.Body.Bytes(), &lite); err != nil {
		t.Fatal(err)
	}
	assertSameProcessShape(t, full.Process, lite.Process)
	if !hasProcessImageType(lite.Process, "image/png") {
		t.Fatal("compact external answer dropped image metadata")
	}
	if err := jsonAbsentImageData(liteW.Body.Bytes()); err != nil {
		t.Fatal(err)
	}
}

func hasProcessImageData(items []processItem) bool {
	for _, it := range items {
		for _, img := range it.Images {
			if img.Data != "" {
				return true
			}
		}
		for _, st := range it.Steps {
			for _, img := range st.Images {
				if img.Data != "" {
					return true
				}
			}
		}
	}
	return false
}

func hasProcessImageType(items []processItem, kind string) bool {
	for _, it := range items {
		for _, img := range it.Images {
			if img.Type == kind && img.Data == "" {
				return true
			}
		}
	}
	return false
}

func assertSameProcessShape(t *testing.T, full, lite []processItem) {
	t.Helper()
	if len(full) != len(lite) {
		t.Fatalf("process item count changed: full=%d lite=%d", len(full), len(lite))
	}
	for i := range full {
		a, b := full[i], lite[i]
		if a.Type != b.Type || a.Role != b.Role || a.Label != b.Label || a.Text != b.Text || a.Name != b.Name || a.ID != b.ID {
			t.Fatalf("process item %d changed: full=%+v lite=%+v", i, a, b)
		}
		if len(a.Images) != len(b.Images) {
			t.Fatalf("process item %d image count changed: full=%d lite=%d", i, len(a.Images), len(b.Images))
		}
		for j := range a.Images {
			if a.Images[j].Type != b.Images[j].Type || b.Images[j].Data != "" {
				t.Fatalf("process item %d image %d changed: full=%+v lite=%+v", i, j, a.Images[j], b.Images[j])
			}
		}
	}
}

func jsonAbsentImageData(body []byte) error {
	var decoded any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return err
	}
	var walk func(any) bool
	walk = func(v any) bool {
		switch x := v.(type) {
		case map[string]any:
			if _, ok := x["data"]; ok {
				return true
			}
			for _, child := range x {
				if walk(child) {
					return true
				}
			}
		case []any:
			for _, child := range x {
				if walk(child) {
					return true
				}
			}
		}
		return false
	}
	if walk(decoded) {
		return errImageDataPresent
	}
	return nil
}

var errImageDataPresent = jsonImageDataError("compact JSON contains image data")

type jsonImageDataError string

func (e jsonImageDataError) Error() string { return string(e) }

var _ = filepath.Join
