package herdrcore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	HerdrAppDocName = "herdr-app"

	LabelHerdrSpace = "herdr.space"
	LabelHerdrTab   = "herdr.tab"
	LabelHerdrSeen  = "herdr.seen"
	LabelWhere      = "where"

	maxLayoutConflictRetries = 4
)

// LayoutClient is implemented by both *Client and *FramedClient.
type LayoutClient interface {
	DocGet(ctx context.Context, name string) (*DocGetResult, error)
	DocSet(ctx context.Context, name string, value any, version uint64) (*DocSetResult, error)
	TerminalLabel(ctx context.Context, terminal string, labels map[string]string) (*Terminal, error)
}

// LayoutListClient extends LayoutClient with TerminalList for startup sweep.
type LayoutListClient interface {
	LayoutClient
	TerminalList(ctx context.Context, params ListParams) (*ListResult, error)
}

var (
	errEmptyAppLayout        = errors.New("herdr-app document is empty")
	errUnrecognizedAppLayout = errors.New("herdr-app document is unrecognized")
)

type appLayout struct {
	doc    map[string]any
	spaces []any
}

// Rebuild both the edit and its labels from the same snapshot on each retry.
// Only placement may initialize an absent document. An unrecognized document
// stays read-only, with a fallback "where" label for placement and rename.
func editAppLayout(ctx context.Context, client LayoutClient, fallbackWS string, edit func(*appLayout, layoutLabels) (bool, error)) error {
	for retry := 0; ; retry++ {
		doc, err := client.DocGet(ctx, HerdrAppDocName)
		if err != nil {
			return err
		}
		layout, err := parseAppLayout(doc.Value)
		if err != nil {
			layout = &appLayout{}
			if errors.Is(err, errEmptyAppLayout) {
				layout.doc = map[string]any{}
			}
		}
		labels := layoutLabels{}
		changed, err := edit(layout, labels)
		if err != nil {
			return err
		}
		version := doc.Version
		if changed {
			saved, err := client.DocSet(ctx, HerdrAppDocName, layout.value(), version)
			if IsKind(err, "conflict") && retry < maxLayoutConflictRetries {
				continue
			}
			if err != nil {
				return err
			}
			version = saved.Version
		}
		return labels.sync(ctx, client, version, fallbackWS)
	}
}

// SyncHerdrAppPlacement adds one tab or reuses the peer's existing pane,
// including its chosen space, title and seen state.
func SyncHerdrAppPlacement(ctx context.Context, client LayoutClient, cwd, wsName, tabTitle, terminalAddr string) error {
	if !localAddress(terminalAddr) {
		return nil
	}
	spaceName := wsName
	if cwd != "" && spaceName == filepath.Base(filepath.Clean(cwd)) {
		spaceName = ""
	}
	return editAppLayout(ctx, client, wsName, func(l *appLayout, labels layoutLabels) (bool, error) {
		if l.doc == nil {
			labels.setWhere(terminalAddr, formatWhereLabel(wsName, tabTitle))
			return false, nil
		}
		tab, _ := l.findTerminal(terminalAddr)
		create := tab.fields == nil
		if create {
			space := l.folderSpace(cwd)
			if space == nil {
				space = l.addSpace("sp"+randHex(16), cwd, spaceName)
			}
			tab = addLayoutTab(space, "tb"+randHex(16), "p"+randHex(16), tabTitle, terminalAddr)
		}
		// Even a new tab can be marked seen by a peer as soon as doc.set succeeds.
		labels[terminalAddr] = tab.placement(wsName)
		return create, nil
	})
}

// SyncHerdrAppSpaceName updates the matching space and its local labels.
func SyncHerdrAppSpaceName(ctx context.Context, client LayoutClient, folder, newName string) error {
	if strings.TrimSpace(folder) == "" {
		return nil
	}
	newName = strings.TrimSpace(newName)
	storedName := newName
	if storedName == filepath.Base(filepath.Clean(folder)) {
		storedName = ""
	}

	var spaceID string
	return editAppLayout(ctx, client, newName, func(l *appLayout, labels layoutLabels) (bool, error) {
		space := l.folderSpace(folder)
		if space == nil || (spaceID != "" && space["id"] != spaceID) {
			return false, nil
		}
		spaceID = layoutString(space["id"])
		changed := layoutString(space["name"]) != storedName
		space["name"] = storedName
		for idx, tab := range space["tabs"].([]any) {
			labels.addTab(layoutTab{space, tab.(map[string]any), idx}, newName)
		}
		return changed, nil
	})
}

// RemoveHerdrAppTerminal removes a single terminal block from herdr-app layout.
func RemoveHerdrAppTerminal(ctx context.Context, client LayoutClient, terminalAddr string) error {
	return RemoveHerdrAppTerminals(ctx, client, []string{terminalAddr})
}

// RemoveHerdrAppTerminals closes local panes and renumbers shifted unnamed tabs.
func RemoveHerdrAppTerminals(ctx context.Context, client LayoutClient, terminalAddrs []string) error {
	return RemoveHerdrAppTerminalsIf(ctx, client, terminalAddrs, nil)
}

// RemoveHerdrAppTerminalsIf rechecks terminal identity after each document
// read. A recycled address must not prevent other stopped panes being removed.
func RemoveHerdrAppTerminalsIf(ctx context.Context, client LayoutClient, terminalAddrs []string, mayRemove func(string) (bool, error)) error {
	remove := make(map[string]bool, len(terminalAddrs))
	for _, addr := range terminalAddrs {
		if localAddress(addr) {
			remove[addr] = true
		}
	}
	if len(remove) == 0 {
		return nil
	}
	var targets map[layoutTarget]bool
	return editAppLayout(ctx, client, "", func(l *appLayout, labels layoutLabels) (bool, error) {
		if len(l.spaces) == 0 {
			return false, nil
		}
		if mayRemove != nil {
			for addr := range remove {
				ok, err := mayRemove(addr)
				if err != nil {
					return false, err
				}
				if !ok {
					delete(remove, addr)
				}
			}
		}
		targets = l.pruneTerminals(remove, targets, labels)
		return len(targets) > 0, nil
	})
}

// PruneDeadHerdrAppTerminals lists terminals after each DocGet so a startup
// sweep never prunes terminals created after the snapshot. On a shared core,
// mayPrune protects listed terminals belonging to another client.
func PruneDeadHerdrAppTerminals(ctx context.Context, client LayoutListClient, mayPrune func(Terminal) bool) (int, error) {
	var targets map[layoutTarget]bool
	err := editAppLayout(ctx, client, "", func(l *appLayout, _ layoutLabels) (bool, error) {
		remove := l.localTerminals()
		if len(remove) != 0 {
			list, err := client.TerminalList(ctx, ListParams{All: true})
			if err != nil {
				return false, err
			}
			for _, ht := range list.Terminals {
				if ht.State == "live" || (ht.Keep && ht.State != "finished") || (mayPrune != nil && !mayPrune(ht)) {
					delete(remove, ht.Address)
				}
			}
		}
		targets = l.pruneTerminals(remove, targets, nil)
		return len(targets) > 0, nil
	})
	if err != nil {
		return 0, err
	}
	removed := make(map[string]bool, len(targets))
	for target := range targets {
		removed[target.addr] = true
	}
	return len(removed), nil
}

type roAppLayout struct {
	Spaces []roSpace `json:"spaces"`
}

type roSpace struct {
	ID     string  `json:"id"`
	Name   string  `json:"name"`
	Folder string  `json:"folder"`
	Tabs   []roTab `json:"tabs"`
}

type roTab struct {
	ID   string  `json:"id"`
	Name string  `json:"name"`
	Root *roNode `json:"root"`
}

type roNode struct {
	Content  roContent `json:"content"`
	Children []roNode  `json:"children"`
}

type roContent struct {
	Terminal string `json:"terminal"`
}

// ExtractHerdrAppTabTitles returns a map of terminal address -> tab name from
// raw herdr-app JSON, or nil if the document is empty or unrecognized.
func ExtractHerdrAppTabTitles(raw json.RawMessage) map[string]string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil
	}
	var doc roAppLayout
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		// Fall back to untyped parseAppLayout only on type mismatch (e.g.
		// non-object content, non-string terminal, non-array children, or
		// non-object child entries inside root, which parseAppLayout ignores,
		// or invalid non-string id/name/folder, which parseAppLayout rejects).
		var ute *json.UnmarshalTypeError
		if errors.As(err, &ute) {
			return extractHerdrAppTabTitlesUntyped(trimmed)
		}
		return nil
	}
	if doc.Spaces == nil {
		return nil
	}
	totalTabs := 0
	for i := range doc.Spaces {
		s := &doc.Spaces[i]
		if s.ID == "" || s.Tabs == nil {
			return nil
		}
		for j := range s.Tabs {
			t := &s.Tabs[j]
			if t.ID == "" || t.Root == nil {
				return nil
			}
		}
		totalTabs += len(s.Tabs)
	}
	out := make(map[string]string, totalTabs)
	for i := range doc.Spaces {
		tabs := doc.Spaces[i].Tabs
		for j := range tabs {
			collectROTabTitles(tabs[j].Root, tabs[j].Name, out)
		}
	}
	return out
}

func collectROTabTitles(node *roNode, tabName string, out map[string]string) {
	if node.Content.Terminal != "" {
		out[node.Content.Terminal] = tabName
	}
	for i := range node.Children {
		collectROTabTitles(&node.Children[i], tabName, out)
	}
}

func extractHerdrAppTabTitlesUntyped(raw json.RawMessage) map[string]string {
	layout, err := parseAppLayout(raw)
	if err != nil {
		return nil
	}
	out := make(map[string]string)
	layout.visitTerminals(func(tab layoutTab, addr, _ string) {
		out[addr] = layoutString(tab.fields["name"])
	})
	return out
}

// SyncHerdrAppTitle renames the original tab and refreshes all its local panes.
func SyncHerdrAppTitle(ctx context.Context, client LayoutClient, terminalAddr, fallbackWS, newTitle string) error {
	if !localAddress(terminalAddr) {
		return nil
	}
	newTitle = strings.TrimSpace(newTitle)
	var original layoutTarget
	return editAppLayout(ctx, client, fallbackWS, func(l *appLayout, labels layoutLabels) (bool, error) {
		tab, target := l.findTerminal(terminalAddr)
		if original.tab != "" && original != target {
			// The pane moved or closed while we were trying to rename it.
			return false, nil
		}
		if tab.fields == nil {
			labels.setWhere(terminalAddr, formatWhereLabel(fallbackWS, newTitle))
			return false, nil
		}
		original = target
		changed := tab.fields["name"] != newTitle
		tab.fields["name"] = newTitle
		labels.addTab(tab, fallbackWS)
		return changed, nil
	})
}

func localAddress(addr string) bool {
	return addr != "" && !strings.Contains(addr, "/")
}

// A terminal address alone is not stable across a CAS conflict.
type layoutTarget struct {
	space, tab, block, addr string
}

type layoutTab struct {
	space, fields map[string]any
	index         int
}

func (t layoutTab) target(addr, block string) layoutTarget {
	return layoutTarget{layoutString(t.space["id"]), layoutString(t.fields["id"]), block, addr}
}

func (t layoutTab) where(fallbackWS string) string {
	title := strings.TrimSpace(layoutString(t.fields["name"]))
	if title == "" {
		title = strconv.Itoa(t.index + 1)
	}
	return formatWhereLabel(spaceTitle(t.space, fallbackWS), title)
}

func (t layoutTab) placement(fallbackWS string) map[string]string {
	return map[string]string{
		LabelHerdrSpace: layoutString(t.space["id"]),
		LabelHerdrTab:   layoutString(t.fields["id"]),
		LabelWhere:      t.where(fallbackWS),
	}
}

type layoutLabels map[string]map[string]string

func (labels layoutLabels) setWhere(addr, where string) {
	if localAddress(addr) && where != "" {
		labels[addr] = map[string]string{LabelWhere: where}
	}
}

func (labels layoutLabels) addTab(tab layoutTab, fallbackWS string) {
	where := tab.where(fallbackWS)
	visitNodeTerminals(tab.fields["root"].(map[string]any), func(addr, _ string) {
		labels.setWhere(addr, where)
	})
}

// terminal.label has no CAS. A peer may have committed and labeled a newer
// layout before our labels arrive. Repair stale labels without replaying the
// document edit or resetting herdr.seen.
func (labels layoutLabels) sync(ctx context.Context, client LayoutClient, version uint64, fallbackWS string) error {
	var firstErr error
	for retry := 0; len(labels) > 0; retry++ {
		if retry > maxLayoutConflictRetries {
			return errors.New("herdr-app layout kept changing while updating labels")
		}
		for addr, values := range labels {
			if _, err := client.TerminalLabel(ctx, addr, values); err != nil {
				delete(labels, addr)
				if firstErr == nil {
					firstErr = err
				}
			}
		}
		if len(labels) == 0 {
			break
		}
		doc, err := client.DocGet(ctx, HerdrAppDocName)
		if err != nil {
			return err
		}
		if doc.Version <= version {
			break
		}
		layout, err := parseAppLayout(doc.Value)
		if err != nil {
			break
		}
		version = doc.Version
		next := layoutLabels{}
		layout.visitTerminals(func(tab layoutTab, addr, _ string) {
			prev := labels[addr]
			if prev == nil {
				return
			}
			where := tab.where(fallbackWS)
			if prev[LabelHerdrTab] != "" {
				if prev[LabelWhere] != where || prev[LabelHerdrSpace] != tab.space["id"] || prev[LabelHerdrTab] != tab.fields["id"] {
					next[addr] = tab.placement(fallbackWS)
				}
			} else if prev[LabelWhere] != where {
				next.setWhere(addr, where)
			}
		})
		labels = next
	}
	return firstErr
}

func (l *appLayout) findTerminal(addr string) (layoutTab, layoutTarget) {
	var found layoutTab
	var target layoutTarget
	l.visitTerminals(func(tab layoutTab, current, block string) {
		if current == addr && found.fields == nil {
			found, target = tab, tab.target(addr, block)
		}
	})
	return found, target
}

func visitNodeTerminals(node map[string]any, fn func(addr, block string)) {
	if content, ok := node["content"].(map[string]any); ok {
		if addr := layoutString(content["terminal"]); addr != "" {
			fn(addr, layoutString(node["id"]))
		}
	}
	if children, ok := node["children"].([]any); ok {
		for _, child := range children {
			if cm, ok := child.(map[string]any); ok {
				visitNodeTerminals(cm, fn)
			}
		}
	}
}

func (l *appLayout) visitTerminals(fn func(layoutTab, string, string)) {
	for _, s := range l.spaces {
		space := s.(map[string]any)
		for idx, t := range space["tabs"].([]any) {
			tab := layoutTab{space, t.(map[string]any), idx}
			visitNodeTerminals(tab.fields["root"].(map[string]any), func(addr, block string) {
				fn(tab, addr, block)
			})
		}
	}
}

func (l *appLayout) localTerminals() map[string]bool {
	out := make(map[string]bool)
	l.visitTerminals(func(_ layoutTab, addr, _ string) {
		if localAddress(addr) {
			out[addr] = true
		}
	})
	return out
}

// A retry can only remove panes already selected in the previous snapshot.
func (l *appLayout) pruneTerminals(remove map[string]bool, previous map[layoutTarget]bool, labels layoutLabels) map[layoutTarget]bool {
	if len(remove) == 0 {
		return nil
	}
	removed := make(map[layoutTarget]bool)
	keptSpaces := l.spaces[:0]
	for _, s := range l.spaces {
		space := s.(map[string]any)
		tabs := space["tabs"].([]any)
		keptTabs := tabs[:0]
		for idx, t := range tabs {
			tab := layoutTab{space, t.(map[string]any), idx}
			root, changed := pruneLayoutNode(tab.fields["root"].(map[string]any), true, func(addr, block string) bool {
				if !remove[addr] {
					return false
				}
				target := tab.target(addr, block)
				if previous != nil && !previous[target] {
					return false
				}
				removed[target] = true
				return true
			})
			if changed {
				if root == nil || !nodeHasAnyBlock(root) {
					continue
				}
				root["id"] = tab.fields["id"]
				tab.fields["root"] = root
			}
			if labels != nil && idx != len(keptTabs) && strings.TrimSpace(layoutString(tab.fields["name"])) == "" {
				tab.index = len(keptTabs)
				labels.addTab(tab, "")
			}
			keptTabs = append(keptTabs, t)
		}
		if len(tabs) != 0 && len(keptTabs) == 0 {
			if l.doc["activeSpaceId"] == space["id"] {
				delete(l.doc, "activeSpaceId")
			}
			continue
		}
		space["tabs"] = keptTabs
		keptSpaces = append(keptSpaces, space)
	}
	l.spaces = keptSpaces
	return removed
}

func pruneLayoutNode(node map[string]any, isRoot bool, remove func(addr, block string) bool) (map[string]any, bool) {
	// Content and children can coexist, including non-terminal content.
	content, _ := node["content"].(map[string]any)
	changed := remove(layoutString(content["terminal"]), layoutString(node["id"]))
	if changed {
		delete(content, "terminal")
		if len(content) == 0 {
			delete(node, "content")
		}
	}
	children, _ := node["children"].([]any)
	kept := children[:0]
	for _, child := range children {
		cm, ok := child.(map[string]any)
		if !ok {
			kept = append(kept, child)
			continue
		}
		next, c := pruneLayoutNode(cm, false, remove)
		changed = changed || c
		if next != nil {
			kept = append(kept, next)
		}
	}
	if !changed {
		return node, false
	}
	if len(kept) == 0 && !hasLayoutContent(node) {
		return nil, true
	}
	if !isRoot && len(kept) == 1 && plainSplit(node) {
		if only, ok := kept[0].(map[string]any); ok {
			return only, true
		}
	}
	if children != nil {
		node["children"] = kept
	}
	return node, true
}

// Collapsing a styled split would lose its weight and extension fields.
func plainSplit(node map[string]any) bool {
	if node["type"] != "row" && node["type"] != "column" {
		return false
	}
	for key := range node {
		if key != "id" && key != "type" && key != "children" {
			return false
		}
	}
	return true
}

func hasLayoutContent(node map[string]any) bool {
	if content, ok := node["content"].(map[string]any); ok {
		return len(content) != 0
	}
	return node["content"] != nil
}

func nodeHasAnyBlock(node map[string]any) bool {
	kind := layoutString(node["type"])
	if hasLayoutContent(node) || (kind != "" && kind != "row" && kind != "column") {
		return true
	}
	children, _ := node["children"].([]any)
	for _, child := range children {
		if cm, ok := child.(map[string]any); !ok || nodeHasAnyBlock(cm) {
			return true
		}
	}
	return false
}

func parseAppLayout(raw json.RawMessage) (*appLayout, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, errEmptyAppLayout
	}
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil || doc == nil {
		return nil, errUnrecognizedAppLayout
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errUnrecognizedAppLayout
	}
	spaces, ok := doc["spaces"].([]any)
	if !ok {
		return nil, errUnrecognizedAppLayout
	}
	for _, s := range spaces {
		sm, ok := s.(map[string]any)
		if !ok || !isLayoutID(sm["id"]) || !isOptString(sm["name"]) || !isOptString(sm["folder"]) {
			return nil, errUnrecognizedAppLayout
		}
		tabs, ok := sm["tabs"].([]any)
		if !ok {
			return nil, errUnrecognizedAppLayout
		}
		for _, t := range tabs {
			tm, ok := t.(map[string]any)
			if !ok || !isLayoutID(tm["id"]) || !isOptString(tm["name"]) {
				return nil, errUnrecognizedAppLayout
			}
			if _, ok := tm["root"].(map[string]any); !ok {
				return nil, errUnrecognizedAppLayout
			}
		}
	}
	return &appLayout{doc: doc, spaces: spaces}, nil
}

func isLayoutID(v any) bool {
	s, ok := v.(string)
	return ok && s != ""
}

func isOptString(v any) bool {
	_, ok := v.(string)
	return v == nil || ok
}

func layoutString(v any) string {
	s, _ := v.(string)
	return s
}

func (l *appLayout) value() map[string]any {
	l.doc["spaces"] = l.spaces
	return l.doc
}

func (l *appLayout) folderSpace(cwd string) map[string]any {
	if cwd == "" {
		return nil
	}
	cleanCwd := filepath.Clean(cwd)
	for _, s := range l.spaces {
		sm := s.(map[string]any)
		if folder := layoutString(sm["folder"]); folder != "" && filepath.Clean(folder) == cleanCwd {
			return sm
		}
	}
	return nil
}

func (l *appLayout) addSpace(id, folder, name string) map[string]any {
	s := map[string]any{
		"id":     id,
		"name":   name,
		"folder": folder,
		"tabs":   []any{},
	}
	l.spaces = append(l.spaces, s)
	return s
}

func addLayoutTab(space map[string]any, tabID, blockID, tabName, terminalAddr string) layoutTab {
	tab := map[string]any{
		"id":   tabID,
		"name": tabName,
		"root": map[string]any{
			"id":   tabID,
			"type": "row",
			"children": []any{
				map[string]any{
					"id":      blockID,
					"type":    "block",
					"content": map[string]any{"terminal": terminalAddr},
				},
			},
		},
	}
	tabs := space["tabs"].([]any)
	space["tabs"] = append(tabs, tab)
	return layoutTab{space, tab, len(tabs)}
}

func spaceTitle(space map[string]any, fallbackWS string) string {
	if name := layoutString(space["name"]); name != "" {
		return name
	}
	if folder := layoutString(space["folder"]); folder != "" {
		base := filepath.Base(filepath.Clean(folder))
		if base != "" && base != "." && base != string(filepath.Separator) {
			return base
		}
	}
	return fallbackWS
}

func formatWhereLabel(left, right string) string {
	left = strings.TrimSpace(left)
	right = strings.TrimSpace(right)
	switch {
	case left != "" && right != "":
		return left + " / " + right
	case left != "":
		return left
	default:
		return right
	}
}
