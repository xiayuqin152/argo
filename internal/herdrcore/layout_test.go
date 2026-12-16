package herdrcore

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
)

type mockLayoutStore struct {
	mu          sync.Mutex
	raw         json.RawMessage
	version     uint64
	setCalls    int
	conflicts   int // number of artificial conflicts to inject before accepting DocSet
	labelsByTrm map[string]map[string]string
	terminals   []Terminal
	callOrder   []string
}

func (m *mockLayoutStore) DocGet(_ context.Context, name string) (*DocGetResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.callOrder = append(m.callOrder, "doc.get")
	if name != HerdrAppDocName {
		return &DocGetResult{}, nil
	}
	var cp json.RawMessage
	if m.raw != nil {
		cp = append(json.RawMessage(nil), m.raw...)
	}
	return &DocGetResult{Value: cp, Version: m.version}, nil
}

func (m *mockLayoutStore) TerminalList(_ context.Context, params ListParams) (*ListResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if params.All {
		m.callOrder = append(m.callOrder, "terminal.list:all")
	} else {
		m.callOrder = append(m.callOrder, "terminal.list")
	}
	cp := append([]Terminal(nil), m.terminals...)
	return &ListResult{Terminals: cp}, nil
}

func (m *mockLayoutStore) DocSet(_ context.Context, name string, value any, version uint64) (*DocSetResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.callOrder = append(m.callOrder, "doc.set")
	m.setCalls++
	if m.conflicts > 0 {
		m.conflicts--
		// Simulate Herdr App concurrently adding a tab and bumping version!
		var doc map[string]any
		dec := json.NewDecoder(bytes.NewReader(m.raw))
		dec.UseNumber()
		_ = dec.Decode(&doc)
		spaces := doc["spaces"].([]any)
		sp0 := spaces[0].(map[string]any)
		sp0["tabs"] = append(sp0["tabs"].([]any), map[string]any{
			"id":   "tbconcurrent" + strings.Repeat("0", 20),
			"name": "Concurrent",
			"root": map[string]any{"id": "r1", "type": "row", "children": []any{}},
		})
		m.raw, _ = json.Marshal(doc)
		m.version++
		return nil, &Error{Code: -32000, Message: "conflict", Kind: "conflict"}
	}
	if version != m.version {
		return nil, &Error{Code: -32000, Message: "conflict", Kind: "conflict"}
	}
	b, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	m.raw = b
	m.version++
	return &DocSetResult{Version: m.version}, nil
}

func (m *mockLayoutStore) TerminalLabel(_ context.Context, terminal string, labels map[string]string) (*Terminal, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.labelsByTrm == nil {
		m.labelsByTrm = map[string]map[string]string{}
	}
	if m.labelsByTrm[terminal] == nil {
		m.labelsByTrm[terminal] = map[string]string{}
	}
	for k, v := range labels {
		m.labelsByTrm[terminal][k] = v
	}
	return &Terminal{Address: terminal, Labels: m.labelsByTrm[terminal]}, nil
}

// Interleave a second client between the first client's reads and writes.
type layoutClientWithPeer struct {
	*mockLayoutStore
	beforeSet, beforeLabel func()
}

func (c *layoutClientWithPeer) DocSet(ctx context.Context, name string, value any, version uint64) (*DocSetResult, error) {
	if f := c.beforeSet; f != nil {
		c.beforeSet = nil
		f()
	}
	return c.mockLayoutStore.DocSet(ctx, name, value, version)
}

func (c *layoutClientWithPeer) TerminalLabel(ctx context.Context, addr string, labels map[string]string) (*Terminal, error) {
	if f := c.beforeLabel; f != nil {
		c.beforeLabel = nil
		f()
	}
	return c.mockLayoutStore.TerminalLabel(ctx, addr, labels)
}

func TestHerdrAppInitialSeen(t *testing.T) {
	p := RunParams{Labels: map[string]string{"argo.owned": "1"}}
	if got := p.withInitialSeen().Labels; got[LabelHerdrSeen] != "0" || got["argo.owned"] != "1" || len(p.Labels) != 1 {
		t.Fatalf("initial labels = %v, caller labels = %v", got, p.Labels)
	}
	p.Labels[LabelHerdrSeen] = "1"
	if got := p.withInitialSeen().Labels[LabelHerdrSeen]; got != "1" {
		t.Fatalf("overwrote explicit seen with %q", got)
	}
	if got := (RunParams{}).withInitialSeen().Labels; got != nil {
		t.Fatalf("added labels to an unowned terminal: %v", got)
	}
}

func TestHerdrAppConcurrentPlacement(t *testing.T) {
	ctx := t.Context()
	peer := &mockLayoutStore{}
	client := &layoutClientWithPeer{mockLayoutStore: peer}
	var tab string
	client.beforeSet = func() {
		if err := SyncHerdrAppPlacement(ctx, peer, "/peer", "Project", "First", "t1"); err != nil {
			t.Fatal(err)
		}
		tab = peer.labelsByTrm["t1"][LabelHerdrTab]
		peer.labelsByTrm["t1"][LabelHerdrSeen] = "1"
	}
	client.beforeLabel = func() {
		if err := SyncHerdrAppTitle(ctx, peer, "t1", "", "Latest"); err != nil {
			t.Fatal(err)
		}
	}
	if err := SyncHerdrAppPlacement(ctx, client, "/local", "Local", "Late", "t1"); err != nil {
		t.Fatal(err)
	}
	got := peer.labelsByTrm["t1"]
	if peer.version != 2 || bytes.Count(peer.raw, []byte(`"terminal":"t1"`)) != 1 ||
		got[LabelHerdrTab] != tab || got[LabelHerdrSeen] != "1" || got[LabelWhere] != "Project / Latest" {
		t.Fatalf("concurrent placement: version=%d doc=%s labels=%v", peer.version, peer.raw, got)
	}
}

func TestHerdrAppFirstPlacementKeepsPeerRead(t *testing.T) {
	ctx := t.Context()
	peer := &mockLayoutStore{}
	client := &layoutClientWithPeer{mockLayoutStore: peer}
	// The new tab is visible after doc.set, before the first terminal.label.
	client.beforeLabel = func() {
		if _, err := peer.TerminalLabel(ctx, "t1", map[string]string{LabelHerdrSeen: "1", "role": "shell"}); err != nil {
			t.Fatal(err)
		}
		if err := SyncHerdrAppTitle(ctx, peer, "t1", "", "Renamed"); err != nil {
			t.Fatal(err)
		}
	}
	if err := SyncHerdrAppPlacement(ctx, client, "/work", "Project", "Initial", "t1"); err != nil {
		t.Fatal(err)
	}
	got := peer.labelsByTrm["t1"]
	if got[LabelHerdrSeen] != "1" || got[LabelWhere] != "Project / Renamed" || got["role"] != "shell" {
		t.Fatalf("labels after peer read and rename: %v", got)
	}
}

func TestHerdrAppConflictKeepsReplacement(t *testing.T) {
	const initial = `{"spaces":[{"id":"s","folder":"/work","tabs":[{"id":"x","name":"Keep","root":{"id":"p","content":{"terminal":"a"}}}]}]}`
	for _, op := range []string{"rename", "space", "close", "sweep"} {
		t.Run(op, func(t *testing.T) {
			peer := &mockLayoutStore{raw: json.RawMessage(initial)}
			client := &layoutClientWithPeer{mockLayoutStore: peer}
			id := `"p"`
			if op == "space" {
				id = `"s"`
			}
			replacement := strings.Replace(initial, id, `"new"`, 1)
			client.beforeSet = func() {
				peer.raw, peer.version = json.RawMessage(replacement), 1
			}
			var err error
			var removed int
			switch op {
			case "rename":
				err = SyncHerdrAppTitle(t.Context(), client, "a", "", "Late")
			case "space":
				err = SyncHerdrAppSpaceName(t.Context(), client, "/work", "Late")
			case "close":
				err = RemoveHerdrAppTerminal(t.Context(), client, "a")
			case "sweep":
				removed, err = PruneDeadHerdrAppTerminals(t.Context(), client, nil)
			}
			if err != nil || removed != 0 || peer.setCalls != 1 || len(peer.labelsByTrm) != 0 || string(peer.raw) != replacement {
				t.Fatalf("retry affected replacement: %s labels=%v removed=%d err=%v", peer.raw, peer.labelsByTrm, removed, err)
			}
		})
	}
}

func TestHerdrAppSplitClose(t *testing.T) {
	store := &mockLayoutStore{raw: json.RawMessage(`{"spaces":[{"id":"s","name":"Project","tabs":[
		{"id":"first","root":{"content":{"terminal":"a"}}},
		{"id":"split","root":{"content":{"editor":"notes"},"children":[
			{"type":"column","weight":9007199254740993,"children":[
				{"content":{"terminal":"b"}},{"content":{"terminal":"c"}}]},
			{"type":"future","data":42},{"content":{"terminal":"mac/a"}}
		]}}]}]}`)}
	if err := RemoveHerdrAppTerminals(t.Context(), store, []string{"a", "b", "mac/a"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"editor":"notes"`, `"weight":9007199254740993`, `"data":42`, `"terminal":"mac/a"`} {
		if !bytes.Contains(store.raw, []byte(want)) {
			t.Errorf("lost %s in %s", want, store.raw)
		}
	}
	if len(ExtractHerdrAppTabTitles(store.raw)) != 2 || len(store.labelsByTrm) != 1 || store.labelsByTrm["c"][LabelWhere] != "Project / 1" {
		t.Errorf("remaining panes: %s labels=%v", store.raw, store.labelsByTrm)
	}
}

func TestSyncHerdrAppPlacementNullInitAndMalformedUntouched(t *testing.T) {
	ctx := context.Background()
	for _, raw := range []json.RawMessage{nil, json.RawMessage(`null`), json.RawMessage(`   `)} {
		store := &mockLayoutStore{raw: raw, version: 0}
		if err := SyncHerdrAppPlacement(ctx, store, "/work/proj", "proj-ws", "Claude", "t9"); err != nil {
			t.Fatalf("SyncHerdrAppPlacement(%s): %v", string(raw), err)
		}
		if store.setCalls != 1 {
			t.Fatalf("DocSet called %d times on empty/null doc %s, want 1", store.setCalls, string(raw))
		}
		parsed, err := parseAppLayout(store.raw)
		if err != nil || len(parsed.spaces) != 1 {
			t.Fatalf("initialized layout invalid: %v (%s)", err, string(store.raw))
		}
		sp := parsed.spaces[0].(map[string]any)
		if sp["name"] != "proj-ws" || sp["folder"] != "/work/proj" {
			t.Fatalf("unexpected initialized space: %+v", sp)
		}
		got := store.labelsByTrm["t9"]
		if len(got) != 3 || got[LabelWhere] != "proj-ws / Claude" || got[LabelHerdrSpace] != sp["id"] || got[LabelHerdrTab] == "" {
			t.Fatalf("unexpected labels on initialized placement: %+v", got)
		}
	}

	// Malformed non-null JSON must NEVER be overwritten.
	for _, raw := range []json.RawMessage{
		json.RawMessage(`{"unexpected":true}`),
		json.RawMessage(`{"spaces":[{"id":"","tabs":[]}]}`),
		json.RawMessage(`{"spaces":"not-a-list"}`),
	} {
		store := &mockLayoutStore{raw: raw, version: 2}
		if err := SyncHerdrAppPlacement(ctx, store, "/work/proj", "proj-ws", "Claude", "t9"); err != nil {
			t.Fatalf("SyncHerdrAppPlacement(%s): %v", string(raw), err)
		}
		if store.setCalls != 0 {
			t.Fatalf("DocSet called %d times on malformed doc %s, want 0", store.setCalls, string(raw))
		}
		got := store.labelsByTrm["t9"]
		if got["where"] != "proj-ws / Claude" {
			t.Fatalf("labels = %+v, want where='proj-ws / Claude'", got)
		}
		if _, has := got["herdr.space"]; has {
			t.Fatalf("unexpected herdr.space label on malformed doc: %+v", got)
		}
	}
}

func TestSyncHerdrAppPlacementPreservesUnknownFieldsAndRetriesCAS(t *testing.T) {
	ctx := context.Background()
	initial := `{
		"activeSpaceId": "sp11111111111111111111111111111111",
		"exactBigInt": 9007199254740993,
		"spaces": [
			{
				"id": "sp11111111111111111111111111111111",
				"name": "Existing Workspace",
				"folder": "/work/repo/",
				"customSpaceFlag": {"pinned": true, "ratio": 0.33333333333333337},
				"tabs": [
					{
						"id": "tb22222222222222222222222222222222",
						"name": "Shell 1",
						"extraTabField": "keep-me",
						"root": {
							"id": "tb22222222222222222222222222222222",
							"type": "row",
							"size": {"weight": 9007199254740993},
							"children": []
						}
					}
				]
			}
		]
	}`

	store := &mockLayoutStore{
		raw:         json.RawMessage(initial),
		version:     5,
		conflicts:   3, // force 3 CAS retries (within 4 retry budget)
		labelsByTrm: map[string]map[string]string{"t42": {LabelHerdrSeen: "1"}},
	}

	if err := SyncHerdrAppPlacement(ctx, store, "/work/repo", "IgnoredBecauseSpaceNamed", "Agent Tab", "t42"); err != nil {
		t.Fatalf("SyncHerdrAppPlacement: %v", err)
	}
	if store.setCalls != 4 {
		t.Fatalf("setCalls = %d, want 4 (1 initial + 3 conflict retries)", store.setCalls)
	}

	saved := string(store.raw)
	if !strings.Contains(saved, "9007199254740993") || !strings.Contains(saved, "keep-me") || !strings.Contains(saved, `"activeSpaceId"`) {
		t.Fatalf("unknown fields or exact UseNumber precision lost: %s", saved)
	}

	parsed, err := parseAppLayout(store.raw)
	if err != nil {
		t.Fatalf("saved doc invalid: %v", err)
	}
	if len(parsed.spaces) != 1 {
		t.Fatalf("expected existing folder space to be reused, got %d spaces", len(parsed.spaces))
	}
	sp := parsed.spaces[0].(map[string]any)
	tabs := sp["tabs"].([]any)
	// 1 original + 3 concurrent tabs + 1 our tab = 5 tabs!
	if len(tabs) != 5 {
		t.Fatalf("expected 5 tabs after merging 3 concurrent conflicts, got %d", len(tabs))
	}
	addedTab := tabs[len(tabs)-1].(map[string]any)
	tabID := addedTab["id"].(string)
	if !strings.HasPrefix(tabID, "tb") || len(tabID) != 34 {
		t.Fatalf("unexpected tab ID format: %q", tabID)
	}
	root := addedTab["root"].(map[string]any)
	children := root["children"].([]any)
	block := children[0].(map[string]any)
	blockID := block["id"].(string)
	if !strings.HasPrefix(blockID, "p") || len(blockID) != 33 {
		t.Fatalf("unexpected block ID format: %q", blockID)
	}
	content := block["content"].(map[string]any)
	if content["terminal"] != "t42" {
		t.Fatalf("block terminal = %v, want t42", content["terminal"])
	}

	labels := store.labelsByTrm["t42"]
	if labels[LabelHerdrSpace] != "sp11111111111111111111111111111111" ||
		labels[LabelHerdrTab] != tabID ||
		labels[LabelHerdrSeen] != "1" ||
		labels[LabelWhere] != "Existing Workspace / Agent Tab" {
		t.Fatalf("unexpected terminal labels: %+v", labels)
	}

	// Appending a brand-new space when folder does not match any existing space:
	if err := SyncHerdrAppPlacement(ctx, store, "/work/other-repo", "other-repo", "Task 2", "t43"); err != nil {
		t.Fatalf("SyncHerdrAppPlacement new space: %v", err)
	}
	parsed2, err := parseAppLayout(store.raw)
	if err != nil || len(parsed2.spaces) != 2 {
		t.Fatalf("expected 2 spaces, got %d (err=%v)", len(parsed2.spaces), err)
	}
	if parsed2.doc["activeSpaceId"] != sp["id"] {
		t.Fatalf("placing t43 in a new space changed the active space: %s", store.raw)
	}
	newSp := parsed2.spaces[1].(map[string]any)
	newSpID := newSp["id"].(string)
	if !strings.HasPrefix(newSpID, "sp") || len(newSpID) != 34 {
		t.Fatalf("unexpected space ID format: %q", newSpID)
	}
	// Because wsName == filepath.Base(cwd) ("other-repo"), space.name is "" and where uses folder basename!
	if newSp["name"] != "" || store.labelsByTrm["t43"][LabelWhere] != "other-repo / Task 2" {
		t.Fatalf("new space = %+v, labels = %+v", newSp, store.labelsByTrm["t43"])
	}

	// SyncHerdrAppTitle renames the tab in herdr-app (retrying CAS conflict)
	// and updates the terminal's where label while preserving unknown fields.
	store.conflicts = 1
	if err := SyncHerdrAppTitle(ctx, store, "t42", "Fallback", "Direct Claude"); err != nil {
		t.Fatalf("SyncHerdrAppTitle: %v", err)
	}
	if !strings.Contains(string(store.raw), "9007199254740993") || !strings.Contains(string(store.raw), `"Direct Claude"`) {
		t.Fatalf("SyncHerdrAppTitle lost precision or title: %s", string(store.raw))
	}
	if got := store.labelsByTrm["t42"][LabelWhere]; got != "Existing Workspace / Direct Claude" {
		t.Fatalf("where after rename = %q, want %q", got, "Existing Workspace / Direct Claude")
	}

	// Exceeding 4 conflict retries surfaces the conflict error.
	store.conflicts = 5
	err = SyncHerdrAppPlacement(ctx, store, "/work/third", "third", "Tab", "t44")
	if !IsKind(err, "conflict") {
		t.Fatalf("expected conflict error after exhausting retries, got %v", err)
	}
}

func TestRemoveHerdrAppTerminalsPrunesAndCollapsesContainers(t *testing.T) {
	ctx := context.Background()
	initial := `{
		"activeSpaceId": "sp1",
		"exactBigInt": 9007199254740993,
		"spaces": [
			{
				"id": "sp1",
				"name": "Workspace A",
				"folder": "/work/a",
				"tabs": [
					{
						"id": "tb-split",
						"name": "Split Tab",
						"root": {
							"id": "tb-split",
							"type": "row",
							"children": [
								{"id": "p1", "type": "block", "content": {"terminal": "t1"}},
								{
									"id": "col1",
									"type": "column",
									"children": [
										{"id": "p2", "type": "block", "content": {"terminal": "t2"}},
										{"id": "p3", "type": "block", "content": {"terminal": "t3"}}
									]
								}
							]
						}
					},
					{
						"id": "tb-solo",
						"name": "Solo Tab",
						"root": {
							"id": "tb-solo",
							"type": "row",
							"children": [
								{"id": "p4", "type": "block", "content": {"terminal": "t4"}}
							]
						}
					}
				]
			},
			{
				"id": "sp2",
				"name": "Empty Space",
				"folder": "/work/empty",
				"tabs": []
			},
			{
				"id": "sp3",
				"name": "Closing Space",
				"folder": "/work/closing",
				"tabs": [
					{
						"id": "tb-closing",
						"name": "Closing",
						"root": {
							"id": "tb-closing",
							"type": "row",
							"children": [
								{"id": "p5", "type": "block", "content": {"terminal": "t5"}}
							]
						}
					}
				]
			}
		]
	}`

	store := &mockLayoutStore{raw: json.RawMessage(initial), version: 3}

	// 1. Remove t2 (collapses non-root col1 -> p3), t4 (drops tb-solo), t5 (drops tb-closing AND sp3).
	if err := RemoveHerdrAppTerminals(ctx, store, []string{"t2", "t4", "t5"}); err != nil {
		t.Fatalf("RemoveHerdrAppTerminals: %v", err)
	}
	if !strings.Contains(string(store.raw), "9007199254740993") {
		t.Fatalf("lost UseNumber precision: %s", string(store.raw))
	}
	parsed, err := parseAppLayout(store.raw)
	if err != nil {
		t.Fatalf("parseAppLayout after remove: %v", err)
	}
	// sp1 remains (1 tab), sp2 remains (hadTabs == false), sp3 dropped (hadTabs && len == 0).
	if len(parsed.spaces) != 2 {
		t.Fatalf("expected 2 spaces (sp1, sp2), got %d: %s", len(parsed.spaces), string(store.raw))
	}
	if parsed.doc["activeSpaceId"] != "sp1" {
		t.Fatalf("closing sp3 changed the active space: %s", store.raw)
	}
	sp1 := parsed.spaces[0].(map[string]any)
	tabs1 := sp1["tabs"].([]any)
	if len(tabs1) != 1 {
		t.Fatalf("expected 1 tab in sp1, got %d", len(tabs1))
	}
	tbSplit := tabs1[0].(map[string]any)
	root := tbSplit["root"].(map[string]any)
	if root["id"] != "tb-split" || root["type"] != "row" {
		t.Fatalf("root container corrupted: %+v", root)
	}
	children := root["children"].([]any)
	if len(children) != 2 {
		t.Fatalf("expected 2 children [p1, p3], got %+v", children)
	}
	// Non-root col1 must have collapsed directly into block p3.
	second := children[1].(map[string]any)
	if second["id"] != "p3" || second["type"] != "block" {
		t.Fatalf("expected collapsed block p3, got %+v", second)
	}

	// 2. Remove t3: root must remain a valid row container with id == "tb-split" and 1 child [p1]!
	if err := RemoveHerdrAppTerminal(ctx, store, "t3"); err != nil {
		t.Fatalf("RemoveHerdrAppTerminal(t3): %v", err)
	}
	parsed2, err := parseAppLayout(store.raw)
	if err != nil {
		t.Fatalf("parseAppLayout after t3: %v", err)
	}
	tb2 := parsed2.spaces[0].(map[string]any)["tabs"].([]any)[0].(map[string]any)
	root2 := tb2["root"].(map[string]any)
	if root2["id"] != "tb-split" || root2["type"] != "row" {
		t.Fatalf("tab root not preserved as container: %+v", root2)
	}
	if len(root2["children"].([]any)) != 1 {
		t.Fatalf("expected 1 child [p1] under root, got %+v", root2["children"])
	}

	// 3. Remove t1: tb-split dropped, sp1 dropped, only untouched empty sp2 remains!
	if err := RemoveHerdrAppTerminal(ctx, store, "t1"); err != nil {
		t.Fatalf("RemoveHerdrAppTerminal(t1): %v", err)
	}
	parsed3, err := parseAppLayout(store.raw)
	if err != nil {
		t.Fatalf("parseAppLayout after t1: %v", err)
	}
	if len(parsed3.spaces) != 1 || parsed3.spaces[0].(map[string]any)["id"] != "sp2" {
		t.Fatalf("expected only sp2 remaining, got %+v", parsed3.spaces)
	}
	if _, ok := parsed3.doc["activeSpaceId"]; ok {
		t.Fatalf("activeSpaceId after closing sp1: %s", store.raw)
	}
}

func TestHerdrAppSweepAfterSpaceSwitch(t *testing.T) {
	const initial = `{"activeSpaceId":"a","spaces":[
		{"id":"a","tabs":[{"id":"x","root":{"content":{"terminal":"t1"}}}]},
		{"id":"b","tabs":[{"id":"y","root":{"content":{"terminal":"t2"}}}]}]}`
	for _, live := range []string{"t1", "t2"} {
		t.Run(live, func(t *testing.T) {
			peer := &mockLayoutStore{raw: json.RawMessage(initial), terminals: []Terminal{{Address: live, State: "live"}}}
			client := &layoutClientWithPeer{mockLayoutStore: peer}
			client.beforeSet = func() {
				peer.raw = bytes.Replace(peer.raw, []byte(`"activeSpaceId":"a"`), []byte(`"activeSpaceId":"b"`), 1)
				peer.version++
			}
			if n, err := PruneDeadHerdrAppTerminals(t.Context(), client, nil); err != nil || n != 1 {
				t.Fatalf("sweep removed %d, err=%v", n, err)
			}
			layout, err := parseAppLayout(peer.raw)
			if err != nil || len(layout.spaces) != 1 || !layout.localTerminals()[live] {
				t.Fatalf("expected only %s to survive: %s, err=%v", live, peer.raw, err)
			}
			id, selected := layout.doc["activeSpaceId"]
			if selected != (live == "t2") || (selected && id != "b") {
				t.Fatalf("activeSpaceId after switching to b with %s live: %s", live, peer.raw)
			}
		})
	}
}

func TestPruneDeadHerdrAppTerminalsOrderAndFiltering(t *testing.T) {
	ctx := context.Background()
	initial := `{
		"spaces": [
			{
				"id": "sp1",
				"name": "Mix",
				"folder": "/work/mix",
				"tabs": [
					{"id": "tb-live", "name": "Live", "root": {"id": "tb-live", "type": "row", "children": [{"id": "p1", "type": "block", "content": {"terminal": "t-live"}}]}},
					{"id": "tb-keep", "name": "Keep", "root": {"id": "tb-keep", "type": "row", "children": [{"id": "p2", "type": "block", "content": {"terminal": "t-keep-starting"}}]}},
					{"id": "tb-fin", "name": "Fin", "root": {"id": "tb-fin", "type": "row", "children": [{"id": "p3", "type": "block", "content": {"terminal": "t-finished"}}]}},
					{"id": "tb-gone", "name": "Gone", "root": {"id": "tb-gone", "type": "row", "children": [{"id": "p4", "type": "block", "content": {"terminal": "t-missing"}}]}},
					{"id": "tb-rem", "name": "Remote", "root": {"id": "tb-rem", "type": "row", "children": [{"id": "p5", "type": "block", "content": {"terminal": "macbook/t9"}}]}}
				]
			}
		]
	}`
	store := &mockLayoutStore{
		raw:     json.RawMessage(initial),
		version: 1,
		terminals: []Terminal{
			{Address: "t-live", State: "live"},
			{Address: "t-keep-starting", State: "starting", Keep: true},
			{Address: "t-finished", State: "finished", Keep: true},
		},
	}

	pruned, err := PruneDeadHerdrAppTerminals(ctx, store, nil)
	if err != nil {
		t.Fatalf("PruneDeadHerdrAppTerminals: %v", err)
	}
	if pruned != 2 {
		t.Fatalf("pruned = %d, want 2 (t-finished, t-missing)", pruned)
	}
	// Verify strict ordering: DocGet FIRST, TerminalList(All:true) SECOND, DocSet THIRD.
	wantOrder := []string{"doc.get", "terminal.list:all", "doc.set"}
	if len(store.callOrder) != len(wantOrder) {
		t.Fatalf("callOrder = %v, want %v", store.callOrder, wantOrder)
	}
	for i := range wantOrder {
		if store.callOrder[i] != wantOrder[i] {
			t.Fatalf("callOrder = %v, want %v", store.callOrder, wantOrder)
		}
	}

	titles := ExtractHerdrAppTabTitles(store.raw)
	if len(titles) != 3 || titles["t-live"] != "Live" || titles["t-keep-starting"] != "Keep" || titles["macbook/t9"] != "Remote" {
		t.Fatalf("remaining terminals = %+v, want t-live, t-keep-starting, macbook/t9", titles)
	}
}

func TestSyncHerdrAppSpaceNameUpdatesDocAndLabels(t *testing.T) {
	ctx := context.Background()
	store := &mockLayoutStore{raw: json.RawMessage(`null`), version: 0}
	if err := SyncHerdrAppPlacement(ctx, store, "/work/alpha", "Old WS", "Shell A", "t10"); err != nil {
		t.Fatalf("placement t10: %v", err)
	}
	if err := SyncHerdrAppPlacement(ctx, store, "/work/alpha", "Old WS", "", "t11"); err != nil {
		t.Fatalf("placement t11: %v", err)
	}
	if err := SyncHerdrAppSpaceName(ctx, store, "/work/alpha/", "Renamed WS"); err != nil {
		t.Fatalf("SyncHerdrAppSpaceName: %v", err)
	}
	if got := store.labelsByTrm["t10"][LabelWhere]; got != "Renamed WS / Shell A" {
		t.Fatalf("t10 where = %q, want %q", got, "Renamed WS / Shell A")
	}
	if got := store.labelsByTrm["t11"][LabelWhere]; got != "Renamed WS / 2" {
		t.Fatalf("t11 where = %q, want %q", got, "Renamed WS / 2")
	}
	// Renaming to folder basename stores empty space name while keeping where readable.
	if err := SyncHerdrAppSpaceName(ctx, store, "/work/alpha", "alpha"); err != nil {
		t.Fatalf("SyncHerdrAppSpaceName basename: %v", err)
	}
	parsed, err := parseAppLayout(store.raw)
	if err != nil {
		t.Fatalf("parseAppLayout: %v", err)
	}
	if parsed.spaces[0].(map[string]any)["name"] != "" {
		t.Fatalf("expected empty space name when matching folder basename, got %+v", parsed.spaces[0])
	}
	if got := store.labelsByTrm["t10"][LabelWhere]; got != "alpha / Shell A" {
		t.Fatalf("t10 where after basename = %q, want %q", got, "alpha / Shell A")
	}
}

func TestExtractHerdrAppTabTitlesParity(t *testing.T) {
	cases := []struct {
		name    string
		raw     json.RawMessage
		wantNil bool
		want    map[string]string
	}{
		{
			name: "nested split tree with unknown fields and big numbers",
			raw: json.RawMessage(`{
				"activeSpaceId": "sp1",
				"exactBigInt": 9007199254740993,
				"spaces": [
					{
						"id": "sp1",
						"name": "WS",
						"folder": "/work/ws",
						"extra": {"ratio": 0.33333333333333337},
						"tabs": [
							{
								"id": "tb1",
								"name": "Split Tab",
								"extraTab": 42,
								"root": {
									"id": "tb1",
									"type": "row",
									"children": [
										{"id": "p1", "type": "block", "content": {"terminal": "t1", "extra": true}},
										{
											"id": "col1",
											"type": "column",
											"children": [
												{"id": "p2", "type": "block", "content": {"terminal": "t2"}},
												{"id": "p3", "type": "block", "content": {"terminal": "mac/t3"}}
											]
										}
									]
								}
							},
							{
								"id": "tb2",
								"name": "",
								"root": {
									"id": "tb2",
									"type": "row",
									"children": [
										{"id": "p4", "type": "block", "content": {"terminal": "t4"}}
									]
								}
							}
						]
					}
				]
			}`),
			want: map[string]string{
				"t1":     "Split Tab",
				"t2":     "Split Tab",
				"mac/t3": "Split Tab",
				"t4":     "",
			},
		},
		{
			name: "empty spaces returns non-nil empty map",
			raw:  json.RawMessage(`{"spaces":[]}`),
			want: map[string]string{},
		},
		{
			name: "empty root object accepted",
			raw:  json.RawMessage(`{"spaces":[{"id":"sp1","name":null,"folder":null,"tabs":[{"id":"tb1","name":null,"root":{}}]}]}`),
			want: map[string]string{},
		},
		{name: "nil raw", raw: nil, wantNil: true},
		{name: "empty string", raw: json.RawMessage(``), wantNil: true},
		{name: "whitespace", raw: json.RawMessage(`   `), wantNil: true},
		{name: "json null", raw: json.RawMessage(`null`), wantNil: true},
		{name: "non-object array", raw: json.RawMessage(`[]`), wantNil: true},
		{name: "non-object string", raw: json.RawMessage(`"hello"`), wantNil: true},
		{name: "trailing token", raw: json.RawMessage(`{"spaces":[]} {}`), wantNil: true},
		{name: "missing spaces", raw: json.RawMessage(`{}`), wantNil: true},
		{name: "null spaces", raw: json.RawMessage(`{"spaces":null}`), wantNil: true},
		{name: "null space entry", raw: json.RawMessage(`{"spaces":[null]}`), wantNil: true},
		{name: "empty space id", raw: json.RawMessage(`{"spaces":[{"id":"","tabs":[]}]}`), wantNil: true},
		{name: "null space id", raw: json.RawMessage(`{"spaces":[{"id":null,"tabs":[]}]}`), wantNil: true},
		{name: "non-string space id", raw: json.RawMessage(`{"spaces":[{"id":123,"tabs":[]}]}`), wantNil: true},
		{name: "non-string space name", raw: json.RawMessage(`{"spaces":[{"id":"sp1","name":123,"tabs":[]}]}`), wantNil: true},
		{name: "non-string space folder", raw: json.RawMessage(`{"spaces":[{"id":"sp1","folder":true,"tabs":[]}]}`), wantNil: true},
		{name: "missing tabs", raw: json.RawMessage(`{"spaces":[{"id":"sp1"}]}`), wantNil: true},
		{name: "null tabs", raw: json.RawMessage(`{"spaces":[{"id":"sp1","tabs":null}]}`), wantNil: true},
		{name: "null tab entry", raw: json.RawMessage(`{"spaces":[{"id":"sp1","tabs":[null]}]}`), wantNil: true},
		{name: "empty tab id", raw: json.RawMessage(`{"spaces":[{"id":"sp1","tabs":[{"id":"","root":{}}]}]}`), wantNil: true},
		{name: "null tab id", raw: json.RawMessage(`{"spaces":[{"id":"sp1","tabs":[{"id":null,"root":{}}]}]}`), wantNil: true},
		{name: "non-string tab id", raw: json.RawMessage(`{"spaces":[{"id":"sp1","tabs":[{"id":7,"root":{}}]}]}`), wantNil: true},
		{name: "non-string tab name", raw: json.RawMessage(`{"spaces":[{"id":"sp1","tabs":[{"id":"tb1","name":99,"root":{}}]}]}`), wantNil: true},
		{name: "missing root", raw: json.RawMessage(`{"spaces":[{"id":"sp1","tabs":[{"id":"tb1"}]}]}`), wantNil: true},
		{name: "null root", raw: json.RawMessage(`{"spaces":[{"id":"sp1","tabs":[{"id":"tb1","root":null}]}]}`), wantNil: true},
		{
			name: "root tolerates non-object content",
			raw: json.RawMessage(`{"spaces":[{"id":"sp1","tabs":[{"id":"tb1","name":"T","root":{"content":"plain","children":[{"content":{"terminal":"t1"}}]}}]}]}`),
			want: map[string]string{"t1": "T"},
		},
		{
			name: "root tolerates non-string content.terminal",
			raw: json.RawMessage(`{"spaces":[{"id":"sp1","tabs":[{"id":"tb1","name":"T","root":{"children":[{"content":{"terminal":123}},{"content":{"terminal":"t2"}}]}}]}]}`),
			want: map[string]string{"t2": "T"},
		},
		{
			name: "root tolerates non-array children",
			raw: json.RawMessage(`{"spaces":[{"id":"sp1","tabs":[{"id":"tb1","name":"T","root":{"content":{"terminal":"t3"},"children":{}}}]}]}`),
			want: map[string]string{"t3": "T"},
		},
		{
			name: "root tolerates non-object and null elements in children",
			raw: json.RawMessage(`{"spaces":[{"id":"sp1","tabs":[{"id":"tb1","name":"T","root":{"children":[null,"str",42,{"content":{"terminal":"t4"}}]}}]}]}`),
			want: map[string]string{"t4": "T"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ExtractHerdrAppTabTitles(tc.raw)
			wantUntyped := extractHerdrAppTabTitlesUntyped(tc.raw)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("ExtractHerdrAppTabTitles = %#v, want nil", got)
				}
				if wantUntyped != nil {
					t.Fatalf("untyped reference = %#v, want nil", wantUntyped)
				}
				return
			}
			if got == nil {
				t.Fatalf("ExtractHerdrAppTabTitles = nil, want non-nil %#v", tc.want)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %#v, want %#v", got, tc.want)
			}
			for k, v := range tc.want {
				if gv, ok := got[k]; !ok || gv != v {
					t.Fatalf("got[%q]=%q (ok=%v), want %q", k, gv, ok, v)
				}
			}
			if (got == nil) != (wantUntyped == nil) || len(got) != len(wantUntyped) {
				t.Fatalf("typed %#v != untyped %#v", got, wantUntyped)
			}
			for k, v := range wantUntyped {
				if got[k] != v {
					t.Fatalf("typed[%q]=%q != untyped[%q]=%q", k, got[k], k, v)
				}
			}
		})
	}
}

func TestSyncHerdrAppTitleNoopSkipsDocSet(t *testing.T) {
	ctx := context.Background()
	initial := `{
		"spaces": [
			{
				"id": "sp1",
				"name": "My Space",
				"folder": "/work/proj",
				"tabs": [
					{
						"id": "tb1",
						"name": "Existing Title",
						"root": {"id": "tb1", "type": "row", "children": [{"id": "p1", "type": "block", "content": {"terminal": "t1"}}]}
					},
					{
						"id": "tb2",
						"name": "",
						"root": {"id": "tb2", "type": "row", "children": [{"id": "p2", "type": "block", "content": {"terminal": "t2"}}]}
					},
					{
						"id": "tb3",
						"root": {"id": "tb3", "type": "row", "children": [{"id": "p3", "type": "block", "content": {"terminal": "t3"}}]}
					},
					{
						"id": "tb4",
						"name": null,
						"root": {"id": "tb4", "type": "row", "children": [{"id": "p4", "type": "block", "content": {"terminal": "t4"}}]}
					}
				]
			}
		]
	}`
	store := &mockLayoutStore{raw: json.RawMessage(initial), version: 7}

	// 1. Non-empty matching title: skips DocSet, preserves version, still updates LabelWhere.
	if err := SyncHerdrAppTitle(ctx, store, "t1", "Fallback", "  Existing Title  "); err != nil {
		t.Fatalf("SyncHerdrAppTitle non-empty noop: %v", err)
	}
	if store.setCalls != 0 || store.version != 7 {
		t.Fatalf("non-empty noop called DocSet: setCalls=%d version=%d", store.setCalls, store.version)
	}
	if got := store.labelsByTrm["t1"][LabelWhere]; got != "My Space / Existing Title" {
		t.Fatalf("t1 where = %q, want %q", got, "My Space / Existing Title")
	}

	// 2. Empty string matching "": skips DocSet, preserves version, updates LabelWhere with 1-based tab index.
	if err := SyncHerdrAppTitle(ctx, store, "t2", "Fallback", ""); err != nil {
		t.Fatalf("SyncHerdrAppTitle empty noop: %v", err)
	}
	if store.setCalls != 0 || store.version != 7 {
		t.Fatalf("empty noop called DocSet: setCalls=%d version=%d", store.setCalls, store.version)
	}
	if got := store.labelsByTrm["t2"][LabelWhere]; got != "My Space / 2" {
		t.Fatalf("t2 where = %q, want %q", got, "My Space / 2")
	}

	// 3. Absent tab["name"] with newTitle == "": hasName is false, so DocSet MUST execute.
	if err := SyncHerdrAppTitle(ctx, store, "t3", "Fallback", ""); err != nil {
		t.Fatalf("SyncHerdrAppTitle absent name: %v", err)
	}
	if store.setCalls != 1 || store.version != 8 {
		t.Fatalf("absent name should call DocSet: setCalls=%d version=%d", store.setCalls, store.version)
	}
	if got := store.labelsByTrm["t3"][LabelWhere]; got != "My Space / 3" {
		t.Fatalf("t3 where = %q, want %q", got, "My Space / 3")
	}

	// 4. Null tab["name"] with newTitle == "": hasName is false, so DocSet MUST execute.
	if err := SyncHerdrAppTitle(ctx, store, "t4", "Fallback", ""); err != nil {
		t.Fatalf("SyncHerdrAppTitle null name: %v", err)
	}
	if store.setCalls != 2 || store.version != 9 {
		t.Fatalf("null name should call DocSet: setCalls=%d version=%d", store.setCalls, store.version)
	}
	if got := store.labelsByTrm["t4"][LabelWhere]; got != "My Space / 4" {
		t.Fatalf("t4 where = %q, want %q", got, "My Space / 4")
	}
}
