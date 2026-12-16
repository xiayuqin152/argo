package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/herdrcore"
	"loom/internal/procid"
	"loom/internal/testisolate"
)

func TestDoctorHerdrCoreReadOnlyAndHCCommands(t *testing.T) {
	e := newE2E(t)
	t.Parallel()

	// 1. Before any terminal or daemon starts: both `argo doctor --json` and
	// `argo hc status --json` must be strictly read-only and NEVER auto-start hc!
	hcOut, err := e.loomd("hc", "status", "--json")
	if err != nil {
		t.Fatalf("hc status --json (stopped): %v %s", err, hcOut)
	}
	var stBefore hcStatusView
	if err := json.Unmarshal([]byte(hcOut), &stBefore); err != nil {
		t.Fatalf("decode hc status: %v (%s)", err, hcOut)
	}
	if stBefore.Running || stBefore.Socket != e.hcSocket() || !stBefore.Owned {
		t.Fatalf("expected stopped owned hc status, got %+v", stBefore)
	}
	if _, err := os.Lstat(e.hcSocket()); !os.IsNotExist(err) {
		t.Fatalf("read-only hc status auto-started socket %s!", e.hcSocket())
	}

	docOut, _ := e.loomd("doctor", "--json")
	docLine := strings.SplitN(strings.TrimSpace(docOut), "\n", 2)[0]
	var docBefore diagnosticReport
	if err := json.Unmarshal([]byte(docLine), &docBefore); err != nil {
		t.Fatalf("decode doctor --json: %v (%s)", err, docOut)
	}
	hcCheckBefore := doctorFindCheck(docBefore, "herdrcore")
	if hcCheckBefore.ID != "herdrcore" || hcCheckBefore.Status != "unknown" {
		t.Fatalf("expected unknown (stopped) herdrcore check before start, got %+v", hcCheckBefore)
	}
	if _, err := os.Lstat(e.hcSocket()); !os.IsNotExist(err) {
		t.Fatalf("read-only doctor auto-started socket %s!", e.hcSocket())
	}

	// 2. Start serve + a live shell terminal, then test doctor, hc status, hc update, hc restart!
	e.startDaemon()
	tok, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(tok)

	proj := filepath.Join(e.base, "home", "proj")
	if err := os.MkdirAll(proj, 0755); err != nil {
		t.Fatal(err)
	}
	var ws struct{ ID string }
	if c := e.project("hc-cli", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("project: %d", c)
	}
	var sh term
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws.ID, "cwd": proj, "command": []string{"/bin/sh"}}, &sh); c != http.StatusOK {
		t.Fatalf("create terminal: %d", c)
	}

	conn := e.attach(sh.ID)
	defer conn.CloseNow()
	if err := conn.Write(context.Background(), websocket.MessageBinary, []byte("echo SHELL_BEFORE=$$\n")); err != nil {
		t.Fatal(err)
	}
	screen1 := screenUntil(t, conn, "SHELL_BEFORE=")
	_ = screen1
	leadersBefore := e.terminalLeaderPIDs()
	if len(leadersBefore) != 1 {
		t.Fatalf("expected 1 terminal leader PID, got %v", leadersBefore)
	}
	shellPID := leadersBefore[0]

	hcOut2, err := e.loomd("hc", "status", "--json")
	if err != nil {
		t.Fatalf("hc status --json (running): %v %s", err, hcOut2)
	}
	var stLive hcStatusView
	if err := json.Unmarshal([]byte(hcOut2), &stLive); err != nil || !stLive.Running || stLive.PID == 0 || stLive.Live < 1 {
		t.Fatalf("expected running hc status, got %+v (err=%v)", stLive, err)
	}

	docOut2, _ := e.loomd("doctor", "--json")
	docLine2 := strings.SplitN(strings.TrimSpace(docOut2), "\n", 2)[0]
	var docLive diagnosticReport
	if err := json.Unmarshal([]byte(docLine2), &docLive); err != nil {
		t.Fatalf("decode live doctor: %v (%s)", err, docOut2)
	}
	hcCheckLive := doctorFindCheck(docLive, "herdrcore")
	if hcCheckLive.Status != "ok" || !strings.Contains(hcCheckLive.Detail, "运行中") {
		t.Fatalf("expected ok running herdrcore check, got %+v", hcCheckLive)
	}

	// 3. `argo hc update --from <seed> --force --json` hot-restarts herdr-core without dropping sh!
	seed := testisolate.HerdrCorePath()
	if seed == "" {
		t.Fatal("missing testisolate.HerdrCorePath()")
	}
	updOut, err := e.loomd("hc", "update", "--from", seed, "--force", "--json")
	if err != nil {
		t.Fatalf("hc update --from: %v %s", err, updOut)
	}
	var updRes herdrcore.UpdateResult
	if err := json.Unmarshal([]byte(updOut), &updRes); err != nil || !updRes.Restarted {
		t.Fatalf("unexpected UpdateResult: %+v (raw: %s, err=%v)", updRes, updOut, err)
	}

	// 4. `argo hc restart --json` performs another planned zero-drop hot restart!
	rstOut, err := e.loomd("hc", "restart", "--json")
	if err != nil {
		t.Fatalf("hc restart --json: %v %s", err, rstOut)
	}
	var rstRes hcRestartView
	if err := json.Unmarshal([]byte(rstOut), &rstRes); err != nil || !rstRes.Restarted || rstRes.PID == 0 {
		t.Fatalf("unexpected hcRestartView: %+v (raw: %s, err=%v)", rstRes, rstOut, err)
	}

	// Verify the live shell survived both hot restarts with the exact same PID and working IO!
	if err := conn.Write(context.Background(), websocket.MessageBinary, []byte("echo AFTER_HC_CLI_RESTARTS_$((30+12))\n")); err != nil {
		t.Fatal(err)
	}
	screenUntil(t, conn, "AFTER_HC_CLI_RESTARTS_42")
	leadersAfter := e.terminalLeaderPIDs()
	if len(leadersAfter) != 1 || leadersAfter[0] != shellPID {
		t.Fatalf("shell PID changed across hc update/restart: before=%d after=%v", shellPID, leadersAfter)
	}
}

// These fixtures start one wrapper per fresh run.
func (e *e2e) foregroundClaim(run string) int {
	e.t.Helper()
	dirs, err := filepath.Glob(filepath.Join(e.state, "loom", "sessions", run, fgDirPrefix+"*"))
	if err != nil || len(dirs) != 1 {
		e.t.Fatalf("foreground directory for %s: %v, %v", run, dirs, err)
	}
	return readClaimedFGPGID(dirs[0])
}

func TestPTYDAgentForegroundPromotionThroughWrappers(t *testing.T) {
	e := newE2E(t)
	write := func(path, content string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}

	// Copy native /bin/cat so the real target processes have native ELF/Mach-O comm
	// names "claude" and "codex" in the kernel process table!
	catBytes, err := os.ReadFile("/bin/cat")
	if err != nil {
		t.Fatal(err)
	}
	realBinDir := filepath.Join(e.base, "real-clis")
	if err := os.MkdirAll(realBinDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realBinDir, "claude"), catBytes, 0755); err != nil {
		t.Fatal(err)
	}

	// Set up realistic @openai/codex npm layout:
	//   <e.base>/bin/fakecodex -> bash wrapper -> codex-real -> ../npm/@openai/codex/bin/codex.js (#!/usr/bin/env node)
	//   -> ../npm/@openai/codex/node_modules/@openai/codex-<plat>/vendor/<triple>/bin/codex (native binary!)
	platPkg, triple := codexPlatformPackageAndTriple(runtime.GOOS, runtime.GOARCH)
	if platPkg == "" || triple == "" {
		t.Skipf("unsupported arch for codex vendor layout test: %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	codexPkgDir := filepath.Join(e.base, "npm", "@openai", "codex")
	codexJs := filepath.Join(codexPkgDir, "bin", "codex.js")
	vendorCodex := filepath.Join(codexPkgDir, "node_modules", filepath.FromSlash(platPkg), "vendor", triple, "bin", "codex")
	write(codexJs, "#!/usr/bin/env node\nconsole.error('should have execed vendor codex directly'); process.exit(91);\n", 0755)
	if err := os.MkdirAll(filepath.Dir(vendorCodex), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vendorCodex, catBytes, 0755); err != nil {
		t.Fatal(err)
	}
	codexReal := filepath.Join(e.base, "bin", "codex-real")
	if err := os.Symlink(codexJs, codexReal); err != nil {
		t.Fatal(err)
	}
	// Non-exec bash wrapper around claude (also runs a background nested `claude` call after 0.1s!).
	write(filepath.Join(e.base, "bin", "claude-wrapper"), `#!/bin/sh
trap 'rm -f "$TMP_SETTINGS"' EXIT INT TERM
echo "CLAUDE_WRAP_READY hc=$HC_TERMINAL_ID"
(sleep 0.15; claude </dev/null >/dev/null 2>&1 || true) &
claude
`, 0755)
	// Bash wrapper around codex-real (like ~/.local/bin/codex).
	write(filepath.Join(e.base, "bin", "codex-wrap"), "#!/bin/sh\necho CODEX_WRAP_READY\nexec "+shellQuoteSingle(codexReal)+"\n", 0755)

	write(filepath.Join(e.base, "config", "loom", "config.json"),
		`{"gateway":{"listen":"127.0.0.1:0"},"profiles":[{"name":"ClaudeWrap","engine":"claude","command":"claude-wrapper"},{"name":"CodexWrap","engine":"codex","command":"codex-wrap"}]}`, 0600)

	// Add realBinDir after e.base/bin on PATH so fg-bin -> realBinDir/claude resolves cleanly.
	for i, kv := range e.env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			e.env[i] = "PATH=" + v + ":" + realBinDir
		}
	}
	write(filepath.Join(e.base, "home", ".profile"),
		"export PATH="+shellQuote(filepath.Join(e.base, "bin"))+":"+shellQuote(realBinDir)+":\"$PATH\"\n", 0600)

	t.Parallel()
	e.startDaemon()
	tok, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(tok)

	proj := filepath.Join(e.base, "home", "proj")
	if err := os.MkdirAll(proj, 0755); err != nil {
		t.Fatal(err)
	}
	var ws struct{ ID string }
	if c := e.project("fg-e2e", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}

	// Launch both wrapped Claude and wrapped Codex!
	var ccTerm, cxTerm term
	if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": proj, "profile": "ClaudeWrap"}, &ccTerm); c != http.StatusOK || ccTerm.Agent == nil {
		t.Fatalf("launch ClaudeWrap: %d %+v", c, ccTerm)
	}
	if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": proj, "profile": "CodexWrap"}, &cxTerm); c != http.StatusOK || cxTerm.Agent == nil {
		t.Fatalf("launch CodexWrap: %d %+v", c, cxTerm)
	}

	ccConn := e.attach(ccTerm.ID)
	defer ccConn.CloseNow()
	screenUntil(t, ccConn, "CLAUDE_WRAP_READY hc=t")

	cxConn := e.attach(cxTerm.ID)
	defer cxConn.CloseNow()
	screenUntil(t, cxConn, "CODEX_WRAP_READY")

	owned := true
	hcClient, err := herdrcore.NewClient(herdrcore.ClientOptions{Socket: e.hcSocket(), Owned: &owned, AutoStart: false})
	if err != nil {
		t.Fatal(err)
	}

	waitForegroundName := func(terminal term, wantName string) herdrcore.Terminal {
		t.Helper()
		argoTermID := terminal.ID
		deadline := time.Now().Add(8 * time.Second)
		var last herdrcore.Terminal
		for time.Now().Before(deadline) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			res, err := hcClient.TerminalList(ctx, herdrcore.ListParams{
				All:    false,
				Labels: map[string]string{"argo.id": argoTermID},
			})
			cancel()
			if err == nil && res != nil && len(res.Terminals) == 1 {
				last = res.Terminals[0]
				if last.Foreground != nil && last.Foreground.Name == wantName {
					return last
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		claimedPID := e.foregroundClaim(terminal.Agent.Run)
		claimedStat, claimedOK := procid.Stat(claimedPID)
		var fgStat procid.Info
		if last.Foreground != nil {
			fgStat, _ = procid.Stat(last.Foreground.PID)
		}
		t.Fatalf("terminal %s Foreground did not become %q (claimed=%d ok=%v stat=%+v | fgStat=%+v | lastFg=%+v)",
			argoTermID, wantName, claimedPID, claimedOK, claimedStat, fgStat, last.Foreground)
		return herdrcore.Terminal{}
	}

	// Wait past the 0.15s nested `claude` subcall too, proving fg.claimed kept the main claude foreground!
	time.Sleep(300 * time.Millisecond)
	ccHC := waitForegroundName(ccTerm, "claude")
	cxHC := waitForegroundName(cxTerm, "codex")

	if ccHC.Labels["argo.run"] != ccTerm.Agent.Run {
		t.Fatalf("expected argo.run=%s on live claude hc terminal, got %+v", ccTerm.Agent.Run, ccHC.Labels)
	}
	if cxHC.Foreground.PID == *cxHC.PID {
		t.Fatalf("expected promoted vendor codex PID != _agent PID (%d)", *cxHC.PID)
	}

	// The fallback shell's environment must stay off disk even while the CLI runs.
	for _, run := range []string{ccTerm.Agent.Run, cxTerm.Agent.Run} {
		dir := filepath.Join(e.base, "state", "loom", "sessions", run)
		if _, err := os.Stat(filepath.Join(dir, "runtime.json")); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(filepath.Join(dir, "shell-handoff.json")); !os.IsNotExist(err) {
			t.Fatalf("run %s: expected no shell-handoff.json during launch, got %v", run, err)
		}
	}

	// Send Ctrl-D (EOF, 0x04) to `cat` ("claude") so it exits 0 cleanly and hands off to login shell!
	if err := ccConn.Write(context.Background(), websocket.MessageBinary, []byte{0x04}); err != nil {
		t.Fatal(err)
	}
	screenUntil(t, ccConn, "Agent 已退出（代码 0）。已在此终端返回 shell")

	// Verify argo.run and argo.launch were cleared on herdr-core after CLI exit!
	deadline := time.Now().Add(5 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		got, err := hcClient.TerminalGet(ctx, ccHC.Address)
		cancel()
		if err == nil && got != nil && got.Labels["argo.run"] == "" && got.Labels["argo.launch"] == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected argo.run/argo.launch labels cleared on hc terminal %s, got %+v (err=%v)",
				ccHC.Address, got, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = strconv.Itoa
}

func TestPTYDAgentForegroundPromotionAgyAndTraex(t *testing.T) {
	e := newE2E(t)
	write := func(path, content string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}

	catBytes, err := os.ReadFile("/bin/cat")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Direct native agy binary in a dedicated dir.
	directAgyDir := filepath.Join(e.base, "direct-agy")
	if err := os.MkdirAll(directAgyDir, 0755); err != nil {
		t.Fatal(err)
	}
	directAgyBin := filepath.Join(directAgyDir, "agy")
	if err := os.WriteFile(directAgyBin, catBytes, 0755); err != nil {
		t.Fatal(err)
	}

	// 2. Non-exec agy bash wrapper invoking ${AGY_REAL_BIN:-$HOME/.local/bin/agy-real}.
	homeLocalBin := filepath.Join(e.base, "home", ".local", "bin")
	if err := os.MkdirAll(homeLocalBin, 0755); err != nil {
		t.Fatal(err)
	}
	agyRealBin := filepath.Join(homeLocalBin, "agy-real")
	if err := os.WriteFile(agyRealBin, catBytes, 0755); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(e.base, "bin", "agy"), `#!/bin/sh
echo "AGY_WRAP_PID=$$"
REAL="${AGY_REAL_BIN:-$HOME/.local/bin/agy-real}"
"$REAL" "$@"
`, 0755)

	// 3. Non-exec traex bash wrapper invoking real traex on PATH.
	realTraexDir := filepath.Join(e.base, "real-traex")
	if err := os.MkdirAll(realTraexDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realTraexDir, "traex"), catBytes, 0755); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(e.base, "bin", "traex-wrap"), `#!/bin/sh
echo "TRAEX_WRAP_PID=$$"
traex "$@"
`, 0755)

	cfg := map[string]any{
		"gateway": map[string]any{"listen": "127.0.0.1:0"},
		"profiles": []map[string]any{
			{"name": "AgyDirect", "engine": "other", "command": directAgyBin},
			{"name": "AgyWrap", "engine": "other", "command": "agy"},
			{"name": "TraexWrap", "engine": "other", "command": "traex-wrap"},
		},
	}
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(e.base, "config", "loom", "config.json"), string(cfgBytes), 0600)

	for i, kv := range e.env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			e.env[i] = "PATH=" + v + ":" + realTraexDir
		}
	}
	write(filepath.Join(e.base, "home", ".profile"),
		"export PATH="+shellQuote(filepath.Join(e.base, "bin"))+":"+shellQuote(realTraexDir)+":\"$PATH\"\n", 0600)

	t.Parallel()
	e.startDaemon()
	tok, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(tok)

	proj := filepath.Join(e.base, "home", "proj")
	if err := os.MkdirAll(proj, 0755); err != nil {
		t.Fatal(err)
	}
	var ws struct{ ID string }
	if c := e.project("fg-agy-traex", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}

	var agyDirectTerm, agyWrapTerm, traexTerm term
	if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": proj, "profile": "AgyDirect"}, &agyDirectTerm); c != http.StatusOK || agyDirectTerm.Agent == nil {
		t.Fatalf("launch AgyDirect: %d %+v", c, agyDirectTerm)
	}
	if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": proj, "profile": "AgyWrap"}, &agyWrapTerm); c != http.StatusOK || agyWrapTerm.Agent == nil {
		t.Fatalf("launch AgyWrap: %d %+v", c, agyWrapTerm)
	}
	if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": proj, "profile": "TraexWrap"}, &traexTerm); c != http.StatusOK || traexTerm.Agent == nil {
		t.Fatalf("launch TraexWrap: %d %+v", c, traexTerm)
	}

	agyWrapConn := e.attach(agyWrapTerm.ID)
	defer agyWrapConn.CloseNow()
	agyWrapScreen := screenUntil(t, agyWrapConn, "AGY_WRAP_PID=")

	traexConn := e.attach(traexTerm.ID)
	defer traexConn.CloseNow()
	traexScreen := screenUntil(t, traexConn, "TRAEX_WRAP_PID=")

	extractPID := func(screen, prefix string) int {
		t.Helper()
		idx := strings.Index(screen, prefix)
		if idx < 0 {
			t.Fatalf("missing %s in %q", prefix, screen)
		}
		rest := screen[idx+len(prefix):]
		var digits strings.Builder
		for _, r := range rest {
			if r >= '0' && r <= '9' {
				digits.WriteRune(r)
			} else {
				break
			}
		}
		pid, err := strconv.Atoi(digits.String())
		if err != nil || pid <= 0 {
			t.Fatalf("parse %s pid from %q: %v", prefix, rest, err)
		}
		return pid
	}
	agyWrapPID := extractPID(agyWrapScreen, "AGY_WRAP_PID=")
	traexWrapPID := extractPID(traexScreen, "TRAEX_WRAP_PID=")

	owned := true
	hcClient, err := herdrcore.NewClient(herdrcore.ClientOptions{Socket: e.hcSocket(), Owned: &owned, AutoStart: false})
	if err != nil {
		t.Fatal(err)
	}

	waitFG := func(argoTermID string, check func(herdrcore.Terminal) bool, desc string) herdrcore.Terminal {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		var last herdrcore.Terminal
		for time.Now().Before(deadline) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			res, err := hcClient.TerminalList(ctx, herdrcore.ListParams{
				All:    false,
				Labels: map[string]string{"argo.id": argoTermID},
			})
			cancel()
			if err == nil && res != nil && len(res.Terminals) == 1 {
				last = res.Terminals[0]
				if check(last) {
					return last
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("terminal %s Foreground did not satisfy %s (last=%+v fg=%+v)", argoTermID, desc, last, last.Foreground)
		return herdrcore.Terminal{}
	}

	// Verify direct agy: Foreground.Argv[0] ends in /agy (or "agy"), Foreground.PID == real agy PID != _agent PID!
	directHC := waitFG(agyDirectTerm.ID, func(ht herdrcore.Terminal) bool {
		return ht.Foreground != nil && len(ht.Foreground.Argv) > 0 && filepath.Base(ht.Foreground.Argv[0]) == "agy"
	}, "direct agy foreground")
	if directHC.PID != nil && directHC.Foreground.PID == *directHC.PID {
		t.Fatalf("direct agy Foreground.PID (%d) must not equal _agent PID", directHC.Foreground.PID)
	}
	directClaimed := e.foregroundClaim(agyDirectTerm.Agent.Run)
	if directClaimed != directHC.Foreground.PID {
		t.Fatalf("direct agy fg.claimed=%d, want Foreground.PID=%d", directClaimed, directHC.Foreground.PID)
	}

	// Verify AGY_REAL_BIN non-exec bash wrapper: Foreground.Argv[0] == "agy" and Foreground.PID == realPID!
	wrapHC := waitFG(agyWrapTerm.ID, func(ht herdrcore.Terminal) bool {
		return ht.Foreground != nil &&
			len(ht.Foreground.Argv) > 0 &&
			ht.Foreground.Argv[0] == "agy" &&
			ht.Foreground.PID != agyWrapPID &&
			(ht.PID == nil || ht.Foreground.PID != *ht.PID)
	}, "AGY_REAL_BIN wrapper foreground argv[0]==agy & realPID")
	wrapClaimed := e.foregroundClaim(agyWrapTerm.Agent.Run)
	if wrapClaimed != wrapHC.Foreground.PID {
		t.Fatalf("wrapped agy fg.claimed=%d, want real Foreground.PID=%d", wrapClaimed, wrapHC.Foreground.PID)
	}

	// Verify traex non-exec bash wrapper: Foreground.Name == "traex" & realPID != wrapPID!
	traexHC := waitFG(traexTerm.ID, func(ht herdrcore.Terminal) bool {
		return ht.Foreground != nil &&
			ht.Foreground.Name == "traex" &&
			len(ht.Foreground.Argv) > 0 &&
			ht.Foreground.Argv[0] == "traex" &&
			ht.Foreground.PID != traexWrapPID &&
			(ht.PID == nil || ht.Foreground.PID != *ht.PID)
	}, "traex wrapper foreground")
	traexClaimed := e.foregroundClaim(traexTerm.Agent.Run)
	if traexClaimed != traexHC.Foreground.PID {
		t.Fatalf("wrapped traex fg.claimed=%d, want real Foreground.PID=%d", traexClaimed, traexHC.Foreground.PID)
	}
}
