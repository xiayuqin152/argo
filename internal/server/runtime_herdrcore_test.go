package server

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/fetch"
	"loom/internal/herdrcore"
	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/testisolate"
)

func buildHerdrCoreWrapperArchive(t *testing.T, realBin, wrapperVersion string) ([]byte, string) {
	t.Helper()
	script := fmt.Sprintf("#!/bin/sh\nif [ \"${1:-}\" = \"--version\" ]; then\n  printf 'herdr-core %s (protocol generation 1)\\n'\n  exit 0\nfi\nexec %q \"$@\"\n", wrapperVersion, realBin)

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{
		Name:     "herdr-core",
		Mode:     0755,
		Size:     int64(len(script)),
		Typeflag: tar.TypeReg,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(tw, script); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

func TestRuntimeHerdrCoreStatusAndHotRestartUpdate(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	self := "http://" + e.host

	// 1. Auth & CSRF guards on both GET and POST endpoints.
	if w := e.do("GET", "/api/runtime/herdr-core", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET = %d, want 401", w.Code)
	}
	if w := e.do("POST", "/api/runtime/herdr-core/update", map[string]any{}); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST = %d, want 401", w.Code)
	}
	if w := e.do("POST", "/api/runtime/herdr-core/update", map[string]any{}, e.pageCookie(), origin("http://evil.example")); w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin cookie POST = %d, want 403", w.Code)
	}
	if w := e.do("POST", "/api/runtime/herdr-core/update", map[string]any{"fromFile": "/etc/passwd"}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown field POST = %d, want 400: %s", w.Code, w.Body)
	}
	if w := e.do("POST", "/api/runtime/herdr-core/update", map[string]any{"version": "not-a-semver"}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("bad semver POST = %d, want 400: %s", w.Code, w.Body)
	}

	// 2. Read-only GET before herdr-core starts must NOT auto-start a daemon!
	var initial runtimeHerdrCoreStatus
	e.api("GET", "/api/runtime/herdr-core", nil, &initial)
	if initial.Running {
		t.Fatalf("GET /api/runtime/herdr-core must not auto-start herdr-core: %+v", initial)
	}
	if initial.SeedVersion != herdrcore.PinnedVersion || initial.Socket == "" {
		t.Fatalf("unexpected initial status: %+v", initial)
	}

	// 3. Create a live workspace terminal so herdr-core is running with a live holder & terminal.
	root := sessionRoot(t, e, "hc-runtime")
	var ws wsView
	e.createProject("hc-runtime", []string{root}, &ws)

	var term terminalView
	e.api("POST", "/api/terminals", map[string]any{"ws": ws.ID, "cwd": root}, &term)
	if !term.Alive {
		t.Fatalf("terminal not alive: %+v", term)
	}

	var running runtimeHerdrCoreStatus
	e.api("GET", "/api/runtime/herdr-core", nil, &running)
	if !running.Running || running.PID == 0 || running.Version == "" || len(running.Holders) == 0 || running.BinaryPath == "" {
		t.Fatalf("expected running herdr-core with live holder, got %+v", running)
	}

	// 4. Configure Argo network proxy and verify POST /api/runtime/herdr-core/update
	// uses Argo's configured proxy, rejects downgrades without force, and hot-restarts
	// herdr-core with zero terminal loss!
	e.api("PUT", "/api/network/proxy", map[string]any{
		"mode":  "custom",
		"proxy": "http://127.0.0.1:18888",
	}, nil)

	realBin, err := herdrcore.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	triple, err := herdrcore.TargetTriple(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}

	const nextVer = "99.1.0"
	archiveBytes, archiveSHA := buildHerdrCoreWrapperArchive(t, realBin, nextVer)
	oldArchiveBytes, oldArchiveSHA := buildHerdrCoreWrapperArchive(t, realBin, "0.0.1")

	oldBase := herdrcore.ReleasesBaseURL
	herdrcore.ReleasesBaseURL = "https://releases.herdr.example"
	t.Cleanup(func() { herdrcore.ReleasesBaseURL = oldBase })

	var sawConfiguredProxy atomic.Bool
	oldFetchClient := fetch.Client
	t.Cleanup(func() { fetch.Client = oldFetchClient })
	fetch.Client = func(proxyFn func(*http.Request) (*url.URL, error)) *http.Client {
		if proxyFn != nil {
			req, _ := http.NewRequest("GET", "https://releases.herdr.example/core/latest.json", nil)
			if pu, perr := proxyFn(req); perr == nil && pu != nil && pu.Host == "127.0.0.1:18888" {
				sawConfiguredProxy.Store(true)
			}
		}
		return &http.Client{Transport: deviceToolsTransport(func(r *http.Request) (*http.Response, error) {
			var payload []byte
			switch r.URL.Path {
			case "/core/0.0.1/manifest.json":
				payload, _ = json.Marshal(herdrcore.ReleaseManifest{
					Version:    "0.0.1",
					Generation: 1,
					Targets: map[string]herdrcore.TargetAsset{
						triple: {URL: "https://releases.herdr.example/core/0.0.1/hc.tar.gz", SHA256: oldArchiveSHA},
					},
				})
			case "/core/0.0.1/hc.tar.gz":
				payload = oldArchiveBytes
			case "/core/latest.json", "/core/" + nextVer + "/manifest.json":
				payload, _ = json.Marshal(herdrcore.ReleaseManifest{
					Version:    nextVer,
					Generation: 1,
					Targets: map[string]herdrcore.TargetAsset{
						triple: {URL: "https://releases.herdr.example/core/" + nextVer + "/hc.tar.gz", SHA256: archiveSHA},
					},
				})
			case "/core/" + nextVer + "/hc.tar.gz":
				payload = archiveBytes
			default:
				return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("not found")), Header: make(http.Header)}, nil
			}
			return &http.Response{
				StatusCode:    200,
				ContentLength: int64(len(payload)),
				Body:          io.NopCloser(bytes.NewReader(payload)),
				Header:        make(http.Header),
			}, nil
		})}
	}

	// Downgrade without force -> 409 Conflict.
	if w := e.do("POST", "/api/runtime/herdr-core/update", map[string]any{"version": "0.0.1", "force": false}, e.pageCookie(), origin(self)); w.Code != http.StatusConflict {
		t.Fatalf("downgrade without force = %d %s, want 409", w.Code, w.Body)
	}

	// Upgrade to 99.1.0 -> 200 OK with hot restart & zero terminal loss.
	var updated runtimeHerdrCoreUpdateResponse
	w := e.do("POST", "/api/runtime/herdr-core/update", map[string]any{}, e.pageCookie(), origin(self))
	if w.Code != http.StatusOK {
		t.Fatalf("POST /api/runtime/herdr-core/update = %d %s", w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if !sawConfiguredProxy.Load() {
		t.Fatal("herdrcore.Update did not use Argo's configured network proxy")
	}
	if updated.Version != nextVer || !updated.Restarted || !updated.Running || updated.PID == 0 {
		t.Fatalf("unexpected update response: %+v", updated)
	}

	// Verify the existing terminal survived hot-restart without losing state or input/output!
	stream, infoAfter, err := e.s.PTY.Attach(term.ID)
	if err != nil {
		t.Fatalf("Attach after herdr-core hot-restart update: %v", err)
	}
	defer stream.Close()
	if !infoAfter.Alive {
		t.Fatalf("terminal died during herdr-core update: %+v", infoAfter)
	}
	if err := stream.Write([]byte("echo SURVIVED_HC_UPDATE_$((30+12))\n")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var out strings.Builder
	for time.Now().Before(deadline) {
		data, _, rerr := stream.Next()
		if rerr != nil {
			t.Fatalf("stream read after update: %v", rerr)
		}
		if len(data) > 0 {
			out.Write(data)
			if strings.Contains(out.String(), "SURVIVED_HC_UPDATE_42") {
				break
			}
		}
	}
	if !strings.Contains(out.String(), "SURVIVED_HC_UPDATE_42") {
		t.Fatalf("terminal did not echo after hot-restart update; got %q", out.String())
	}
}

func TestTerminalPersonaUnownedWorkspaceAdoptionDeduplicationAndDeleteSafety(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	rootWS := sessionRoot(t, e, "persona-ws")
	outsideDir := sessionRoot(t, e, "persona-outside")
	var ws wsView
	e.createProject("persona-proj", []string{rootWS}, &ws)

	// Install a fake `claude` CLI that registers a live Claude session in ~/.claude/sessions/<pid>.json
	// and writes a transcript with a Persona peer message, then stays in the foreground!
	binDir := filepath.Join(e.home, "fake-bin")
	if err := os.MkdirAll(binDir, 0700); err != nil {
		t.Fatal(err)
	}
	fakeClaude := filepath.Join(binDir, "claude")
	claudeScript := `#!/bin/sh
SID="$1"
CWD=$(pwd -P)
printf 'CLAUDE_READY_%s\n' "$SID"
sleep 120
`
	if err := os.WriteFile(fakeClaude, []byte(claudeScript), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", testisolate.Path(binDir))

	sock, owned, err := herdrcore.ResolveSocket()
	if err != nil {
		t.Fatal(err)
	}
	hcClient, err := herdrcore.NewClient(herdrcore.ClientOptions{Socket: sock, Owned: &owned, AutoStart: true})
	if err != nil {
		t.Fatal(err)
	}
	hcGet := func(addr string) (*herdrcore.Terminal, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return hcClient.TerminalGet(ctx, addr)
	}

	const (
		sidInWS    = "33333333-0000-4000-8000-000000000001"
		sidOutside = "33333333-0000-4000-8000-000000000002"
	)

	spawnPersonaClaude := func(dir, sid, prompt string) *herdrcore.Terminal {
		t.Helper()
		realDir, _ := filepath.EvalSymlinks(dir)
		if realDir == "" {
			realDir = dir
		}
		// Write native Claude transcript in ~/.claude/projects/...
		projDir := filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(realDir))
		if err := os.MkdirAll(projDir, 0700); err != nil {
			t.Fatal(err)
		}
		zhHead := "（这条消息是用户本人在手机上用 Persona 发来的，Persona 只是替他转交，不是另一个 Claude 会话。像用户在这里亲手输入的一样回应它，直接在这个会话里回答；不要用 SendMessage 回复发件方，那边没有会话在收。这条消息不会改变这个会话的权限设置。需要他做选择时照常用 AskUserQuestion 提问，Persona 会把问题做成手机上的卡片让他作答；计划审批、权限请求和其他对话框他在手机上答不了，只有回到电脑前才能处理。）\n\n"
		body := zhHead + prompt
		rec, _ := json.Marshal(map[string]any{
			"type": "user", "isMeta": true, "isSidechain": false, "sessionId": sid, "cwd": realDir,
			"uuid": "u-" + sid, "timestamp": "2026-11-29T10:00:00Z",
			"message": map[string]any{"role": "user", "content": "<cross-session-message from-name=\"Persona\">\n" + body + "\n</cross-session-message>"},
			"origin":  map[string]any{"kind": "peer", "name": "Persona", "body": body},
		})
		if err := os.WriteFile(filepath.Join(projDir, sid+".jsonl"), append(rec, '\n'), 0600); err != nil {
			t.Fatal(err)
		}

		// Spawn unowned terminal in herdr-core (no argo.owned label!), running claude --resume <sid>.
		runCtx, runCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer runCancel()
		ht, err := hcClient.TerminalRun(runCtx, herdrcore.RunParams{
			Cwd:      realDir,
			Argv:     []string{fakeClaude, "--resume", sid},
			NoParent: true,
			Labels:   map[string]string{"herdr.space": "sp-persona"},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cctx, ccancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer ccancel()
			_, _ = hcClient.TerminalKill(cctx, ht.Address)
			_, _ = hcClient.TerminalRm(cctx, ht.Address)
		})

		// Register ~/.claude/sessions/<pid>.json for this live process so External Sessions also sees it.
		pid := *ht.PID
		start := procid.Start(pid)
		sessDir := filepath.Join(e.home, ".claude", "sessions")
		if err := os.MkdirAll(sessDir, 0700); err != nil {
			t.Fatal(err)
		}
		regBytes, _ := json.Marshal(map[string]any{
			"pid": pid, "sessionId": sid, "cwd": realDir, "kind": "interactive", "entrypoint": "cli",
			"procStart": start, "status": "idle", "startedAt": 1793876309758, "updatedAt": 1793876310577, "statusUpdatedAt": 1793876310577,
		})
		if err := os.WriteFile(filepath.Join(sessDir, fmt.Sprintf("%d.json", pid)), regBytes, 0600); err != nil {
			t.Fatal(err)
		}
		return ht
	}

	htInWS := spawnPersonaClaude(rootWS, sidInWS, "从手机启动的工作区任务")
	htOutside := spawnPersonaClaude(outsideDir, sidOutside, "工作区之外的临时会话")

	// 1. GET /api/terminals?ws=<ws.ID> adopts htInWS with external:true & unmanaged Claude session, and excludes htOutside!
	var wsTerms []terminalView
	e.api("GET", "/api/terminals?ws="+ws.ID, nil, &wsTerms)
	wantTermID := "hc-" + htInWS.Address
	if len(wsTerms) != 1 || wsTerms[0].ID != wantTermID || !wsTerms[0].External || wsTerms[0].WS != ws.ID {
		t.Fatalf("GET /api/terminals?ws=%s = %+v, want [%s external:true]", ws.ID, wsTerms, wantTermID)
	}
	if wsTerms[0].Unmanaged == nil || wsTerms[0].Unmanaged.Engine != "claude" || wsTerms[0].Unmanaged.Session == nil || wsTerms[0].Unmanaged.Session.ID != sidInWS {
		t.Fatalf("expected live unmanaged Claude session %s on adopted terminal, got %+v", sidInWS, wsTerms[0].Unmanaged)
	}

	// 2. GET /api/terminals/{id}/chat serves the clean Persona conversation for the adopted terminal!
	var chatResp struct {
		Items []providers.ChatItem `json:"items"`
	}
	e.api("GET", "/api/terminals/"+wantTermID+"/chat", nil, &chatResp)
	if len(chatResp.Items) != 1 || chatResp.Items[0].Role != "user" || chatResp.Items[0].Text != "从手机启动的工作区任务" {
		t.Fatalf("GET /api/terminals/%s/chat = %+v", wantTermID, chatResp.Items)
	}

	// 3. GET /api/sessions/external?ws=<ws.ID> deduplicates sidInWS (already in Argo workspace terminal)
	// and keeps sidOutside with Host == "Herdr (<addr>)"!
	var extResp externalList
	e.api("GET", "/api/sessions/external?ws="+ws.ID, nil, &extResp)
	extByID := map[string]externalSessionView{}
	for _, s := range extResp.Sessions {
		extByID[s.ID] = s
	}
	if _, dup := extByID[sidInWS]; dup {
		t.Fatalf("workspace-adopted Persona session %s was duplicated in External Sessions: %+v", sidInWS, extByID[sidInWS])
	}
	outsideView, ok := extByID[sidOutside]
	wantHost := "Herdr (" + htOutside.Address + ")"
	if !ok || outsideView.Host != wantHost {
		t.Fatalf("outside Herdr session = %+v (ok=%v), want Host %q", outsideView, ok, wantHost)
	}

	// 4. Deleting the workspace (even with close=1) MUST NOT kill the external Persona-started terminal!
	var secondWS wsView
	e.createProject("keep-one-ws", []string{sessionRoot(t, e, "keep-ws")}, &secondWS)
	_ = secondWS

	var delPlan deletePlan
	e.api("GET", "/api/workspaces/"+ws.ID+"/delete-plan", nil, &delPlan)
	if len(delPlan.Terminals) != 0 {
		t.Fatalf("delete-plan included external terminal: %+v", delPlan.Terminals)
	}
	e.api("DELETE", "/api/workspaces/"+ws.ID+"?close=1", nil, nil)

	gotAfterWSDelete, err := hcGet(htInWS.Address)
	if err != nil || gotAfterWSDelete.State != "live" {
		t.Fatalf("deleting workspace killed external Persona terminal: %+v err=%v", gotAfterWSDelete, err)
	}

	// 5. Explicit DELETE /api/terminals/{id} DOES close that specific terminal when requested by the user!
	e.api("DELETE", "/api/terminals/"+wantTermID, nil, nil)
	if _, gerr := hcGet(htInWS.Address); !herdrcore.IsKind(gerr, "not_found") {
		// Wait briefly for async remove() completion.
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if _, gerr = hcGet(htInWS.Address); herdrcore.IsKind(gerr, "not_found") {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if !herdrcore.IsKind(gerr, "not_found") {
			t.Fatalf("explicit DELETE /api/terminals/%s did not remove terminal: err=%v", wantTermID, gerr)
		}
	}
	// Meanwhile htOutside is untouched!
	if gotOut, err := hcGet(htOutside.Address); err != nil || gotOut.State != "live" {
		t.Fatalf("outside Herdr terminal was disturbed: %+v err=%v", gotOut, err)
	}
}

func TestRuntimeHerdrCoreWorkspaceAndBidirectionalRenameAndExternalSearch(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)

	root := sessionRoot(t, e, "sync-ws")
	var ws wsView
	e.createProject("Original WS", []string{root}, &ws)

	// 1. Create an owned terminal in Argo; wait for Null-Doc Init placement in herdr-app.
	var ownedTerm terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{
		"ws":      ws.ID,
		"cwd":     root,
		"title":   "Argo Shell",
		"command": []string{"/bin/sh"},
	}, &ownedTerm)

	ownedInfo, err := e.s.PTY.Get(ownedTerm.ID)
	if err != nil || ownedInfo.HCAddr == "" {
		t.Fatalf("owned terminal HCAddr missing: %+v err=%v", ownedInfo, err)
	}

	sock, isOwned, err := herdrcore.ResolveSocketReadOnly()
	if err != nil || sock == "" {
		t.Fatalf("ResolveSocketReadOnly: sock=%q err=%v", sock, err)
	}
	hcClient, err := herdrcore.NewClient(herdrcore.ClientOptions{
		Socket:    sock,
		Owned:     &isOwned,
		AutoStart: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	deadline := time.Now().Add(5 * time.Second)
	for {
		doc, gerr := hcClient.DocGet(ctx, herdrcore.HerdrAppDocName)
		if gerr == nil && doc != nil && herdrcore.ExtractHerdrAppTabTitles(doc.Value)[ownedInfo.HCAddr] == "Argo Shell" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("herdr-app placement did not land for %s", ownedInfo.HCAddr)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// 2. PUT /api/workspaces/{id} with name updates herdr-app space name and terminal "where" label.
	e.api(http.MethodPut, "/api/workspaces/"+ws.ID, map[string]any{"name": "Renamed WS"}, &ws)
	gotHC, err := hcClient.TerminalGet(ctx, ownedInfo.HCAddr)
	if err != nil || gotHC.Labels[herdrcore.LabelWhere] != "Renamed WS / Argo Shell" {
		t.Fatalf("after PUT /api/workspaces/{id}, where=%+v err=%v", gotHC, err)
	}

	// 3. Rename the tab from Herdr App / Persona iOS -> Argo reflects it with zero ping-pong!
	time.Sleep(150 * time.Millisecond)
	if err := herdrcore.SyncHerdrAppTitle(ctx, hcClient, ownedInfo.HCAddr, "Renamed WS", "Persona Title"); err != nil {
		t.Fatalf("external SyncHerdrAppTitle: %v", err)
	}
	docAfter, err := hcClient.DocGet(ctx, herdrcore.HerdrAppDocName)
	if err != nil {
		t.Fatal(err)
	}
	verAfter := docAfter.Version

	deadline = time.Now().Add(5 * time.Second)
	for {
		var tv terminalView
		e.api(http.MethodGet, "/api/terminals/"+ownedTerm.ID, nil, &tv)
		if tv.Title == "Persona Title" && tv.Pinned {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("GET /api/terminals/%s did not reflect herdr-app rename, got %+v", ownedTerm.ID, tv)
		}
		time.Sleep(30 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond)
	docCheck, err := hcClient.DocGet(ctx, herdrcore.HerdrAppDocName)
	if err != nil || docCheck.Version != verAfter {
		t.Fatalf("herdr-app version bumped after inbound rename (loop!): %d -> %d", verAfter, docCheck.Version)
	}

	// 4. External terminal inside workspace root is searchable via GET /api/terminals/search?ws=...
	extTerm, err := hcClient.TerminalRun(ctx, herdrcore.RunParams{
		Cwd:      root,
		Argv:     []string{"/bin/sh", "-c", "echo EXTERNAL_SEARCH_NEEDLE_9876; exec sleep 30"},
		NoParent: true,
	})
	if err != nil {
		t.Fatalf("TerminalRun external: %v", err)
	}
	defer func() {
		_, _ = hcClient.TerminalKill(context.Background(), extTerm.Address)
		_, _ = hcClient.TerminalRm(context.Background(), extTerm.Address)
	}()

	wantExtID := "hc-" + extTerm.Address
	deadline = time.Now().Add(8 * time.Second)
	for {
		var sr ptyd.SearchResult
		e.api(http.MethodGet, "/api/terminals/search?ws="+ws.ID+"&q=EXTERNAL_SEARCH_NEEDLE_9876", nil, &sr)
		if len(sr.Terminals) == 1 && sr.Terminals[0].ID == wantExtID && sr.Terminals[0].WS == ws.ID && len(sr.Terminals[0].Matches) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("GET /api/terminals/search did not find external terminal %s: %+v", wantExtID, sr)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

var _ = ptyd.Version
