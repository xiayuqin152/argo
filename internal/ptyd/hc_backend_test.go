package ptyd

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/herdrcore"
)

func TestHCBackendLabelsEnvCrashReadoptionAndHotRestart(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	socket := filepath.Join(dir, "state", SocketName)
	hcSocket := filepath.Join(dir, "state", "hc.sock")
	p := PathsFor(socket)
	work := filepath.Join(dir, "work")
	if err := os.MkdirAll(work, 0700); err != nil {
		t.Fatal(err)
	}

	c1, daemon1 := daemonAt(t, socket,
		"HERDR_PANE_ID=stale-herdr",
		"HC_TERMINAL_ID=stale-hc-term",
		"HC_TERMINAL_SOCKET=/tmp/stale-hc.sock",
	)

	agentMeta := json.RawMessage(`{"run":"run-hc-1","launch":"launch-hc-1","engine":"claude"}`)
	termInfo, err := c1.Create(CreateSpec{
		WS:      "ws-hc",
		CWD:     work,
		Context: "ctx-hc",
		Agent:   agentMeta,
		Command: []string{"/bin/sh"},
	})
	if err != nil {
		t.Fatal(err)
	}

	s1, _, err := c1.Attach(termInfo.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s1.Write([]byte("printf 'HC_ID=%s HC_SOCK=%s HERDR=%s\\n' \"$HC_TERMINAL_ID\" \"$HC_TERMINAL_SOCKET\" \"${HERDR_PANE_ID-unset}\"\n")); err != nil {
		t.Fatal(err)
	}
	out, _ := readUntil(t, s1, "HERDR=unset")
	s1.Close()

	// Verify herdr-core injected fresh HC_TERMINAL_ID & HC_TERMINAL_SOCKET and scrubbed HERDR_*.
	if strings.Contains(out, "stale-hc-term") || strings.Contains(out, "stale-herdr") || !strings.Contains(out, "HC_SOCK="+hcSocket) {
		t.Fatalf("unexpected terminal HC/HERDR env output: %q", out)
	}

	// Verify instance-scoped labels in herdr-core.
	owned := true
	hcClient, err := herdrcore.NewClient(herdrcore.ClientOptions{Socket: hcSocket, Owned: &owned, AutoStart: false})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	listRes, err := hcClient.TerminalList(ctx, herdrcore.ListParams{All: true})
	if err != nil || len(listRes.Terminals) != 1 {
		t.Fatalf("hc TerminalList = %+v, err=%v", listRes, err)
	}
	ht := listRes.Terminals[0]
	wantInst := instanceIDForSocket(socket)
	if ht.Labels["argo.owned"] != "1" || ht.Labels["argo.instance"] != wantInst ||
		ht.Labels["argo.id"] != termInfo.ID || ht.Labels["argo.ws"] != "ws-hc" ||
		ht.Labels["argo.context"] != "ctx-hc" || ht.Labels["argo.run"] != "run-hc-1" ||
		ht.Labels["argo.launch"] != "launch-hc-1" {
		t.Fatalf("unexpected hc terminal labels: %+v (want instance %s)", ht.Labels, wantInst)
	}

	// Wait for manifest persistence before simulating a ptyd crash (SIGKILL ptyd only).
	waitManifest(t, p, "persisted live terminal", func(list []ManifestEntry) bool {
		return len(list) == 1 && list[0].ID == termInfo.ID
	})
	if err := daemon1.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = daemon1.Wait()

	// Start replacement ptyd on the same socket while herdr-core & shell stay alive:
	// the live terminal must be readopted seamlessly, NOT moved to restore!
	c2, daemon2 := daemonAt(t, socket)
	defer func() {
		_ = daemon2.Process.Signal(syscall.SIGTERM)
		_ = daemon2.Wait()
	}()
	list2, err := c2.List()
	if err != nil || len(list2) != 1 || list2[0].ID != termInfo.ID || list2[0].PID != termInfo.PID || !list2[0].Alive {
		t.Fatalf("expected live readopted terminal %s (pid %d), got %+v err=%v", termInfo.ID, termInfo.PID, list2, err)
	}
	if pending, err := Restorable(p); err != nil || len(pending) != 0 {
		t.Fatalf("readopted live terminal must not be offered as dead restore: %+v err=%v", pending, err)
	}

	// Hot-restart herdr-core while attached to c2 and verify stream stays alive without output-end!
	s2, _, err := c2.Attach(termInfo.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	restarted, err := hcClient.HotRestart(ctx, "")
	if err != nil || !restarted {
		t.Fatalf("HotRestart = (%v, %v), want (true, nil)", restarted, err)
	}

	if err := c2.Input(termInfo.ID, []byte("echo AFTER_HOT_RESTART_$((20+22))\n")); err != nil {
		t.Fatalf("Input after hot restart: %v", err)
	}
	_, evs := readUntil(t, s2, "AFTER_HOT_RESTART_42")
	for _, ev := range evs {
		if ev.Type == "exit" || ev.Type == "output-end" || ev.Type == "output-error" {
			t.Fatalf("unexpected stream termination event across hot restart: %+v", ev)
		}
	}
}

func TestSharedHCSocketCloseLeavesForeignTerminalsAndServerRunning(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	hcSock := filepath.Join(dir, "shared-hc.sock")
	t.Cleanup(func() { stopTestHCSocket(hcSock) })

	// Start an isolated hc server pretending to be a shared (!owned) user core.
	ownedStart := true
	bootClient, err := herdrcore.NewClient(herdrcore.ClientOptions{Socket: hcSock, Owned: &ownedStart, AutoStart: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	foreign, err := bootClient.TerminalRun(ctx, herdrcore.RunParams{
		Cwd:      dir,
		Argv:     []string{"/bin/sleep", "60"},
		NoParent: true,
		Labels:   map[string]string{"owner": "persona"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Build a ptyd Server with owned=false pointing at hcSock.
	srv := NewServer()
	hcb := newHCBackend("inst-shared-test")
	hcb.sockPath = hcSock
	hcb.owned = false
	hcb.resolved = true
	srv.backend = hcb

	socket := filepath.Join(dir, "ptyd", SocketName)
	if err := srv.Listen(socket); err != nil {
		t.Fatal(err)
	}
	go srv.Serve()

	cl := &Client{Socket: socket}
	argoTerm, err := cl.Create(CreateSpec{CWD: dir, Command: []string{"/bin/sleep", "60"}})
	if err != nil {
		srv.Close()
		t.Fatal(err)
	}
	_ = argoTerm

	// Close ptyd: argoTerm is killed & removed, while foreign terminal and hc server stay alive!
	srv.Close()

	st, err := bootClient.ServerStatus(ctx)
	if err != nil || st.PID == 0 {
		t.Fatalf("shared herdr-core was stopped by ptyd Close(): st=%+v err=%v", st, err)
	}
	gotForeign, err := bootClient.TerminalGet(ctx, foreign.Address)
	if err != nil || gotForeign.State != "live" {
		t.Fatalf("foreign terminal did not survive ptyd Close(): %+v err=%v", gotForeign, err)
	}
}

func TestHCBackendCloseIdleSocketOwnership(t *testing.T) {
	for _, tt := range []struct {
		name  string
		owned bool
		calls []string
	}{
		{name: "shared HC_SOCKET", calls: []string{"terminal.list"}},
		{name: "isolated ARGO_HC_SOCKET", owned: true, calls: []string{"terminal.list", "terminal.list", "server.stop"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hcSock := filepath.Join(shortTemp(t), "hc.sock")
			t.Setenv("ARGO_HC_SOCKET", "")
			t.Setenv("HC_SOCKET", hcSock)
			if tt.owned {
				t.Setenv("ARGO_HC_SOCKET", hcSock)
			}

			b := newHCBackend("idle-close")
			b.mu.Lock()
			_, _, err := b.resolveSocketLocked()
			b.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}

			var calls []string
			b.close(func(opts herdrcore.ClientOptions) (*herdrcore.Client, error) {
				opts.DialFunc = func(_ context.Context, sock string) (net.Conn, error) {
					if sock != hcSock {
						t.Errorf("dialed %q, want %q", sock, hcSock)
					}
					client, server := net.Pipe()
					go serveIdleHCClose(t, server, func(method string) { calls = append(calls, method) })
					return client, nil
				}
				return herdrcore.NewClient(opts)
			})
			if !slices.Equal(calls, tt.calls) {
				t.Fatalf("idle hc shutdown RPCs = %v, want %v", calls, tt.calls)
			}
		})
	}
}

func serveIdleHCClose(t *testing.T, conn net.Conn, record func(string)) {
	defer conn.Close()
	dec, enc := json.NewDecoder(conn), json.NewEncoder(conn)
	for range 2 { // A plain hc RPC opens one connection and sends hello first.
		var req struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		if err := dec.Decode(&req); err != nil {
			t.Errorf("read hc shutdown RPC: %v", err)
			return
		}
		var result any
		switch req.Method {
		case "hello":
			result = herdrcore.HelloResult{Generation: herdrcore.RequiredGeneration, Version: herdrcore.PinnedVersion}
		case "terminal.list":
			record(req.Method)
			result = herdrcore.ListResult{}
		case "server.stop":
			record(req.Method)
			result = herdrcore.StopResult{}
		default:
			t.Errorf("unexpected hc shutdown RPC %q", req.Method)
			return
		}
		if err := enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}); err != nil {
			t.Errorf("write hc shutdown RPC response: %v", err)
			return
		}
	}
}

func TestUnownedLocalHCTerminalAdoptedSurvivesServerCloseAndKillsOnlyOnExplicitKill(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	hcSock := filepath.Join(dir, "persona-hc.sock")
	t.Cleanup(func() { stopTestHCSocket(hcSock) })

	ownedStart := true
	hcClient, err := herdrcore.NewClient(herdrcore.ClientOptions{Socket: hcSock, Owned: &ownedStart, AutoStart: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Start an unowned terminal (as Persona iOS / Herdr App does without argo.owned="1").
	personaTerm, err := hcClient.TerminalRun(ctx, herdrcore.RunParams{
		Cwd:      dir,
		Argv:     []string{"/bin/sh"},
		NoParent: true,
		Labels:   map[string]string{"herdr.space": "sp-persona", "herdr.tab": "tb-persona"},
	})
	if err != nil {
		t.Fatal(err)
	}

	srv1 := NewServer()
	hcb1 := newHCBackend("inst-adopt-1")
	hcb1.sockPath = hcSock
	hcb1.owned = false
	hcb1.resolved = true
	srv1.backend = hcb1

	sock1 := filepath.Join(dir, "ptyd1", SocketName)
	p1 := PathsFor(sock1)
	if err := srv1.Listen(sock1); err != nil {
		t.Fatal(err)
	}
	go srv1.Serve()

	cl1 := &Client{Socket: sock1}
	list, err := cl1.List()
	if err != nil {
		srv1.Close()
		t.Fatal(err)
	}
	wantID := "hc-" + personaTerm.Address
	if len(list) != 1 || list[0].ID != wantID || !list[0].External || list[0].HCAddr != personaTerm.Address || !list[0].Alive {
		srv1.Close()
		t.Fatalf("expected adopted external terminal %s, got %+v", wantID, list)
	}

	// Verify live stream & bidirectional IO on the adopted external terminal.
	stream, _, err := cl1.Attach(wantID)
	if err != nil {
		srv1.Close()
		t.Fatal(err)
	}
	if err := stream.Write([]byte("echo ADOPTED_OK_$((19+23))\n")); err != nil {
		stream.Close()
		srv1.Close()
		t.Fatal(err)
	}
	readUntil(t, stream, "ADOPTED_OK_42")
	stream.Close()

	// External terminals must not be persisted to ptyd-v1-terminals.json.
	if entries, ok := srv1.liveEntries(); !ok || len(entries) != 0 {
		srv1.Close()
		t.Fatalf("external terminal leaked into liveEntries: %+v (ok=%v)", entries, ok)
	}
	_ = p1

	// Closing ptyd must detach cleanly WITHOUT killing the Persona-started terminal!
	srv1.Close()

	afterClose, err := hcClient.TerminalGet(ctx, personaTerm.Address)
	if err != nil || afterClose.State != "live" {
		t.Fatalf("external terminal did not survive ptyd Server.Close(): %+v err=%v", afterClose, err)
	}

	// A second ptyd re-adopts it, and an EXPLICIT Kill(wantID) ends and removes it.
	srv2 := NewServer()
	hcb2 := newHCBackend("inst-adopt-2")
	hcb2.sockPath = hcSock
	hcb2.owned = false
	hcb2.resolved = true
	srv2.backend = hcb2

	sock2 := filepath.Join(dir, "ptyd2", SocketName)
	if err := srv2.Listen(sock2); err != nil {
		t.Fatal(err)
	}
	go srv2.Serve()
	defer srv2.Close()

	cl2 := &Client{Socket: sock2}
	if err := cl2.Kill(wantID); err != nil {
		t.Fatalf("explicit Kill(%s): %v", wantID, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, gerr := hcClient.TerminalGet(ctx, personaTerm.Address)
		if herdrcore.IsKind(gerr, "not_found") {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("explicit Kill(%s) did not remove terminal %s from herdr-core", wantID, personaTerm.Address)
}

func TestHCBackendCloseDetachBidirectionalRenameAndClosedTabGC(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	socket := filepath.Join(dir, "state", SocketName)
	hcSocket := filepath.Join(dir, "state", "hc.sock")
	p := PathsFor(socket)
	work := filepath.Join(dir, "work")
	if err := os.MkdirAll(work, 0700); err != nil {
		t.Fatal(err)
	}

	c1, daemon1 := daemonAt(t, socket)
	termInfo, err := c1.Create(CreateSpec{
		WS:      "ws-sync",
		WSName:  "Alpha Space",
		CWD:     work,
		Title:   "Initial Tab",
		Command: []string{"/bin/sh"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if termInfo.HCAddr == "" {
		t.Fatalf("expected Info.HCAddr populated on hcSession terminal, got %+v", termInfo)
	}

	owned := true
	hcClient, err := herdrcore.NewClient(herdrcore.ClientOptions{Socket: hcSocket, Owned: &owned, AutoStart: false})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Wait for Null-Doc Init placement into herdr-app.
	deadline := time.Now().Add(5 * time.Second)
	for {
		doc, gerr := hcClient.DocGet(ctx, herdrcore.HerdrAppDocName)
		if gerr == nil && doc != nil {
			titles := herdrcore.ExtractHerdrAppTabTitles(doc.Value)
			if titles[termInfo.HCAddr] == "Initial Tab" {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("herdr-app did not initialize from null doc for %s", termInfo.HCAddr)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// DetachShutdown must flush manifest + stop daemon1 without killing the live terminal!
	if err := c1.DetachShutdown(); err != nil {
		t.Fatalf("DetachShutdown: %v", err)
	}
	_ = daemon1.Wait()

	// Verify manifest was flushed with WSName before daemon1 exited.
	mf, err := readManifest(p.Manifest)
	if err != nil || len(mf.Terminals) != 1 || mf.Terminals[0].WSName != "Alpha Space" {
		t.Fatalf("manifest after DetachShutdown = %+v (err=%v), want WSName='Alpha Space'", mf, err)
	}

	// Start daemon2 on the same socket: must readopt live terminal with HCAddr & WSName preserved!
	c2, daemon2 := daemonAt(t, socket)
	defer func() {
		_ = daemon2.Process.Signal(syscall.SIGTERM)
		_ = daemon2.Wait()
	}()
	list2, err := c2.List()
	if err != nil || len(list2) != 1 || list2[0].ID != termInfo.ID || list2[0].PID != termInfo.PID || list2[0].HCAddr != termInfo.HCAddr {
		t.Fatalf("readopted terminal mismatch: got %+v err=%v", list2, err)
	}

	// Argo -> herdr-app workspace rename sync.
	if err := c2.SyncWorkspaceName("ws-sync", "Beta Space", []string{work}); err != nil {
		t.Fatalf("SyncWorkspaceName: %v", err)
	}
	gotHC, err := hcClient.TerminalGet(ctx, termInfo.HCAddr)
	if err != nil || gotHC.Labels[herdrcore.LabelWhere] != "Beta Space / Initial Tab" {
		t.Fatalf("after SyncWorkspaceName, hc labels = %+v err=%v", gotHC, err)
	}

	// Subscribe to ptyd events before simulating a Persona iOS / Herdr App tab rename.
	subCtx, subCancel := context.WithCancel(ctx)
	defer subCancel()
	evCh, err := c2.Subscribe(subCtx)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	// Wait briefly for hcBackend's doc watcher to attach before mutating herdr-app.
	time.Sleep(150 * time.Millisecond)
	if err := herdrcore.SyncHerdrAppTitle(ctx, hcClient, termInfo.HCAddr, "Beta Space", "From Persona"); err != nil {
		t.Fatalf("external SyncHerdrAppTitle: %v", err)
	}
	docAfterExt, err := hcClient.DocGet(ctx, herdrcore.HerdrAppDocName)
	if err != nil {
		t.Fatal(err)
	}
	verAfterExt := docAfterExt.Version

	// Expect Event{Type:"title", ID:termInfo.ID, Title:"From Persona", Source:"herdr-app"}.
	var gotEv Event
	evDeadline := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-evCh:
			if !ok {
				t.Fatal("ptyd event stream closed unexpectedly")
			}
			if ev.Type == "title" && ev.ID == termInfo.ID && ev.Source == herdrcore.HerdrAppDocName {
				gotEv = ev
			}
		case <-evDeadline:
			t.Fatalf("timed out waiting for herdr-app title event on %s", termInfo.ID)
		}
		if gotEv.Title == "From Persona" {
			break
		}
	}

	// Verify ptyd updated t.meta.Title AND did NOT echo back to DocSet (zero ping-pong)!
	time.Sleep(150 * time.Millisecond)
	gotInfo, err := c2.Get(termInfo.ID)
	if err != nil || gotInfo.Title != "From Persona" || !gotInfo.Pinned {
		t.Fatalf("ptyd Info after herdr-app rename = %+v err=%v", gotInfo, err)
	}
	docCheck, err := hcClient.DocGet(ctx, herdrcore.HerdrAppDocName)
	if err != nil || docCheck.Version != verAfterExt {
		t.Fatalf("herdr-app doc version changed after rename sync (ping-pong!): before=%d after=%d", verAfterExt, docCheck.Version)
	}

	// Explicit kill triggers Closed-Tab GC and removes the tab and space from herdr-app!
	if err := c2.Kill(termInfo.ID); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	gcDeadline := time.Now().Add(5 * time.Second)
	for {
		doc, gerr := hcClient.DocGet(ctx, herdrcore.HerdrAppDocName)
		if gerr == nil && doc != nil {
			titles := herdrcore.ExtractHerdrAppTabTitles(doc.Value)
			if len(titles) == 0 {
				break
			}
		}
		if time.Now().After(gcDeadline) {
			t.Fatalf("Closed-Tab GC did not prune %s from herdr-app", termInfo.HCAddr)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestHCBackendStartupSweepPrunesDeadTabsWithoutManifest(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	hcSock := filepath.Join(dir, "sweep-hc.sock")
	t.Cleanup(func() { stopTestHCSocket(hcSock) })

	ownedStart := true
	hcClient, err := herdrcore.NewClient(herdrcore.ClientOptions{Socket: hcSock, Owned: &ownedStart, AutoStart: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Seed herdr-app with one dead local tab and one remote tab; NO ptyd manifest exists.
	seedDoc := map[string]any{
		"spaces": []any{
			map[string]any{
				"id":     "sp-stale",
				"name":   "Stale",
				"folder": dir,
				"tabs": []any{
					map[string]any{
						"id":   "tb-dead",
						"name": "Dead",
						"root": map[string]any{
							"id":   "tb-dead",
							"type": "row",
							"children": []any{
								map[string]any{"id": "p-dead", "type": "block", "content": map[string]any{"terminal": "t9999"}},
							},
						},
					},
					map[string]any{
						"id":   "tb-remote",
						"name": "Remote",
						"root": map[string]any{
							"id":   "tb-remote",
							"type": "row",
							"children": []any{
								map[string]any{"id": "p-rem", "type": "block", "content": map[string]any{"terminal": "mac/t1"}},
							},
						},
					},
				},
			},
		},
	}
	if _, err := hcClient.DocSet(ctx, herdrcore.HerdrAppDocName, seedDoc, 0); err != nil {
		t.Fatal(err)
	}

	srv := NewServer()
	hcb := newHCBackend("inst-sweep")
	hcb.sockPath = hcSock
	hcb.owned = false
	hcb.resolved = true
	srv.backend = hcb

	sock := filepath.Join(dir, "ptyd-sweep", SocketName)
	if err := srv.Listen(sock); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	doc, err := hcClient.DocGet(ctx, herdrcore.HerdrAppDocName)
	if err != nil {
		t.Fatal(err)
	}
	titles := herdrcore.ExtractHerdrAppTabTitles(doc.Value)
	if _, hasDead := titles["t9999"]; hasDead {
		t.Fatalf("startup sweep did not prune dead tab t9999: %+v", titles)
	}
	if titles["mac/t1"] != "Remote" {
		t.Fatalf("startup sweep unexpectedly pruned remote tab mac/t1: %+v", titles)
	}
}
