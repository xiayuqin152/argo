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
		if got[LabelWhere] != "proj-ws / Claude" || got[LabelHerdrSpace] != sp["id"] || got[LabelHerdrSeen] != "0" || got[LabelHerdrTab] == "" {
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
		raw:       json.RawMessage(initial),
		version:   5,
		conflicts: 3, // force 3 CAS retries (within 4 retry budget)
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
		labels[LabelHerdrSeen] != "0" ||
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

	pruned, err := PruneDeadHerdrAppTerminals(ctx, store)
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
