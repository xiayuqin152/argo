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

// SyncHerdrAppPlacement synchronizes a newly created or adopted terminal with
// Herdr App's "herdr-app" layout document:
//   - Reads doc.get("herdr-app").
//   - If value is null or empty (fresh machine that never ran Herdr Desktop App),
//     initializes {"spaces": []} and commits via doc.set CAS so Persona iOS
//     immediately gets full named Spaces & Tabs.
//   - If value is malformed non-null JSON (errUnrecognizedAppLayout), it NEVER
//     writes "herdr-app", and only sets terminal label where="<wsName> / <tabTitle>".
//   - If "herdr-app" IS valid, decodes via json.Decoder with UseNumber() to
//     preserve unknown fields and exact numeric precision, reuses a space with
//     matching cleaned folder or appends sp<32hex>, appends tab tb<32hex> +
//     block p<32hex> holding {"terminal": terminalAddr}, commits via doc.set
//     CAS (retrying up to 4 times on conflict), and sets labels herdr.space,
//     herdr.tab, herdr.seen="0", where="<spaceTitle> / <tabTitle>".
func SyncHerdrAppPlacement(ctx context.Context, client LayoutClient, cwd, wsName, tabTitle, terminalAddr string) error {
	newSpaceID := "sp" + randHex(16)
	tabID := "tb" + randHex(16)
	blockID := "p" + randHex(16)

	spaceName := wsName
	if cwd != "" && spaceName == filepath.Base(filepath.Clean(cwd)) {
		spaceName = ""
	}

	var chosenSpaceID string
	var chosenWhere string

	for retry := 0; ; retry++ {
		doc, err := client.DocGet(ctx, HerdrAppDocName)
		if err != nil {
			return err
		}
		layout, err := parseAppLayout(doc.Value)
		if errors.Is(err, errEmptyAppLayout) {
			layout = &appLayout{
				doc:    map[string]any{"spaces": []any{}},
				spaces: []any{},
			}
		} else if err != nil {
			// Document is malformed non-null JSON: do NOT write herdr-app; only set where label if non-empty.
			where := formatWhereLabel(wsName, tabTitle)
			if where != "" && terminalAddr != "" {
				_, lerr := client.TerminalLabel(ctx, terminalAddr, map[string]string{LabelWhere: where})
				return lerr
			}
			return nil
		}

		space := layout.folderSpace(cwd)
		if space == nil {
			space = layout.addSpace(newSpaceID, cwd, spaceName)
		}
		chosenSpaceID = layoutString(space["id"])
		tabDisplay := tabTitle
		if tabDisplay == "" {
			tabDisplay = strconv.Itoa(len(space["tabs"].([]any)) + 1)
		}
		chosenWhere = formatWhereLabel(spaceTitle(space, wsName), tabDisplay)
		addLayoutTab(space, tabID, blockID, tabTitle, terminalAddr)

		_, err = client.DocSet(ctx, HerdrAppDocName, layout.value(), doc.Version)
		if err == nil {
			break
		}
		if !IsKind(err, "conflict") || retry >= maxLayoutConflictRetries {
			return err
		}
	}

	if terminalAddr == "" {
		return nil
	}
	_, err := client.TerminalLabel(ctx, terminalAddr, map[string]string{
		LabelHerdrSpace: chosenSpaceID,
		LabelHerdrTab:   tabID,
		LabelHerdrSeen:  "0",
		LabelWhere:      chosenWhere,
	})
	return err
}

// SyncHerdrAppSpaceName updates the name of the herdr-app space matching folder
// (if present) and refreshes the "where" label of every terminal inside that space.
func SyncHerdrAppSpaceName(ctx context.Context, client LayoutClient, folder, newName string) error {
	if strings.TrimSpace(folder) == "" {
		return nil
	}
	newName = strings.TrimSpace(newName)
	storedName := newName
	if storedName == filepath.Base(filepath.Clean(folder)) {
		storedName = ""
	}

	type termWhere struct {
		addr  string
		where string
	}
	var targets []termWhere

	for retry := 0; ; retry++ {
		doc, err := client.DocGet(ctx, HerdrAppDocName)
		if err != nil {
			return err
		}
		layout, err := parseAppLayout(doc.Value)
		if err != nil {
			return nil
		}
		space := layout.folderSpace(folder)
		if space == nil {
			return nil
		}

		changed := layoutString(space["name"]) != storedName
		space["name"] = storedName
		spaceLabel := spaceTitle(space, newName)

		targets = targets[:0]
		tabs, _ := space["tabs"].([]any)
		for idx, t := range tabs {
			tm, _ := t.(map[string]any)
			if tm == nil {
				continue
			}
			tabDisplay := strings.TrimSpace(layoutString(tm["name"]))
			if tabDisplay == "" {
				tabDisplay = strconv.Itoa(idx + 1)
			}
			where := formatWhereLabel(spaceLabel, tabDisplay)
			if where == "" {
				continue
			}
			if root, ok := tm["root"].(map[string]any); ok {
				visitNodeTerminals(root, func(addr string) {
					targets = append(targets, termWhere{addr: addr, where: where})
				})
			}
		}

		if !changed {
			break
		}
		_, err = client.DocSet(ctx, HerdrAppDocName, layout.value(), doc.Version)
		if err == nil {
			break
		}
		if !IsKind(err, "conflict") || retry >= maxLayoutConflictRetries {
			return err
		}
	}

	var firstErr error
	for _, tw := range targets {
		if tw.addr == "" || tw.where == "" {
			continue
		}
		if _, err := client.TerminalLabel(ctx, tw.addr, map[string]string{LabelWhere: tw.where}); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// RemoveHerdrAppTerminal removes a single terminal block from herdr-app layout.
func RemoveHerdrAppTerminal(ctx context.Context, client LayoutClient, terminalAddr string) error {
	if terminalAddr == "" {
		return nil
	}
	return RemoveHerdrAppTerminals(ctx, client, []string{terminalAddr})
}

// RemoveHerdrAppTerminals prunes all blocks referencing terminalAddrs from
// herdr-app, collapsing 1-child non-root containers while preserving tab roots,
// dropping tabs with 0 blocks left, and dropping spaces that lost all tabs.
func RemoveHerdrAppTerminals(ctx context.Context, client LayoutClient, terminalAddrs []string) error {
	removeSet := make(map[string]bool, len(terminalAddrs))
	for _, addr := range terminalAddrs {
		if addr != "" {
			removeSet[addr] = true
		}
	}
	if len(removeSet) == 0 {
		return nil
	}

	for retry := 0; ; retry++ {
		doc, err := client.DocGet(ctx, HerdrAppDocName)
		if err != nil {
			return err
		}
		layout, err := parseAppLayout(doc.Value)
		if err != nil {
			return nil
		}
		if !layout.pruneTerminals(removeSet) {
			return nil
		}
		_, err = client.DocSet(ctx, HerdrAppDocName, layout.value(), doc.Version)
		if err == nil {
			return nil
		}
		if !IsKind(err, "conflict") || retry >= maxLayoutConflictRetries {
			return err
		}
	}
}

// PruneDeadHerdrAppTerminals sweeps dead local terminals from herdr-app.
// Inside each CAS attempt it calls DocGet FIRST and TerminalList(All: true)
// SECOND so terminals created after DocGet can never be falsely pruned.
// Remote addresses (containing "/") are never touched. On a shared core,
// mayPrune can protect listed terminals belonging to another client.
func PruneDeadHerdrAppTerminals(ctx context.Context, client LayoutListClient, mayPrune func(Terminal) bool) (int, error) {
	for retry := 0; ; retry++ {
		doc, err := client.DocGet(ctx, HerdrAppDocName)
		if err != nil {
			return 0, err
		}
		layout, err := parseAppLayout(doc.Value)
		if err != nil {
			return 0, nil
		}
		localAddrs := layout.localTerminals()
		if len(localAddrs) == 0 {
			return 0, nil
		}

		listRes, err := client.TerminalList(ctx, ListParams{All: true})
		if err != nil {
			return 0, err
		}
		keepSet := make(map[string]bool, len(listRes.Terminals))
		for _, ht := range listRes.Terminals {
			if ht.State == "live" || (ht.Keep && ht.State != "finished") || (mayPrune != nil && !mayPrune(ht)) {
				keepSet[ht.Address] = true
			}
		}

		removeSet := make(map[string]bool)
		for addr := range localAddrs {
			if !keepSet[addr] {
				removeSet[addr] = true
			}
		}
		if len(removeSet) == 0 {
			return 0, nil
		}
		if !layout.pruneTerminals(removeSet) {
			return 0, nil
		}

		_, err = client.DocSet(ctx, HerdrAppDocName, layout.value(), doc.Version)
		if err == nil {
			return len(removeSet), nil
		}
		if !IsKind(err, "conflict") || retry >= maxLayoutConflictRetries {
			return 0, err
		}
	}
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
	for _, s := range layout.spaces {
		sm := s.(map[string]any)
		tabs, _ := sm["tabs"].([]any)
		for _, t := range tabs {
			tm, _ := t.(map[string]any)
			if tm == nil {
				continue
			}
			tabName := layoutString(tm["name"])
			if root, ok := tm["root"].(map[string]any); ok {
				visitNodeTerminals(root, func(addr string) {
					out[addr] = tabName
				})
			}
		}
	}
	return out
}

// SyncHerdrAppTitle updates the tab title in Herdr App's "herdr-app" layout
// document (if present and containing terminalAddr) and refreshes the terminal's
// "where" label so Persona iOS and Herdr App reflect terminal renames immediately.
func SyncHerdrAppTitle(ctx context.Context, client LayoutClient, terminalAddr, fallbackWS, newTitle string) error {
	if terminalAddr == "" {
		return nil
	}
	newTitle = strings.TrimSpace(newTitle)
	var chosenWhere string
	updatedDoc := false

	for retry := 0; ; retry++ {
		doc, err := client.DocGet(ctx, HerdrAppDocName)
		if err != nil {
			return err
		}
		layout, err := parseAppLayout(doc.Value)
		if err != nil {
			break
		}
		space, tab, tabIdx := layout.findTerminal(terminalAddr)
		if tab == nil {
			break
		}
		tabDisplay := newTitle
		if tabDisplay == "" {
			tabDisplay = strconv.Itoa(tabIdx + 1)
		}
		chosenWhere = formatWhereLabel(spaceTitle(space, fallbackWS), tabDisplay)
		if curName, hasName := tab["name"].(string); hasName && curName == newTitle {
			updatedDoc = true
			break
		}
		tab["name"] = newTitle
		_, err = client.DocSet(ctx, HerdrAppDocName, layout.value(), doc.Version)
		if err == nil {
			updatedDoc = true
			break
		}
		if !IsKind(err, "conflict") || retry >= maxLayoutConflictRetries {
			return err
		}
	}

	if !updatedDoc {
		chosenWhere = formatWhereLabel(fallbackWS, newTitle)
	}
	if chosenWhere == "" {
		return nil
	}
	_, err := client.TerminalLabel(ctx, terminalAddr, map[string]string{
		LabelWhere: chosenWhere,
	})
	return err
}

func (l *appLayout) findTerminal(addr string) (map[string]any, map[string]any, int) {
	for _, s := range l.spaces {
		sm := s.(map[string]any)
		tabs, _ := sm["tabs"].([]any)
		for i, t := range tabs {
			tm, _ := t.(map[string]any)
			if tm == nil {
				continue
			}
			if root, ok := tm["root"].(map[string]any); ok && nodeHasTerminal(root, addr) {
				return sm, tm, i
			}
		}
	}
	return nil, nil, -1
}

func nodeHasTerminal(node map[string]any, addr string) bool {
	if content, ok := node["content"].(map[string]any); ok {
		if layoutString(content["terminal"]) == addr {
			return true
		}
	}
	if children, ok := node["children"].([]any); ok {
		for _, child := range children {
			if cm, ok := child.(map[string]any); ok && nodeHasTerminal(cm, addr) {
				return true
			}
		}
	}
	return false
}

func visitNodeTerminals(node map[string]any, fn func(addr string)) {
	if content, ok := node["content"].(map[string]any); ok {
		if addr := layoutString(content["terminal"]); addr != "" {
			fn(addr)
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

func (l *appLayout) localTerminals() map[string]bool {
	out := make(map[string]bool)
	for _, s := range l.spaces {
		sm := s.(map[string]any)
		tabs, _ := sm["tabs"].([]any)
		for _, t := range tabs {
			tm, _ := t.(map[string]any)
			if tm == nil {
				continue
			}
			if root, ok := tm["root"].(map[string]any); ok {
				visitNodeTerminals(root, func(addr string) {
					if !strings.Contains(addr, "/") {
						out[addr] = true
					}
				})
			}
		}
	}
	return out
}

func (l *appLayout) pruneTerminals(removeSet map[string]bool) bool {
	anyChanged := false
	keptSpaces := make([]any, 0, len(l.spaces))
	for _, s := range l.spaces {
		sm := s.(map[string]any)
		tabs, _ := sm["tabs"].([]any)
		hadTabs := len(tabs) > 0
		keptTabs := make([]any, 0, len(tabs))
		spaceChanged := false
		for _, t := range tabs {
			tm, _ := t.(map[string]any)
			if tm == nil {
				keptTabs = append(keptTabs, t)
				continue
			}
			root, ok := tm["root"].(map[string]any)
			if !ok {
				keptTabs = append(keptTabs, t)
				continue
			}
			nextRoot, changed := pruneLayoutNode(root, removeSet, true)
			if !changed {
				keptTabs = append(keptTabs, tm)
				continue
			}
			spaceChanged = true
			if nextRoot == nil || !nodeHasAnyBlock(nextRoot) {
				// 0 blocks left in this tab: drop the tab.
				continue
			}
			// Preserve tab["root"] as a valid container with id == tabID.
			if tabID := layoutString(tm["id"]); tabID != "" {
				nextRoot["id"] = tabID
			}
			tm["root"] = nextRoot
			keptTabs = append(keptTabs, tm)
		}
		if spaceChanged {
			anyChanged = true
			sm["tabs"] = keptTabs
			if hadTabs && len(keptTabs) == 0 {
				// All tabs in this space were pruned: drop the space.
				continue
			}
		}
		keptSpaces = append(keptSpaces, sm)
	}
	if anyChanged {
		l.spaces = keptSpaces
	}
	return anyChanged
}

func pruneLayoutNode(node map[string]any, removeSet map[string]bool, isRoot bool) (map[string]any, bool) {
	if content, ok := node["content"].(map[string]any); ok {
		if addr := layoutString(content["terminal"]); addr != "" && removeSet[addr] {
			return nil, true
		}
		return node, false
	}
	children, ok := node["children"].([]any)
	if !ok {
		return node, false
	}
	changed := false
	kept := make([]any, 0, len(children))
	for _, child := range children {
		cm, ok := child.(map[string]any)
		if !ok {
			kept = append(kept, child)
			continue
		}
		next, c := pruneLayoutNode(cm, removeSet, false)
		if c {
			changed = true
		}
		if next != nil {
			kept = append(kept, next)
		}
	}
	if !changed {
		return node, false
	}
	if len(kept) == 0 {
		return nil, true
	}
	nodeType := layoutString(node["type"])
	if !isRoot && len(kept) == 1 && (nodeType == "row" || nodeType == "column") {
		if only, ok := kept[0].(map[string]any); ok {
			return only, true
		}
	}
	node["children"] = kept
	return node, true
}

func nodeHasAnyBlock(node map[string]any) bool {
	if node == nil {
		return false
	}
	if layoutString(node["type"]) == "block" {
		return true
	}
	if _, ok := node["content"].(map[string]any); ok {
		return true
	}
	if children, ok := node["children"].([]any); ok {
		for _, child := range children {
			if cm, ok := child.(map[string]any); ok && nodeHasAnyBlock(cm) {
				return true
			}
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

func addLayoutTab(space map[string]any, tabID, blockID, tabName, terminalAddr string) {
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
	space["tabs"] = append(space["tabs"].([]any), tab)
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
