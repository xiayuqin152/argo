package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
)

type chatModelStateWire struct {
	Run      string `json:"run"`
	Terminal string `json:"terminal"`
	ID       string `json:"id"`
	Engine   string `json:"engine"`
	Profile  string `json:"profile"`
	State    string `json:"state"`
	Usage    struct {
		Model string `json:"model"`
	} `json:"usage"`
	ModelSelection string `json:"modelSelection"`
	DefaultModel   string `json:"defaultModel"`
	Effort         string `json:"effort"`
}

// A long session's full detail carries every embedded image in process; the
// model picker and idle wait must read the small projection instead.
func TestAgentModelStateOmitsLongSessionProcessImages(t *testing.T) {
	if isolate(t) {
		return
	}
	a := chatModelFixture(t, "claude")
	m, _ := store.Manifest(a.run)
	sid := providers.BindExplicit(m).SessionID
	transcript := providers.ClaudeTranscriptPath(providers.NativeHome(m), m.CWD, sid)
	// A real raster PNG larger than 3 MiB stays in the full process payload.
	rawImage := image.NewRGBA(image.Rect(0, 0, 1024, 1024))
	rng := rand.New(rand.NewSource(1))
	for i := range rawImage.Pix {
		rawImage.Pix[i] = byte(rng.Intn(256))
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, rawImage); err != nil {
		t.Fatal(err)
	}
	imageData := base64.StdEncoding.EncodeToString(encoded.Bytes())
	if len(imageData) <= 3<<20 {
		t.Fatalf("fixture image base64 = %d bytes, want > 3 MiB", len(imageData))
	}
	record := fmt.Sprintf(`{"type":"user","uuid":"shot","message":{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":%q}}]}}`+"\n", imageData)
	f, err := os.OpenFile(transcript, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(record); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	var detailBody []byte
	deadline := time.Now().Add(5 * time.Second)
	for {
		w := a.e.do(http.MethodGet, "/api/agents/"+a.run, nil, bearer)
		if w.Code == http.StatusOK && bytes.Contains(w.Body.Bytes(), []byte(`"images"`)) && bytes.Contains(w.Body.Bytes(), []byte(imageData[:64])) {
			detailBody = append([]byte(nil), w.Body.Bytes()...)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("full detail never exposed the appended image: code=%d len=%d", w.Code, w.Body.Len())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(detailBody) <= len(imageData) {
		t.Fatalf("full detail = %d bytes, want embedded image payload > %d", len(detailBody), len(imageData))
	}

	w := a.e.do(http.MethodGet, "/api/agents/"+a.run+"/model-state", nil, bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("model-state: %d %s", w.Code, w.Body)
	}
	body := w.Body.Bytes()
	if len(body) > 2048 {
		t.Fatalf("model-state projection = %d bytes, want tiny response", len(body))
	}
	for _, forbidden := range []string{`"process"`, `"images"`, `"userTurns"`, `"changes"`, `"steps"`} {
		if bytes.Contains(body, []byte(forbidden)) {
			t.Fatalf("model-state leaked %s: %s", forbidden, body)
		}
	}
	if bytes.Contains(body, []byte(imageData[:64])) {
		t.Fatal("model-state leaked the embedded image payload")
	}
	var state chatModelStateWire
	if err := json.Unmarshal(body, &state); err != nil {
		t.Fatalf("model-state JSON: %v %s", err, body)
	}
	var detail chatModelStateWire
	if err := json.Unmarshal(detailBody, &detail); err != nil {
		t.Fatalf("detail JSON: %v", err)
	}
	if state.Run != a.run || state.Run != detail.Run ||
		state.Terminal != a.term.ID || state.Terminal != detail.Terminal ||
		state.ID != sid || state.ID != detail.ID ||
		state.Engine != "claude" || state.Engine != detail.Engine ||
		state.Profile != "Fixture" || state.Profile != detail.Profile ||
		state.State != detail.State ||
		state.Usage.Model != detail.Usage.Model ||
		state.ModelSelection != detail.ModelSelection ||
		state.DefaultModel != detail.DefaultModel ||
		state.Effort != detail.Effort {
		t.Fatalf("model-state provenance differs from detail:\nstate  = %+v\ndetail = %+v", state, detail)
	}
}

func TestAgentModelStateMissingRunIsNotFound(t *testing.T) {
	if isolate(t) {
		return
	}
	a := chatModelFixture(t, "claude")
	w := a.e.do(http.MethodGet, "/api/agents/no-such-run/model-state", nil, bearer)
	if w.Code != http.StatusNotFound {
		t.Fatalf("missing run model-state = %d %s, want 404", w.Code, w.Body)
	}
}

func TestAgentModelStateOfOmitsProcessImagesAndOtherTranscripts(t *testing.T) {
	v := teamView{
		Run:            "run-1",
		Terminal:       "term-1",
		ID:             "native-1",
		Engine:         "claude",
		Profile:        "Fixture",
		ModelSelection: "selected-model",
		DefaultModel:   "default-model",
		Effort:         "high",
		Process:        []processItem{{Type: "message", Role: "user", Text: "long", Images: []model.Image{{Type: "image/png", Data: strings.Repeat("A", 4<<20)}}}},
		UserTurns:      []userTurnView{{NativeID: "u1", Text: strings.Repeat("t", 1<<20)}},
		Steps:          []stepGroup{{}},
	}
	v.State = state.Working
	v.Usage.Model = "observed-model"

	got := agentModelStateOf(v)
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > 512 {
		t.Fatalf("projection = %d bytes, want tiny response: %s", len(raw), raw)
	}
	for _, forbidden := range []string{`"process"`, `"images"`, `"userTurns"`, `"steps"`} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("projection leaked %s: %s", forbidden, raw)
		}
	}
	if got.Run != "run-1" || got.Terminal != "term-1" || got.ID != "native-1" || got.Engine != "claude" ||
		got.Profile != "Fixture" || got.State != string(state.Working) || got.Usage.Model != "observed-model" ||
		got.ModelSelection != "selected-model" || got.DefaultModel != "default-model" || got.Effort != "high" {
		t.Fatalf("projection fields changed: %+v", got)
	}
}

func TestAgentModelStateOfRealTranscriptOmitsLargeImage(t *testing.T) {
	home, cwd := t.TempDir(), t.TempDir()
	sid := "11111111-2222-4333-8444-555555555555"
	m := model.Manifest{
		ID: "run-1", RootSessionID: sid, CWD: cwd,
		Profile: model.Profile{Name: "Fixture", Engine: "claude", NativeHome: home, Args: []string{"--model", "selected-model"}},
	}
	rawImage := image.NewRGBA(image.Rect(0, 0, 1024, 1024))
	rng := rand.New(rand.NewSource(2))
	for i := range rawImage.Pix {
		rawImage.Pix[i] = byte(rng.Intn(256))
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, rawImage); err != nil {
		t.Fatal(err)
	}
	imageData := base64.StdEncoding.EncodeToString(encoded.Bytes())
	if len(imageData) <= 3<<20 {
		t.Fatalf("fixture image base64 = %d bytes, want > 3 MiB", len(imageData))
	}
	path := providers.ClaudeTranscriptPath(home, cwd, sid)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	record := fmt.Sprintf(`{"type":"user","uuid":"shot","message":{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":%q}}]}}`+"\n", imageData)
	if err := os.WriteFile(path, []byte(record), 0600); err != nil {
		t.Fatal(err)
	}

	snap := providers.Load(m)
	v := buildTeam(m, "term-1", snap, time.Now(), "")
	hasImage := false
	for _, item := range v.Process {
		for _, img := range item.Images {
			if img.Data == imageData {
				hasImage = true
			}
		}
	}
	if !hasImage {
		t.Fatalf("fixture transcript image did not reach the full process payload (process items=%d)", len(v.Process))
	}
	full, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if len(full) <= len(imageData) {
		t.Fatalf("full view = %d bytes, want embedded image payload > %d", len(full), len(imageData))
	}

	got := agentModelStateOf(v)
	projected, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if len(projected) > 1024 {
		t.Fatalf("projection = %d bytes, want tiny response", len(projected))
	}
	if bytes.Contains(projected, []byte(imageData[:64])) || bytes.Contains(projected, []byte(`"images"`)) {
		t.Fatalf("projection leaked transcript images: %s", projected)
	}
	if got.Run != v.Run || got.Terminal != v.Terminal || got.ID != sid || got.Engine != "claude" ||
		got.Profile != "Fixture" || got.State != string(v.State) || got.Usage.Model != v.Usage.Model ||
		got.ModelSelection != v.ModelSelection || got.DefaultModel != v.DefaultModel || got.Effort != v.Effort {
		t.Fatalf("projection provenance differs from view:\ngot = %+v\nview = %+v", got, v)
	}
}
