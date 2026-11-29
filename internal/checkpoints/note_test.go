package checkpoints

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCheckpointNoteLimitAndUpdate(t *testing.T) {
	f := newFixture(t, Options{})
	mux := http.NewServeMux()
	f.svc.Register(mux)
	request := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		return w
	}
	endpoint := "/api/checkpoints?ws=" + f.ws.ID
	long, _ := json.Marshal(map[string]string{"note": strings.Repeat("中", 201)})
	if w := request("POST", endpoint, string(long)); w.Code != 400 || !strings.Contains(w.Body.String(), "200") {
		t.Fatalf("long create: %d %s", w.Code, w.Body)
	}
	cp := f.create(TriggerManual)
	notePath := "/api/checkpoints/" + cp.ID + "/note?ws=" + f.ws.ID
	exact := strings.Repeat("中", 200)
	body, _ := json.Marshal(map[string]string{"note": exact})
	if w := request("PUT", notePath, string(body)); w.Code != 200 {
		t.Fatalf("200 characters: %d %s", w.Code, w.Body)
	}
	if w := request("PUT", notePath, string(long)); w.Code != 400 || !strings.Contains(w.Body.String(), "200") {
		t.Fatalf("long update: %d %s", w.Code, w.Body)
	}
	if w := request("PUT", notePath, `{}`); w.Code != 400 {
		t.Fatalf("missing note: %d %s", w.Code, w.Body)
	}
	stored, err := f.svc.Get(f.ws.ID, cp.ID)
	if err != nil || stored.Note != exact {
		t.Fatalf("note changed after rejected update: %+v %v", stored, err)
	}
	if w := request("PUT", notePath, `{"note":""}`); w.Code != 200 {
		t.Fatalf("clear: %d %s", w.Code, w.Body)
	}
	stored, err = f.svc.Get(f.ws.ID, cp.ID)
	if err != nil || stored.Note != "" {
		t.Fatalf("clear note: %+v %v", stored, err)
	}
	if w := request("PUT", "/api/checkpoints/missing/note?ws="+f.ws.ID, `{"note":"x"}`); w.Code != 404 {
		t.Fatalf("missing checkpoint: %d %s", w.Code, w.Body)
	}
}

func TestManualCheckpointDeduplication(t *testing.T) {
	f := newFixture(t, Options{})
	auto := f.create(TriggerAuto)
	manual, err := f.svc.Create(f.ws.ID, TriggerManual, "", "")
	if err != nil || manual.Unchanged || manual.Checkpoint.ID == auto.ID {
		t.Fatalf("manual after auto: %+v %v", manual, err)
	}
	same, err := f.svc.Create(f.ws.ID, TriggerManual, "", "")
	if err != nil || !same.Unchanged || same.Checkpoint.ID != manual.Checkpoint.ID {
		t.Fatalf("identical manual: %+v %v", same, err)
	}
	noted, err := f.svc.Create(f.ws.ID, TriggerManual, "备注", "")
	if err != nil || noted.Unchanged || noted.Checkpoint.ID == manual.Checkpoint.ID || noted.Checkpoint.Note != "备注" {
		t.Fatalf("manual with note: %+v %v", noted, err)
	}
}

// FT154-03: both answers carry the host's defaults (the Keep option, auto
// off), not the values the user set.
func TestSettingsAnswerCarriesDefaults(t *testing.T) {
	f := newFixture(t, Options{Keep: 7})
	mux := http.NewServeMux()
	f.svc.Register(mux)
	for _, tc := range []struct{ method, path, body string }{
		{"PUT", "/api/checkpoints/settings", `{"auto":true,"keep":9}`},
		{"GET", "/api/checkpoints/settings?ws=" + f.ws.ID, ""},
	} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
		var v struct {
			Auto     bool `json:"auto"`
			Keep     int  `json:"keep"`
			Defaults *struct {
				Auto bool `json:"auto"`
				Keep int  `json:"keep"`
			} `json:"defaults"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || w.Code != 200 || !v.Auto || v.Keep != 9 || v.Defaults == nil || v.Defaults.Auto || v.Defaults.Keep != 7 {
			t.Fatalf("%s %s: %d %s", tc.method, tc.path, w.Code, w.Body)
		}
	}
}
