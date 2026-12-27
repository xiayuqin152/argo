package browser

import (
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"loom/internal/statefile"
)

const MaxAuditEvents = 2000

// AuditEvent contains identifiers and an origin only. Never add command args,
// page titles, URLs, download names, or host reply payloads to this type.
type AuditEvent struct {
	ID       string    `json:"id"`
	HostID   string    `json:"hostID"`
	Epoch    string    `json:"epoch"`
	WS       string    `json:"ws"`
	Run      string    `json:"run,omitempty"`
	Terminal string    `json:"terminal,omitempty"`
	Tab      string    `json:"tab,omitempty"`
	Action   string    `json:"action"`
	Origin   string    `json:"origin,omitempty"`
	At       time.Time `json:"at"`
}

type auditFile struct {
	Version int          `json:"version"`
	Items   []AuditEvent `json:"items"`
}

// This new kind has no predecessor. Earlier releases do not open audit.json;
// their tabs.json writeback cannot discard browser audit history.
var auditKind = statefile.Register(statefile.Kind{
	Text: statefile.NoText, Name: "browser-audit", Class: "browser", Label: "浏览器活动审计",
	Root: statefile.StateRoot, Glob: "browser/audit.json", Current: 1,
})

var auditHostID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// auditOrigin builds a new URL from the scheme and host. In particular,
// userinfo, path, query and fragment never reach the persisted audit type.
func auditOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Hostname() == "" || len(u.Host) > 512 {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	return (&url.URL{Scheme: scheme, Host: strings.ToLower(u.Host)}).String()
}

func (h *Hub) loadAudit() error {
	path := filepath.Join(h.layout.State, "audit.json")
	doc, err := auditKind.Load(path)
	if err != nil {
		return err
	}
	h.auditWarning = doc.Warning
	if doc.Data == nil {
		return nil
	}
	var f auditFile
	if err := json.Unmarshal(doc.Data, &f); err != nil {
		w, rerr := auditKind.Reject(path, doc, err)
		if rerr != nil {
			return fmt.Errorf("browser audit: %w", rerr)
		}
		h.auditWarning = w
		return nil
	}
	h.audit = trimAuditEvents(f.Items, "", "", MaxAuditEvents)
	return nil
}

// trimAuditEvents enforces maxEvents while preventing reconnect-only lifecycle
// churn (completed epochs containing exclusively global ws="*" grant/revoke
// events and zero tab/run activity) from evicting real browsing audit history.
func trimAuditEvents(items []AuditEvent, liveHostID, liveEpoch string, maxEvents int) []AuditEvent {
	if len(items) <= maxEvents {
		return slices.Clone(items)
	}
	type epochKey struct{ hostID, epoch string }
	live := epochKey{liveHostID, liveEpoch}
	onlyLifecycle := map[epochKey]bool{}
	var order []epochKey
	for _, e := range items {
		if e.HostID == "" || e.Epoch == "" {
			continue
		}
		k := epochKey{e.HostID, e.Epoch}
		if k == live {
			continue
		}
		isPureLifecycle := e.WS == AllWorkspaces && e.Tab == "" && e.Run == "" && (e.Action == "grant" || e.Action == "revoke")
		if _, seen := onlyLifecycle[k]; !seen {
			order = append(order, k)
			onlyLifecycle[k] = isPureLifecycle
		} else if !isPureLifecycle {
			onlyLifecycle[k] = false
		}
	}
	excess := len(items) - maxEvents
	dropEpochs := map[epochKey]bool{}
	if excess > 0 && len(order) > 0 {
		counts := map[epochKey]int{}
		for _, e := range items {
			k := epochKey{e.HostID, e.Epoch}
			if onlyLifecycle[k] {
				counts[k]++
			}
		}
		dropped := 0
		for _, k := range order {
			if !onlyLifecycle[k] {
				continue
			}
			dropEpochs[k] = true
			dropped += counts[k]
			if dropped >= excess {
				break
			}
		}
	}
	var filtered []AuditEvent
	if len(dropEpochs) == 0 {
		filtered = slices.Clone(items)
	} else {
		filtered = make([]AuditEvent, 0, len(items))
		for _, e := range items {
			if dropEpochs[epochKey{e.HostID, e.Epoch}] {
				continue
			}
			filtered = append(filtered, e)
		}
	}
	if len(filtered) > maxEvents {
		filtered = slices.Clone(filtered[len(filtered)-maxEvents:])
	}
	return filtered
}

// AuditEvents is the read source of /api/activity, including ended runs and
// previous connections. The caller never receives the Hub's mutable slice.
func (h *Hub) AuditEvents(from, to time.Time) ([]AuditEvent, error) {
	h.mu.Lock()
	for h.auditDirtySeq > h.auditFlushedSeq {
		h.mu.Unlock()
		h.flushAudit()
		h.mu.Lock()
	}
	defer h.mu.Unlock()
	if h.auditErr != nil {
		return nil, h.auditErr
	}
	out := make([]AuditEvent, 0, len(h.audit))
	for _, e := range h.audit {
		if !e.At.Before(from) && !e.At.After(to) {
			out = append(out, e)
		}
	}
	return out, nil
}

func (h *Hub) AuditWarning() *statefile.Warning { return h.auditWarning }

func (h *Hub) newAuditLocked(hs *host, c Caller, tab, action, rawURL string) AuditEvent {
	hs.auditSeq++
	return AuditEvent{
		ID:     hs.hostID + "/" + hs.epoch + "/" + strconv.FormatUint(hs.auditSeq, 10),
		HostID: hs.hostID, Epoch: hs.epoch, WS: c.WS, Run: c.Run, Terminal: c.Terminal,
		Tab: tab, Action: action, Origin: auditOrigin(rawURL), At: h.now().UTC(),
	}
}

// appendAuditLocked accepts only the live, ready native browser connection.
// All event content is constructed from server-checked transitions, never from
// an Agent-supplied JSON event. Disk persistence is coalesced outside h.mu via
// flushAudit (serialized by auditSaveMu).
func (h *Hub) appendAuditLocked(hs *host, events ...AuditEvent) {
	if hs == nil || h.host != hs || !hs.ready || hs.hostID == "" || len(events) == 0 {
		return
	}
	combined := make([]AuditEvent, len(h.audit)+len(events))
	copy(combined, h.audit)
	copy(combined[len(h.audit):], events)
	h.audit = trimAuditEvents(combined, hs.hostID, hs.epoch, MaxAuditEvents)
	h.auditDirtySeq++
}

func (h *Hub) flushAudit() {
	h.auditSaveMu.Lock()
	defer h.auditSaveMu.Unlock()

	h.mu.Lock()
	seq := h.auditDirtySeq
	if seq <= h.auditFlushedSeq {
		h.mu.Unlock()
		return
	}
	items := h.audit
	stateDir := h.layout.State
	h.mu.Unlock()

	if stateDir == "" {
		h.mu.Lock()
		if seq > h.auditFlushedSeq {
			h.auditFlushedSeq = seq
		}
		h.mu.Unlock()
		return
	}
	err := auditKind.Write(filepath.Join(stateDir, "audit.json"), auditFile{Version: 1, Items: items})
	h.mu.Lock()
	if err != nil {
		h.auditErr = fmt.Errorf("浏览器审计写入失败：%w", err)
		log.Print(h.auditErr)
	} else {
		h.auditErr = nil
	}
	if seq > h.auditFlushedSeq {
		h.auditFlushedSeq = seq
	}
	h.mu.Unlock()
}

func (h *Hub) auditLocked(hs *host, c Caller, tab, action, rawURL string) {
	if hs != nil && h.host == hs && hs.ready && hs.hostID != "" {
		h.appendAuditLocked(hs, h.newAuditLocked(hs, c, tab, action, rawURL))
	}
}

type catalogAudit struct {
	revision uint64
	event    AuditEvent
}

// User-only page handoffs and metadata-only reuse are queued after their
// catalog save, then written by the current Mac's catalogApplied receipt.
// The queue belongs to the connection, so replacement drops old receipts.
func (h *Hub) queueCatalogAuditLocked(c Caller, t *Tab, action string) {
	hs := h.host
	if hs == nil || !hs.ready || hs.hostID == "" {
		return
	}
	hs.catalogAudit = append(hs.catalogAudit, catalogAudit{h.state.Revision, h.newAuditLocked(hs, c, t.ID, action, t.URL)})
	if len(hs.catalogAudit) > MaxAuditEvents {
		hs.catalogAudit = slices.Clone(hs.catalogAudit[len(hs.catalogAudit)-MaxAuditEvents:])
	}
}

func (h *Hub) handleCatalogApplied(hs *host, m hostMessage) {
	h.mu.Lock()
	if h.host != hs || !hs.ready || hs.hostID == "" || m.HostID != hs.hostID || m.Revision > h.state.Revision {
		h.mu.Unlock()
		return
	}
	var accepted []AuditEvent
	kept := hs.catalogAudit[:0]
	for _, pending := range hs.catalogAudit {
		if pending.revision <= m.Revision {
			accepted = append(accepted, pending.event)
		} else {
			kept = append(kept, pending)
		}
	}
	h.appendAuditLocked(hs, accepted...)
	hs.catalogAudit = kept
	h.mu.Unlock()
	if len(accepted) > 0 {
		h.flushAudit()
	}
}

func (h *Hub) tabAuditCallerLocked(t *Tab) Caller {
	c := Caller{WS: t.WS}
	if run, ok := strings.CutPrefix(t.Owner, "agent:"); ok {
		c.Run = run
	}
	if g := h.groupLocked(t.Group); g != nil {
		c.Terminal = g.Terminal
	}
	return c
}

func (h *Hub) auditTakeoverLocked(hs *host, t *Tab, active bool) {
	if hs == nil || h.host != hs || !hs.ready || hs.hostID == "" {
		return
	}
	action := "release"
	if active {
		action = "takeover"
	}
	owner := h.tabAuditCallerLocked(t)
	var batch []AuditEvent
	if owner.Run != "" || len(t.GrantedRuns) == 0 {
		batch = append(batch, h.newAuditLocked(hs, owner, t.ID, action, t.URL))
	}
	for _, run := range t.GrantedRuns {
		if run != owner.Run {
			batch = append(batch, h.newAuditLocked(hs, Caller{WS: t.WS, Run: run}, t.ID, action, t.URL))
		}
	}
	h.appendAuditLocked(hs, batch...)
}

type auditDownload struct{ key, action string }

func (h *Hub) auditDownloadLocked(hs *host, t *Tab, m hostMessage) {
	id := stringID(m.ID)
	if !downloadID.MatchString(id) {
		return
	}
	action := map[string]string{"inProgress": "download_start", "completed": "download_complete", "failed": "download_failed", "canceled": "download_cancel"}[m.State]
	if action == "" {
		return
	}
	// Progress ticks carry no new audit fact. The retained event IDs include
	// host+epoch+tab, so identical native download IDs on other hosts differ.
	key := t.ID + "/" + id
	for i, previous := range hs.auditDownloads {
		if previous.key != key {
			continue
		}
		if previous.action == action || previous.action != "download_start" {
			return // duplicate progress or a download that already ended
		}
		hs.auditDownloads[i].action = action
		h.auditLocked(hs, h.tabAuditCallerLocked(t), t.ID, action, t.URL)
		return
	}
	hs.auditDownloads = append(hs.auditDownloads, auditDownload{key, action})
	if len(hs.auditDownloads) > MaxAuditEvents {
		hs.auditDownloads = slices.Clone(hs.auditDownloads[len(hs.auditDownloads)-MaxAuditEvents:])
	}
	h.auditLocked(hs, h.tabAuditCallerLocked(t), t.ID, action, t.URL)
}
