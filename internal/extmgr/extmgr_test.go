package extmgr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/control"
	"loom/internal/review"
	"loom/internal/worktrees"
)

// TestExtMgrHelperDaemon is invoked as a subprocess by TestDummyExtensionE2E
// when ARGO_EXT_TEST_HELPER=1 is set.
func TestExtMgrHelperDaemon(t *testing.T) {
	if os.Getenv("ARGO_EXT_TEST_HELPER") != "1" {
		return
	}
	sock := os.Getenv("ARGO_EXT_SOCKET")
	if sock == "" {
		t.Fatal("ARGO_EXT_SOCKET missing")
	}
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ln.Close()
		_ = os.Remove(sock)
	}()

	startedAt := time.Now()
	var healthDelay time.Duration
	if v := os.Getenv("ARGO_EXT_TEST_HEALTH_DELAY_MS"); v != "" {
		if ms, err := strconv.Atoi(v); err == nil && ms > 0 {
			healthDelay = time.Duration(ms) * time.Millisecond
		}
	}
	healthGate := os.Getenv("ARGO_EXT_TEST_HEALTH_GATE_FILE")
	neverHealthy := os.Getenv("ARGO_EXT_TEST_NEVER_HEALTHY") == "1"
	capName := os.Getenv("ARGO_EXT_TEST_CAP")
	if capName == "" {
		capName = "example-corp"
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /_ext/health", func(w http.ResponseWriter, _ *http.Request) {
		if neverHealthy {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if healthDelay > 0 && time.Since(startedAt) < healthDelay {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if healthGate != "" {
			if _, err := os.Stat(healthGate); err != nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /_ext/capabilities", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"capabilities": []string{capName}})
	})
	mux.HandleFunc("GET /_ext/doctor-tools", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"tools": []string{"example-cli"}})
	})
	mux.HandleFunc("GET /_ext/check-login", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "cli": "/usr/local/bin/example-cli"})
	})
	mux.HandleFunc("POST /_ext/worktree/protection", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Paths []string `json:"paths"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		res := map[string]worktrees.Protection{}
		for _, p := range req.Paths {
			res[p] = worktrees.Protection{Reasons: []worktrees.KeepReason{{Kind: "link", Label: "open MR on code.example.com"}}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"worktrees": res})
	})
	mux.HandleFunc("POST /_ext/scrub-title", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Text string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(map[string]any{"text": strings.ReplaceAll(req.Text, "code.example.com", "[redacted]")})
	})
	mux.HandleFunc("POST /_ext/control", func(w http.ResponseWriter, r *http.Request) {
		var req control.Request
		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"method": req.Method, "ok": true}})
	})
	mux.HandleFunc("POST /_ext/mr", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Op    string       `json:"op"`
			Input string       `json:"input"`
			Ref   review.MRRef `json:"ref"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Op {
		case "enabled":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "enabled": true})
		case "parse":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"ref": review.MRRef{
					Host:   "code.example.com",
					Repo:   "acme/service",
					Number: 42,
					URL:    "https://code.example.com/acme/service/merge_requests/42",
				},
			})
		case "get", "read":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":       true,
				"raw":      json.RawMessage(`{"id":42,"title":"Example MR"}`),
				"info":     review.MRInfo{Title: "Example MR", SourceBranch: "feat/demo", TargetBranch: "main"},
				"identity": "alice@example.com",
			})
		case "identity":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "identity": "alice@example.com"})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		}
	})
	mux.HandleFunc("GET /api/acme/ping", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"pong": "legacy-prefix"})
	})
	mux.HandleFunc("GET /api/ext/example-corp/ping", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"pong": "standard-prefix"})
	})
	mux.HandleFunc("GET /api/acme/cleanup/mac", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"pending":  []map[string]any{{"id": "c1", "version": 1, "domains": []string{"code.example.com"}, "browserData": true, "browserTabs": true, "keychain": false}},
			"receipts": []any{},
		})
	})
	mux.HandleFunc("POST /api/acme/cleanup/mac/ack", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	})

	_ = http.Serve(ln, mux)
}

func TestDummyExtensionE2E(t *testing.T) {
	if os.Getenv("ARGO_EXT_TEST_HELPER") == "1" {
		return
	}
	providers.ClearCLIRules()
	t.Cleanup(providers.ClearCLIRules)
	t.Cleanup(func() {
		providers.SetCommandReader(nil)
		providers.SetLeadPromptExtra(nil)
	})

	extRoot := t.TempDir()
	extDir := filepath.Join(extRoot, "example-corp")
	if err := os.MkdirAll(filepath.Join(extDir, "web", "js"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(extDir, "web", "css"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(extDir, "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, "web", "js", "entry.js"), []byte("export function activate() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, "web", "css", "theme.css"), []byte(".example { color: red; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, "prompts", "lead.txt"), []byte("Use example-cli for code.example.com tasks.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, "cli_rules.json"), []byte(`{"clis":[{"binary":"example-cli","help_text":"看 example-cli 帮助","rules":[{"path":["mr","status"],"text":"查示例 MR"}]}]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Build a tiny wrapper script that sets ARGO_EXT_TEST_HELPER=1 and execs this test binary.
	helperScript := filepath.Join(extDir, "run-helper.sh")
	script := "#!/bin/sh\nexport ARGO_EXT_TEST_HELPER=1\nexec \"" + os.Args[0] + "\" -test.run=^TestExtMgrHelperDaemon$\n"
	if err := os.WriteFile(helperScript, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	manifest := Manifest{
		ID:      "example-corp",
		Name:    "Example Corp Extension",
		Version: "1.0.0",
		Runtime: RuntimeSpec{
			Commands: map[string][]string{"default": {helperScript}},
		},
		Contributes: Contributes{
			API:                  &APISpec{Prefixes: []string{"/api/acme/"}},
			CapabilitiesEndpoint: "/_ext/capabilities",
			Control: &ControlSpec{
				Prefixes:            []string{"example."},
				TaskReadonlyMethods: []string{"example.status", "example.mr.status"},
			},
			MRBackend:           true,
			WorktreeProtection:  true,
			TitleScrubber:       true,
			DoctorToolsEndpoint: "/_ext/doctor-tools",
			CredentialChecks:    []CredentialCheck{{CLI: "example-cli", Endpoint: "/_ext/check-login", Label: "example-cli 凭据"}},
			DomainCleanup: &DomainCleanupSpec{
				StatePath: "/api/acme/cleanup/mac",
				AckPath:   "/api/acme/cleanup/mac/ack",
			},
			Web: &WebSpec{
				Dir:    "web",
				Entry:  "js/entry.js",
				Styles: []WebStyleDef{{Path: "css/theme.css", Cap: "example-corp"}},
			},
			CLIRules:     "cli_rules.json",
			AgentPrompts: &AgentPromptsSpec{LeadAppendFile: "prompts/lead.txt"},
		},
	}
	mb, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, ManifestFile), mb, 0o644); err != nil {
		t.Fatal(err)
	}

	mgr, err := NewFromDir(extRoot)
	if err != nil {
		t.Fatalf("NewFromDir: %v", err)
	}
	defer mgr.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// 1. Capabilities, doctor tools, credential checks, title scrubber, lead prompt
	if caps := mgr.Capabilities(); len(caps) != 1 || caps[0] != "example-corp" {
		t.Fatalf("Capabilities = %v", caps)
	}
	if tools := mgr.DoctorTools(); len(tools) != 1 || tools[0] != "example-cli" {
		t.Fatalf("DoctorTools = %v", tools)
	}
	if cred, ok := mgr.CheckCredential(ctx, "example-cli"); !ok || !cred.OK {
		t.Fatalf("CheckCredential = %+v, %v", cred, ok)
	}
	if scrubbed := mgr.ScrubTitle("review code.example.com PR"); scrubbed != "review [redacted] PR" {
		t.Fatalf("ScrubTitle = %q", scrubbed)
	}
	if extra := mgr.LeadPromptExtra(); !strings.Contains(extra, "code.example.com") {
		t.Fatalf("LeadPromptExtra = %q", extra)
	}

	// 2. Worktree protection
	wp := mgr.WorktreeProtection(ctx, []string{"/tmp/wt1"})
	if len(wp["/tmp/wt1"].Reasons) != 1 || wp["/tmp/wt1"].Reasons[0].Kind != "link" {
		t.Fatalf("WorktreeProtection = %+v", wp)
	}

	// 3. HTTP proxy (standard + legacy prefix), web assets, and generic /api/cleanup/mac
	mux := http.NewServeMux()
	mgr.Register(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	for _, tc := range []struct{ path, want string }{
		{"/api/ext/example-corp/ping", "standard-prefix"},
		{"/api/acme/ping", "legacy-prefix"},
		{"/ext/example-corp/js/entry.js", "export function activate"},
		{"/api/cleanup/mac?client=c1", "code.example.com"},
	} {
		resp, err := http.Get(ts.URL + tc.path)
		if err != nil {
			t.Fatalf("GET %s: %v", tc.path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(b), tc.want) {
			t.Fatalf("GET %s -> %d %q, want %q", tc.path, resp.StatusCode, string(b), tc.want)
		}
	}
	ackResp, err := http.Post(ts.URL+"/api/cleanup/mac/ack", "application/json", bytes.NewBufferString(`{"id":"c1","client":"host1"}`))
	if err != nil || ackResp.StatusCode != 200 {
		t.Fatalf("POST /api/cleanup/mac/ack: %v %v", ackResp, err)
	}
	ackResp.Body.Close()

	// 4. Web boot entries, importmap, and stylesheets
	if imp := mgr.ImportMapEntries(); !strings.Contains(imp["/ext/example-corp/js/entry.js"], "?v=") {
		t.Fatalf("ImportMapEntries = %v", imp)
	}
	if styles := mgr.WebStyles(); len(styles) != 1 || styles[0].Cap != "example-corp" {
		t.Fatalf("WebStyles = %+v", styles)
	}
	if boots := mgr.WebBootEntries(); len(boots) != 1 || boots[0].ID != "example-corp" {
		t.Fatalf("WebBootEntries = %+v", boots)
	}

	// 5. MRBackend bridge
	mr := mgr.MRBackend()
	if !mr.Enabled() {
		t.Fatal("MRBackend.Enabled() = false")
	}
	ref, err := mr.ParseMR("https://code.example.com/acme/service/merge_requests/42")
	if err != nil || ref.Number != 42 || ref.Host != "code.example.com" {
		t.Fatalf("ParseMR = %+v, %v", ref, err)
	}
	_, info, err := mr.Get(ctx, ref)
	if err != nil || info.Title != "Example MR" || info.SourceBranch != "feat/demo" {
		t.Fatalf("Get = %+v, %v", info, err)
	}

	// 6. Control methods bridge
	if methods := mgr.TaskReadonlyMethods(); len(methods) != 2 {
		t.Fatalf("TaskReadonlyMethods = %v", methods)
	}
	ctrlSrv := control.NewServer()
	mgr.RegisterControl(ctrlSrv)
	ctrlSock := filepath.Join(t.TempDir(), "ctrl.sock")
	if err := ctrlSrv.Listen(ctrlSock); err != nil {
		t.Fatal(err)
	}
	defer ctrlSrv.Close()
	t.Setenv("XDG_STATE_HOME", filepath.Dir(ctrlSock))
	// Call via socket directly using control.CallSocket or matching control.sock name
	ctrlSock2 := filepath.Join(t.TempDir(), "control.sock")
	ctrlSrv2 := control.NewServer()
	mgr.RegisterControl(ctrlSrv2)
	if err := ctrlSrv2.Listen(ctrlSock2); err != nil {
		t.Fatal(err)
	}
	defer ctrlSrv2.Close()
	// Verify prefix forwarding over Unix socket
	conn, err := net.Dial("unix", ctrlSock2)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = conn.Write([]byte(`{"id":1,"method":"example.status"}` + "\n"))
	var ctrlResp struct {
		Result map[string]any `json:"result"`
		Error  string         `json:"error"`
	}
	if err := json.NewDecoder(conn).Decode(&ctrlResp); err != nil || ctrlResp.Error != "" || ctrlResp.Result["method"] != "example.status" {
		t.Fatalf("control call = %+v, err=%v", ctrlResp, err)
	}
}

func TestDiscoverIgnoresUnknownContributions(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "example")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	const manifest = `{"id":"example","contributes":{
		"vscode":{"dir":"unused","entry":"index.js"},
		"mr_backend":true,
		"web":{"dir":"web","entry":"entry.js"},
		"api":{"prefixes":["/api/example/"]}
	}}`
	if err := os.WriteFile(filepath.Join(dir, ManifestFile), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	list, err := DiscoverIn(root)
	if err != nil || len(list) != 1 {
		t.Fatalf("DiscoverIn = %+v, %v", list, err)
	}
	c := list[0].Manifest.Contributes
	if !c.MRBackend || c.Web == nil || c.Web.Dir != "web" || c.Web.Entry != "entry.js" ||
		c.API == nil || !slices.Equal(c.API.Prefixes, []string{"/api/example/"}) {
		t.Fatalf("mr_backend = %t, web = %+v, api = %+v", c.MRBackend, c.Web, c.API)
	}
}

func TestDiscoverPrefersArgoDirOverLoomDir(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdg)
	t.Setenv(EnvDir, "")
	if err := os.Unsetenv(EnvDir); err != nil {
		t.Fatal(err)
	}

	writeExt := func(brand, subdir, id, version string) string {
		dir := filepath.Join(xdg, brand, "extensions", subdir)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(Manifest{ID: id, Name: id, Version: version})
		if err := os.WriteFile(filepath.Join(dir, ManifestFile), b, 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	argoAlpha := writeExt("argo", "alpha", "alpha", "2.0.0")
	_ = writeExt("loom", "alpha", "alpha", "1.0.0")
	loomBeta := writeExt("loom", "beta", "beta", "1.0.0")

	got, err := Discover()
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("Discover len = %d (%+v), want 2", len(got), got)
	}
	if got[0].Manifest.ID != "alpha" || got[0].Manifest.Version != "2.0.0" || got[0].Dir != argoAlpha {
		t.Fatalf("alpha = %+v, want argo/extensions v2.0.0", got[0])
	}
	if got[1].Manifest.ID != "beta" || got[1].Dir != loomBeta {
		t.Fatalf("beta = %+v, want loom/extensions v1.0.0", got[1])
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newMockMRBackend(t *testing.T, handler func(reqBody []byte) (int, string)) *extMRBackend {
	t.Helper()
	ext := &Extension{
		Installed: Installed{
			Manifest: Manifest{
				ID:          "mock-mr",
				Contributes: Contributes{MRBackend: true},
			},
		},
		client: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				b, _ := io.ReadAll(r.Body)
				status, body := handler(b)
				return &http.Response{
					StatusCode: status,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			}),
		},
		done: make(chan struct{}),
	}
	mgr := &Manager{exts: []*Extension{ext}}
	return &extMRBackend{m: mgr}
}

func TestExtMRBackendRPCSinglePass(t *testing.T) {
	ctx := context.Background()
	ref := review.MRRef{Host: "code.example.com", Repo: "acme/svc", Number: 7}

	// 1. Success with large raw payload and raw-returning helpers.
	largeRaw := `{"blob":"` + strings.Repeat("x", 128<<10) + `"}`
	b := newMockMRBackend(t, func(reqBody []byte) (int, string) {
		var req map[string]any
		if err := json.Unmarshal(reqBody, &req); err != nil {
			t.Errorf("request body invalid json: %v", err)
		}
		switch req["op"] {
		case "files":
			return 200, `{"ok":true,"raw":` + largeRaw + `}`
		case "read":
			return 200, `{"ok":true,"raw":` + largeRaw + `,"info":{"title":"Big MR"},"identity":"dev@example.com"}`
		case "delete_draft", "publish":
			return 200, `{"ok":true}`
		default:
			return 200, `{"ok":true}`
		}
	})
	raw, err := b.Files(ctx, ref)
	if err != nil || string(raw) != largeRaw {
		t.Fatalf("Files len=%d err=%v", len(raw), err)
	}
	rr, err := b.ReadMR(ctx, ref, review.MRReadGet, false)
	if err != nil || string(rr.Raw) != largeRaw || rr.Info.Title != "Big MR" || rr.Identity != "dev@example.com" {
		t.Fatalf("ReadMR = %+v, err=%v", rr, err)
	}
	if err := b.DeleteDraft(ctx, ref, "d1"); err != nil {
		t.Fatalf("DeleteDraft: %v", err)
	}
	if err := b.Publish(ctx, ref, "lgtm"); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	// 2. Mapped error kinds + out == nil error.
	errCases := []struct {
		kind   string
		msg    string
		target error
	}{
		{"no_mr", "missing", review.ErrNoMR},
		{"invalid", "bad ref", review.ErrInvalid},
		{"unavailable", "down", review.ErrBackendUnavailable},
		{"not_logged_in", "auth", review.ErrNotLoggedIn},
		{"identity_changed", "switched", review.ErrIdentityChanged},
		{"failed", "boom", review.ErrBackendFailed},
		{"mystery", "custom err", nil},
	}
	for _, tc := range errCases {
		eb := newMockMRBackend(t, func([]byte) (int, string) {
			return 200, `{"ok":false,"kind":"` + tc.kind + `","error":"` + tc.msg + `","ref":{"number":99},"raw":{"a":1}}`
		})
		gotRef, err := eb.ParseMR("input")
		if err == nil {
			t.Fatalf("kind %s: expected error", tc.kind)
		}
		if gotRef != (review.MRRef{}) {
			t.Fatalf("kind %s: ParseMR leaked non-zero ref %+v on error", tc.kind, gotRef)
		}
		if tc.target != nil {
			if !errors.Is(err, tc.target) {
				t.Fatalf("kind %s: err = %v, want errors.Is %v", tc.kind, err, tc.target)
			}
		} else if err.Error() != tc.msg {
			t.Fatalf("kind %s: err = %q, want %q", tc.kind, err.Error(), tc.msg)
		}
		if gotRaw, rawErr := eb.Comments(ctx, ref); rawErr == nil || gotRaw != nil {
			t.Fatalf("kind %s: Comments = (%v, %v), want (nil, err)", tc.kind, gotRaw, rawErr)
		}
		if pubErr := eb.Publish(ctx, ref, "hi"); pubErr == nil {
			t.Fatalf("kind %s: Publish with out==nil expected error", tc.kind)
		}
	}

	// 3. Error response with type-mismatched payload field still maps env.Error and returns zero values.
	mismatch := newMockMRBackend(t, func([]byte) (int, string) {
		return 200, `{"ok":false,"kind":"invalid","error":"bad payload","info":"not-an-object","raw":[1,2]}`
	})
	gotRaw, gotInfo, err := mismatch.Get(ctx, ref)
	if !errors.Is(err, review.ErrInvalid) {
		t.Fatalf("type-mismatched error = %v, want ErrInvalidMR", err)
	}
	if gotRaw != nil || gotInfo != (review.MRInfo{}) {
		t.Fatalf("type-mismatched Get leaked values: raw=%q info=%+v", gotRaw, gotInfo)
	}

	// 4. Malformed JSON syntax error surfaces *json.SyntaxError.
	badJSON := newMockMRBackend(t, func([]byte) (int, string) {
		return 200, `{"ok":false,"error":"should-not-match",`
	})
	if _, err := badJSON.Identity(ctx); err == nil {
		t.Fatal("malformed JSON expected error")
	} else {
		var synErr *json.SyntaxError
		if !errors.As(err, &synErr) {
			t.Fatalf("malformed JSON err = %T (%v), want *json.SyntaxError", err, err)
		}
	}
}

func TestExtensionStreamSSEZeroCopy(t *testing.T) {
	stream := strings.Join([]string{
		": keepalive comment",
		"event: update",
		"data:   {\"id\":\"ev-1\",\"n\":1}   ",
		"",
		"id: 2",
		"data:\t{\"id\":\"ev-2\",\"n\":2}\t",
		"other: ignored",
		"data:{\"id\":\"ev-3\",\"n\":3}",
		"",
	}, "\n")
	ext := &Extension{
		client: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/_ext/events/test" {
					t.Errorf("unexpected path %q", r.URL.Path)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(stream)),
				}, nil
			}),
		},
		done: make(chan struct{}),
	}
	type evt struct {
		ID string `json:"id"`
		N  int    `json:"n"`
	}
	var got []evt
	err := ext.streamSSE(context.Background(), "/_ext/events/test", func(data []byte) {
		var ev evt
		if err := json.Unmarshal(data, &ev); err != nil {
			t.Errorf("unmarshal %q: %v", string(data), err)
			return
		}
		got = append(got, ev)
	})
	if err != nil {
		t.Fatalf("streamSSE: %v", err)
	}
	want := []evt{{ID: "ev-1", N: 1}, {ID: "ev-2", N: 2}, {ID: "ev-3", N: 3}}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("event %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func writeHelperExtension(t *testing.T, root, id string, extraEnv []string) {
	t.Helper()
	extDir := filepath.Join(root, id)
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var envLines strings.Builder
	envLines.WriteString("#!/bin/sh\nexport ARGO_EXT_TEST_HELPER=1\n")
	for _, kv := range extraEnv {
		envLines.WriteString("export " + kv + "\n")
	}
	envLines.WriteString("exec \"" + os.Args[0] + "\" -test.run=^TestExtMgrHelperDaemon$\n")
	helperScript := filepath.Join(extDir, "run-helper.sh")
	if err := os.WriteFile(helperScript, []byte(envLines.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := Manifest{
		ID:      id,
		Name:    id,
		Version: "1.0.0",
		Runtime: RuntimeSpec{
			Commands: map[string][]string{"default": {helperScript}},
		},
		Contributes: Contributes{
			CapabilitiesEndpoint: "/_ext/capabilities",
		},
	}
	mb, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, ManifestFile), mb, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestStartAsyncConcurrentAndWaitReady(t *testing.T) {
	if os.Getenv("ARGO_EXT_TEST_HELPER") == "1" {
		return
	}
	root := t.TempDir()
	writeHelperExtension(t, root, "ext-a", []string{"ARGO_EXT_TEST_HEALTH_DELAY_MS=250", "ARGO_EXT_TEST_CAP=cap-a"})
	writeHelperExtension(t, root, "ext-b", []string{"ARGO_EXT_TEST_HEALTH_DELAY_MS=250", "ARGO_EXT_TEST_CAP=cap-b"})

	mgr, err := NewFromDir(root)
	if err != nil {
		t.Fatalf("NewFromDir: %v", err)
	}
	defer mgr.Close()

	start := time.Now()
	mgr.StartAsync(context.Background())
	if d := time.Since(start); d > 150*time.Millisecond {
		t.Fatalf("StartAsync blocked for %v", d)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := mgr.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	// Verify both extensions became healthy and capabilities returns both in order.
	caps := mgr.Capabilities()
	if len(caps) != 2 || caps[0] != "cap-a" || caps[1] != "cap-b" {
		t.Fatalf("Capabilities = %v, want [cap-a cap-b]", caps)
	}
}

func TestCloseCancelsSlowWaitHealthyPromptly(t *testing.T) {
	if os.Getenv("ARGO_EXT_TEST_HELPER") == "1" {
		return
	}
	root := t.TempDir()
	writeHelperExtension(t, root, "ext-slow", []string{"ARGO_EXT_TEST_NEVER_HEALTHY=1"})

	mgr, err := NewFromDir(root)
	if err != nil {
		t.Fatalf("NewFromDir: %v", err)
	}
	mgr.StartAsync(context.Background())

	// Give the daemon a brief moment to enter waitHealthy.
	time.Sleep(50 * time.Millisecond)

	closeStart := time.Now()
	mgr.Close()
	if d := time.Since(closeStart); d > 2*time.Second {
		t.Fatalf("Close took %v while extension was in waitHealthy; want prompt cancellation", d)
	}
	// WaitReady must already be unblocked after Close.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := mgr.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady after Close: %v", err)
	}
}

func TestBootingExtensionReturns503Not502(t *testing.T) {
	if os.Getenv("ARGO_EXT_TEST_HELPER") == "1" {
		return
	}
	root := t.TempDir()
	gate := filepath.Join(t.TempDir(), "ready.gate")
	writeHelperExtension(t, root, "example-corp", []string{"ARGO_EXT_TEST_HEALTH_GATE_FILE=" + gate})

	mgr, err := NewFromDir(root)
	if err != nil {
		t.Fatalf("NewFromDir: %v", err)
	}
	defer mgr.Close()

	mux := http.NewServeMux()
	mgr.Register(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	mgr.StartAsync(context.Background())

	// While health gate is closed, requests must get 503 (never 502).
	for range 5 {
		resp, err := http.Get(ts.URL + "/api/ext/example-corp/ping")
		if err != nil {
			t.Fatalf("GET while booting: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("status while booting = %d, want 503", resp.StatusCode)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Open the health gate; WaitReady finishes and the proxy starts serving 200.
	if err := os.WriteFile(gate, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := mgr.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	resp, err := http.Get(ts.URL + "/api/ext/example-corp/ping")
	if err != nil {
		t.Fatalf("GET after ready: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), "standard-prefix") {
		t.Fatalf("GET after ready = %d %q, want 200 standard-prefix", resp.StatusCode, string(b))
	}
}

func TestMediaSSEPathsValidation(t *testing.T) {
	if os.Getenv("ARGO_EXT_TEST_HELPER") == "1" {
		return
	}
	var nilMgr *Manager
	if got := nilMgr.MediaSSEPaths(); got != nil {
		t.Fatalf("nil Manager.MediaSSEPaths() = %v, want nil", got)
	}

	mgr := newManagerFromList([]Installed{
		{
			Manifest: Manifest{
				ID: "alpha",
				Contributes: Contributes{
					API: &APISpec{
						Prefixes: []string{
							"/api/acme/",
							"/api/",             // too broad: must never open core routes
							"/api/hosts/",       // reserved desktop namespace
							"/api/auth/",        // reserved auth namespace
							"/api/ext/",         // shared /api/ext/ root
							"/api/ext/beta/",    // belongs to another extension
							"/non-api/",         // outside /api/
							"/api/dirty/../ok/", // non-clean
						},
						SSEPaths: []string{
							"/api/ext/alpha/events",      // valid under own standard prefix
							"/api/acme/live/events",      // valid under own custom prefix
							"/api/acme/purge/events",     // duplicate of DomainCleanup.EventsPath
							"/api/workspaces",            // core route: rejected
							"/api/hosts/self/events",     // desktop namespace: rejected
							"/api/auth/media-key",        // auth namespace: rejected
							"/api/ext/mr/badge",          // outside /api/ext/alpha/: rejected
							"/api/ext/beta/events",       // belongs to beta: rejected
							"/api/acme-other/events",     // prefix boundary mismatch: rejected
							"/api/acme/",                 // trailing slash: rejected
							"/api/acme/../workspaces",    // traversal: rejected
							"/api/acme/events?q=1",       // query string: rejected
							"/api/acme/events\x00stream", // NUL byte: rejected
							"/non-api/events",            // outside /api/: rejected
						},
					},
					DomainCleanup: &DomainCleanupSpec{
						StatePath:  "/api/acme/cleanup/mac",
						AckPath:    "/api/acme/cleanup/mac/ack",
						EventsPath: "/api/acme/purge/events",
					},
				},
			},
		},
		{
			Manifest: Manifest{
				ID: "gamma",
				Contributes: Contributes{
					API: &APISpec{
						Prefixes: []string{"/api/acme/", "/api/gamma/"}, // /api/acme/ already claimed by alpha
						SSEPaths: []string{"/api/acme/hijack/events", "/api/gamma/events"},
					},
				},
			},
		},
	})

	got := mgr.MediaSSEPaths()
	want := []string{
		"/api/acme/purge/events",
		"/api/ext/alpha/events",
		"/api/acme/live/events",
		"/api/gamma/events",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("MediaSSEPaths() = %v, want %v", got, want)
	}
}

func newMockProtectionExt(id string, fn func(paths []string) (int, string)) *Extension {
	return &Extension{
		Installed: Installed{
			Manifest: Manifest{
				ID:          id,
				Contributes: Contributes{WorktreeProtection: true},
			},
		},
		client: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				b, _ := io.ReadAll(r.Body)
				var req struct {
					Paths []string `json:"paths"`
				}
				_ = json.Unmarshal(b, &req)
				status, body := fn(req.Paths)
				return &http.Response{
					StatusCode: status,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			}),
		},
		done: make(chan struct{}),
	}
}

func TestWorktreeProtectionFailsClosed(t *testing.T) {
	if os.Getenv("ARGO_EXT_TEST_HELPER") == "1" {
		return
	}

	t.Run("stopped or crashed extension fails closed", func(t *testing.T) {
		closed := make(chan struct{})
		close(closed)
		mgr := &Manager{exts: []*Extension{
			{
				Installed: Installed{Manifest: Manifest{ID: "prot-stopped", Contributes: Contributes{WorktreeProtection: true}}},
				client:    &http.Client{},
				done:      closed,
			},
			{
				Installed: Installed{Manifest: Manifest{ID: "prot-no-runtime", Contributes: Contributes{WorktreeProtection: true}}},
			},
		}}
		got := mgr.WorktreeProtection(context.Background(), []string{"/tmp/wt1", "/tmp/wt2"})
		for _, p := range []string{"/tmp/wt1", "/tmp/wt2"} {
			if got[p].Error == "" || !strings.Contains(got[p].Error, "prot-stopped") || !strings.Contains(got[p].Error, "prot-no-runtime") || !strings.Contains(got[p].Error, "；") {
				t.Fatalf("path %s protection = %+v, want errors from both extensions joined by ；", p, got[p])
			}
		}
	})

	t.Run("http 500 fails closed with single-line error and continues merging", func(t *testing.T) {
		bad := newMockProtectionExt("prot-500", func([]string) (int, string) {
			return http.StatusInternalServerError, "db error\nstack trace line"
		})
		good := newMockProtectionExt("prot-ok", func(paths []string) (int, string) {
			res := map[string]worktrees.Protection{}
			for _, p := range paths {
				res[p] = worktrees.Protection{Reasons: []worktrees.KeepReason{{Kind: "link", Label: "tracked"}}}
			}
			b, _ := json.Marshal(map[string]any{"worktrees": res})
			return http.StatusOK, string(b)
		})
		mgr := &Manager{exts: []*Extension{bad, good}}
		got := mgr.WorktreeProtection(context.Background(), []string{"/tmp/wt1"})
		if got["/tmp/wt1"].Error == "" || !strings.Contains(got["/tmp/wt1"].Error, "prot-500") || strings.Contains(got["/tmp/wt1"].Error, "\n") {
			t.Fatalf("http 500 error = %q, want single-line error naming prot-500", got["/tmp/wt1"].Error)
		}
		if len(got["/tmp/wt1"].Reasons) != 1 || got["/tmp/wt1"].Reasons[0].Label != "tracked" {
			t.Fatalf("second extension reasons not merged: %+v", got["/tmp/wt1"])
		}
	})

	t.Run("partial map, unrequested keys, empty 200 body, null map, and duplicate paths", func(t *testing.T) {
		partial := newMockProtectionExt("prot-partial", func([]string) (int, string) {
			return http.StatusOK, `{"worktrees":{"/tmp/wt-a":{"reasons":[{"kind":"link","label":"kept"}]},"/tmp/unrequested":{"reasons":[{"kind":"link","label":"leak"}]}}}`
		})
		mgr := &Manager{exts: []*Extension{partial}}
		// Also test nil ctx normalization and duplicate paths deduplication.
		got := mgr.WorktreeProtection(nil, []string{"/tmp/wt-a", "/tmp/wt-a", "/tmp/wt-missing"})
		if len(got) != 2 {
			t.Fatalf("unexpected keys in result: %+v", got)
		}
		if _, leaked := got["/tmp/unrequested"]; leaked {
			t.Fatalf("unrequested key leaked into result: %+v", got)
		}
		if got["/tmp/wt-a"].Error != "" || len(got["/tmp/wt-a"].Reasons) != 1 {
			t.Fatalf("wt-a = %+v, want 1 reason without duplication and empty error", got["/tmp/wt-a"])
		}
		if got["/tmp/wt-missing"].Error == "" || !strings.Contains(got["/tmp/wt-missing"].Error, "prot-partial") {
			t.Fatalf("wt-missing = %+v, want non-empty error naming prot-partial", got["/tmp/wt-missing"])
		}

		for _, tc := range []struct {
			name, body string
		}{
			{"empty-200-body", ""},
			{"null-worktrees", `{"worktrees":null}`},
			{"empty-worktrees", `{"worktrees":{}}`},
		} {
			ext := newMockProtectionExt("prot-"+tc.name, func([]string) (int, string) {
				return http.StatusOK, tc.body
			})
			res := (&Manager{exts: []*Extension{ext}}).WorktreeProtection(context.Background(), []string{"/tmp/wt1"})
			if res["/tmp/wt1"].Error == "" || !strings.Contains(res["/tmp/wt1"].Error, "prot-"+tc.name) {
				t.Fatalf("%s: got %+v, want fail-closed error", tc.name, res["/tmp/wt1"])
			}
		}
	})

	t.Run("does not block on unrelated booting extension or empty paths", func(t *testing.T) {
		neverReady := make(chan struct{})
		unrelated := &Extension{Installed: Installed{Manifest: Manifest{ID: "unrelated-booting"}}}
		mgr := &Manager{exts: []*Extension{unrelated}, readyCh: neverReady}
		// No worktree_protection extension -> returns immediately without WaitReady.
		got := mgr.WorktreeProtection(context.Background(), []string{"/tmp/wt1"})
		if got["/tmp/wt1"].Error != "" {
			t.Fatalf("no declaring ext should not fail: %+v", got["/tmp/wt1"])
		}
		// Already-running worktree_protection extension + unrelated booting ext -> does not block.
		okExt := newMockProtectionExt("prot-ready", func([]string) (int, string) {
			return http.StatusOK, `{"worktrees":{"/tmp/wt1":{}}}`
		})
		mgr2 := &Manager{exts: []*Extension{unrelated, okExt}, readyCh: neverReady}
		got2 := mgr2.WorktreeProtection(context.Background(), []string{"/tmp/wt1"})
		if got2["/tmp/wt1"].Error != "" {
			t.Fatalf("already-running ext blocked or failed: %+v", got2["/tmp/wt1"])
		}
		// Empty paths with booting worktree_protection ext -> returns immediately.
		bootingProt := &Extension{Installed: Installed{Manifest: Manifest{ID: "prot-booting", Contributes: Contributes{WorktreeProtection: true}}}}
		mgr3 := &Manager{exts: []*Extension{bootingProt}, readyCh: neverReady}
		if empty := mgr3.WorktreeProtection(context.Background(), nil); len(empty) != 0 {
			t.Fatalf("empty paths = %+v, want empty map", empty)
		}
		// Booting worktree_protection ext + canceled/timed-out ctx -> fails closed with WaitReady error.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		got3 := mgr3.WorktreeProtection(ctx, []string{"/tmp/wt1"})
		if got3["/tmp/wt1"].Error == "" || !strings.Contains(got3["/tmp/wt1"].Error, "prot-booting") {
			t.Fatalf("booting timeout = %+v, want fail-closed error naming prot-booting", got3["/tmp/wt1"])
		}
	})

	t.Run("waits for StartAsync booting worktree_protection extension", func(t *testing.T) {
		root := t.TempDir()
		gate := filepath.Join(t.TempDir(), "prot.gate")
		writeHelperExtension(t, root, "prot-async", []string{"ARGO_EXT_TEST_HEALTH_GATE_FILE=" + gate})
		// Mark worktree_protection: true in manifest.
		mpath := filepath.Join(root, "prot-async", ManifestFile)
		var man Manifest
		raw, err := os.ReadFile(mpath)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &man); err != nil {
			t.Fatal(err)
		}
		man.Contributes.WorktreeProtection = true
		updated, _ := json.Marshal(man)
		if err := os.WriteFile(mpath, updated, 0o644); err != nil {
			t.Fatal(err)
		}

		mgr, err := NewFromDir(root)
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Close()
		mgr.StartAsync(context.Background())

		go func() {
			time.Sleep(80 * time.Millisecond)
			_ = os.WriteFile(gate, []byte("ok"), 0o600)
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		got := mgr.WorktreeProtection(ctx, []string{"/tmp/wt-async"})
		if got["/tmp/wt-async"].Error != "" || len(got["/tmp/wt-async"].Reasons) != 1 {
			t.Fatalf("StartAsync WorktreeProtection = %+v, want 1 reason and empty error", got["/tmp/wt-async"])
		}
	})
}

func TestExtMRBackendRPCStatusAndOKFlag(t *testing.T) {
	if os.Getenv("ARGO_EXT_TEST_HELPER") == "1" {
		return
	}
	ctx := context.Background()
	ref := review.MRRef{Host: "code.example.com", Repo: "acme/svc", Number: 9}

	cases := []struct {
		name           string
		status         int
		body           string
		wantSentinel   error
		noTrailingCols bool
	}{
		{"http-500-empty-object", http.StatusInternalServerError, `{}`, review.ErrBackendFailed, false},
		{"http-503-ok-false", http.StatusServiceUnavailable, `{"ok":false}`, review.ErrBackendUnavailable, false},
		{"http-502-plain-text", http.StatusBadGateway, `bad gateway`, review.ErrBackendUnavailable, false},
		{"http-504-plain-text", http.StatusGatewayTimeout, `gateway timeout`, review.ErrBackendUnavailable, false},
		{"http-400-structured-invalid", http.StatusBadRequest, `{"error":"bad json","kind":"invalid"}`, review.ErrInvalid, false},
		{"http-200-ok-false-empty-error", http.StatusOK, `{"ok":false}`, review.ErrBackendFailed, false},
		{"http-200-missing-ok", http.StatusOK, `{}`, review.ErrBackendFailed, false},
		{"http-200-ok-false-kind-failed-empty-msg", http.StatusOK, `{"ok":false,"kind":"failed"}`, review.ErrBackendFailed, true},
		{"http-200-ok-false-kind-invalid-empty-msg", http.StatusOK, `{"ok":false,"kind":"invalid"}`, review.ErrInvalid, true},
		{"http-200-ok-false-kind-unavailable-empty-msg", http.StatusOK, `{"ok":false,"kind":"unavailable"}`, review.ErrBackendUnavailable, true},
		{"http-200-ok-false-kind-not-logged-in-empty-msg", http.StatusOK, `{"ok":false,"kind":"not_logged_in"}`, review.ErrNotLoggedIn, true},
		{"http-200-ok-false-unknown-kind-empty-msg", http.StatusOK, `{"ok":false,"kind":"mystery"}`, review.ErrBackendFailed, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newMockMRBackend(t, func([]byte) (int, string) {
				return tc.status, tc.body
			})
			for _, op := range []struct {
				name string
				run  func() error
			}{
				{"Publish", func() error { return b.Publish(ctx, ref, "lgtm") }},
				{"DeleteDraft", func() error { return b.DeleteDraft(ctx, ref, "d1") }},
				{"Get", func() error {
					raw, info, err := b.Get(ctx, ref)
					if err == nil {
						return nil
					}
					if raw != nil || info != (review.MRInfo{}) {
						t.Errorf("Get leaked values on error: raw=%q info=%+v", raw, info)
					}
					return err
				}},
			} {
				err := op.run()
				if !errors.Is(err, tc.wantSentinel) {
					t.Fatalf("%s err = %v, want errors.Is %v", op.name, err, tc.wantSentinel)
				}
				if tc.noTrailingCols && strings.HasSuffix(err.Error(), ": ") {
					t.Fatalf("%s err = %q has dangling colon", op.name, err.Error())
				}
			}
		})
	}

	t.Run("stopped installed MR extension returns ErrBackendUnavailable while Enabled is false", func(t *testing.T) {
		closed := make(chan struct{})
		close(closed)
		mgr := &Manager{exts: []*Extension{{
			Installed: Installed{Manifest: Manifest{ID: "mr-down", Contributes: Contributes{MRBackend: true}}},
			client:    &http.Client{},
			done:      closed,
		}}}
		b := mgr.MRBackend()
		if b.Enabled() {
			t.Fatal("Enabled() = true on stopped extension, want false")
		}
		if _, _, err := b.Get(ctx, ref); !errors.Is(err, review.ErrBackendUnavailable) {
			t.Fatalf("Get on stopped extension = %v, want ErrBackendUnavailable", err)
		}
		if err := b.Publish(ctx, ref, "lgtm"); !errors.Is(err, review.ErrBackendUnavailable) {
			t.Fatalf("Publish on stopped extension = %v, want ErrBackendUnavailable", err)
		}
	})

	t.Run("no MR extension installed keeps ErrNoMR", func(t *testing.T) {
		b := (&Manager{}).MRBackend()
		if b.Enabled() {
			t.Fatal("Enabled() = true with no extension")
		}
		if _, _, err := b.Get(ctx, ref); !errors.Is(err, review.ErrNoMR) {
			t.Fatalf("Get with no extension = %v, want ErrNoMR", err)
		}
	})

	t.Run("already-running MR extension does not block on unrelated booting extension", func(t *testing.T) {
		neverReady := make(chan struct{})
		b := newMockMRBackend(t, func([]byte) (int, string) {
			return http.StatusOK, `{"ok":true,"enabled":true}`
		})
		b.m.exts = append([]*Extension{{Installed: Installed{Manifest: Manifest{ID: "unrelated-slow"}}}}, b.m.exts...)
		b.m.readyCh = neverReady
		if !b.Enabled() {
			t.Fatal("already-running MR extension blocked behind unrelated slow extension")
		}
	})

	t.Run("booting MR extension waits for WaitReady under StartAsync", func(t *testing.T) {
		root := t.TempDir()
		gate := filepath.Join(t.TempDir(), "mr.gate")
		writeHelperExtension(t, root, "mr-async", []string{"ARGO_EXT_TEST_HEALTH_GATE_FILE=" + gate})
		mpath := filepath.Join(root, "mr-async", ManifestFile)
		var man Manifest
		raw, err := os.ReadFile(mpath)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &man); err != nil {
			t.Fatal(err)
		}
		man.Contributes.MRBackend = true
		updated, _ := json.Marshal(man)
		if err := os.WriteFile(mpath, updated, 0o644); err != nil {
			t.Fatal(err)
		}

		mgr, err := NewFromDir(root)
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Close()
		mgr.StartAsync(context.Background())

		go func() {
			time.Sleep(80 * time.Millisecond)
			_ = os.WriteFile(gate, []byte("ok"), 0o600)
		}()
		b := mgr.MRBackend()
		tctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, info, err := b.Get(tctx, ref)
		if err != nil || info.Title != "Example MR" {
			t.Fatalf("booting Get = (%+v, %v), want Example MR", info, err)
		}
	})
}
