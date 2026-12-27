package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/sessions"
)

const (
	sessionCleanupBatch     = 25
	sessionCleanupPlanMax   = 20000
	sessionCleanupPlanLimit = 8
	sessionCleanupPlanTTL   = 30 * time.Minute
)

type sessionCleanupPlanEntry struct {
	Engine  string    `json:"engine"`
	ID      string    `json:"id"`
	Path    string    `json:"path"`
	Size    int64     `json:"size"`
	Updated time.Time `json:"updated"`
	Error   string    `json:"error,omitempty"`

	fingerprint sessions.RecordFingerprint
	session     sessions.Session
}

type sessionCleanupPlan struct {
	ID         string
	Generation uint64
	Created    time.Time
	Entries    []sessionCleanupPlanEntry
	TotalBytes int64
	byID       map[string]int
}

func (s *Server) createSessionCleanupPlan(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if err := validateVaultQuery(q); err != nil {
		fail(w, err)
		return
	}
	endFilter := q.Get("end")
	cutoff, err := vaultCutoff(q, time.Now())
	if err != nil {
		fail(w, err)
		return
	}
	taskScope, err := s.vaultTaskScope(q)
	if err != nil {
		fail(w, err)
		return
	}
	s.addProfileHomes()
	s.sessions.Refresh(s.ctx, false)
	list, status := s.sessions.Snapshot()
	gen := s.sessions.SnapshotGeneration()
	if status.Scanning || gen == 0 {
		writeError(w, http.StatusConflict, errors.New("会话索引正在更新，请完成后重新生成清理计划"))
		return
	}
	attribution, err := s.vaultDecorator().index()
	if err != nil {
		fail(w, err)
		return
	}
	runs, err := newestRunsBySession()
	if err != nil {
		fail(w, err)
		return
	}
	rows := s.attributedVaultRows(attribution, list, runs)
	favorites, err := s.sessions.Favorites()
	if err != nil {
		fail(w, err)
		return
	}
	query := strings.TrimSpace(q.Get("q"))
	body := q.Get("body") == "1" && query != ""
	filter := newVaultFilter(q, !body, cutoff)
	capHint := len(rows)
	if filter.selective() || taskScope != nil || endFilter != "" {
		capHint = min(len(rows), 64)
	}
	var homes canonicalHomes
	var live *liveSessionSet
	filtered := make([]vaultRow, 0, capHint)
	for _, row := range rows {
		if !vaultMatches(row, filter) || (taskScope != nil && taskScope.context(row.CWD) == "") {
			continue
		}
		if filter.favorites {
			row.Source = sessions.SessionSource(row.Session)
			row.Favorite = favorites.ContainsSource(row.Source)
			if !row.Favorite {
				continue
			}
		}
		if endFilter != "" {
			ok, err := s.vaultMatchesEnd(&row, endFilter, runs, &homes, &live)
			if err != nil {
				fail(w, err)
				return
			}
			if !ok {
				continue
			}
		}
		filtered = append(filtered, row)
	}
	if body {
		if !filter.favorites {
			decorateVaultFavorites(filtered, favorites)
		}
		filtered, err = s.cleanupBodyMatches(r.Context(), query, filtered)
		if err != nil {
			fail(w, err)
			return
		}
		after := s.sessions.SnapshotGeneration()
		if after != gen {
			writeError(w, http.StatusConflict, errors.New("会话索引在正文搜索期间已变化，请重新生成清理计划"))
			return
		}
	}
	if endFilter != "" {
		sort.Slice(filtered, func(i, j int) bool { return vaultEndedLess(filtered[i], filtered[j]) })
	}
	if len(filtered) > sessionCleanupPlanMax {
		writeError(w, http.StatusBadRequest, fmt.Errorf("匹配到 %d 个会话，超过单个计划 %d 条上限，请缩小范围", len(filtered), sessionCleanupPlanMax))
		return
	}
	plan := &sessionCleanupPlan{Generation: gen, Created: time.Now().UTC(), Entries: make([]sessionCleanupPlanEntry, 0, len(filtered)), byID: map[string]int{}}
	for _, row := range filtered {
		if _, duplicate := plan.byID[sessionTitleKey(row.Engine, row.ID)]; duplicate {
			fail(w, invalid("会话 %s/%s 有多个物理来源，批量清理只允许唯一来源的会话", row.Engine, row.ID))
			return
		}
		entry := sessionCleanupPlanEntry{Engine: row.Engine, ID: row.ID, Path: row.Transcript, Updated: row.Updated, session: sessions.Session{Engine: row.Engine, ID: row.ID, Home: row.Home, Transcript: row.Transcript}}
		fp, inspectErr := sessions.InspectRecord(row.Session)
		if inspectErr != nil {
			entry.Error = inspectErr.Error()
			if st, statErr := os.Lstat(row.Transcript); statErr == nil {
				entry.Size = st.Size()
			}
		} else {
			entry.fingerprint = fp
			entry.Path, entry.Size = fp.Path, fp.Size
		}
		plan.byID[sessionTitleKey(entry.Engine, entry.ID)] = len(plan.Entries)
		plan.Entries = append(plan.Entries, entry)
		plan.TotalBytes += entry.Size
	}
	plan.ID, err = newSessionCleanupPlanID()
	if err != nil {
		fail(w, err)
		return
	}
	s.storeSessionCleanupPlan(plan)
	writeJSON(w, http.StatusOK, map[string]any{"plan": plan.ID, "generation": plan.Generation, "created": plan.Created, "total": len(plan.Entries), "totalBytes": plan.TotalBytes, "entries": plan.Entries})
}

func (s *Server) cleanupBodyMatches(ctx context.Context, query string, rows []vaultRow) ([]vaultRow, error) {
	if s.RG == nil || s.RG() == "" {
		return nil, errors.New("正文清理计划需要 ripgrep（rg）")
	}
	select {
	case s.sessionSearchSlots <- struct{}{}:
		defer func() { <-s.sessionSearchSlots }()
	default:
		return nil, invalid("正在进行的会话搜索过多，请稍后重试")
	}
	byID := make(map[string]int, len(rows))
	for i := range rows {
		byID[rows[i].Source] = i
	}
	searchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	result, err := s.sessions.Search(searchCtx, sessions.SearchOptions{Query: query, Cached: true, RG: s.RG(), IdentitiesOnly: true, Include: func(sess sessions.Session) bool { _, ok := byID[sessions.SessionSource(sess)]; return ok }})
	if err != nil {
		return nil, err
	}
	if result.Truncated {
		return nil, invalid("正文搜索达到时间上限，未生成部分清理计划，请缩小范围")
	}
	out := make([]vaultRow, 0, len(result.Sessions))
	for _, hit := range result.Sessions {
		if idx, ok := byID[hit.Source]; ok {
			out = append(out, rows[idx])
		}
	}
	return out, nil
}

func newSessionCleanupPlanID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func (s *Server) storeSessionCleanupPlan(plan *sessionCleanupPlan) {
	s.sessionCleanupMu.Lock()
	defer s.sessionCleanupMu.Unlock()
	if s.sessionCleanupPlans == nil {
		s.sessionCleanupPlans = map[string]*sessionCleanupPlan{}
	}
	cutoff := time.Now().Add(-sessionCleanupPlanTTL)
	for id, old := range s.sessionCleanupPlans {
		if old.Created.Before(cutoff) {
			delete(s.sessionCleanupPlans, id)
		}
	}
	for len(s.sessionCleanupPlans) >= sessionCleanupPlanLimit {
		var oldest string
		for id, old := range s.sessionCleanupPlans {
			if oldest == "" || old.Created.Before(s.sessionCleanupPlans[oldest].Created) {
				oldest = id
			}
		}
		delete(s.sessionCleanupPlans, oldest)
	}
	s.sessionCleanupPlans[plan.ID] = plan
}

func (s *Server) sessionCleanupPlan(id string) (*sessionCleanupPlan, error) {
	s.sessionCleanupMu.Lock()
	defer s.sessionCleanupMu.Unlock()
	plan := s.sessionCleanupPlans[id]
	if plan == nil || time.Since(plan.Created) > sessionCleanupPlanTTL {
		if plan != nil {
			delete(s.sessionCleanupPlans, id)
		}
		return nil, os.ErrNotExist
	}
	return plan, nil
}

type sessionCleanupResult struct {
	Engine string `json:"engine"`
	ID     string `json:"id"`
	Path   string `json:"path"`
	Trash  string `json:"trash,omitempty"`
	Error  string `json:"error,omitempty"`
}

func (s *Server) executeSessionCleanupPlan(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Generation uint64 `json:"generation"`
		Confirm    bool   `json:"confirm"`
		Items      []struct {
			Engine string `json:"engine"`
			ID     string `json:"id"`
		} `json:"items"`
	}
	if err := decode(r, 64*1024, &body); err != nil {
		fail(w, err)
		return
	}
	if !body.Confirm || len(body.Items) == 0 || len(body.Items) > sessionCleanupBatch {
		fail(w, invalid("批量清理需要 confirm:true 和 1–%d 个精确会话", sessionCleanupBatch))
		return
	}
	plan, err := s.sessionCleanupPlan(r.PathValue("plan"))
	if err != nil {
		fail(w, fmt.Errorf("清理计划不存在或已过期，请重新生成：%w", err))
		return
	}
	if body.Generation != plan.Generation {
		fail(w, invalid("清理计划 generation 不匹配，请重新打开同一份计划"))
		return
	}
	selected := make([]sessionCleanupPlanEntry, 0, len(body.Items))
	seen := map[string]bool{}
	for _, item := range body.Items {
		key := sessionTitleKey(item.Engine, item.ID)
		index, ok := plan.byID[key]
		if !ok || seen[key] {
			fail(w, invalid("会话 %s/%s 不在计划中或重复，未执行任何项目", item.Engine, item.ID))
			return
		}
		seen[key] = true
		selected = append(selected, plan.Entries[index])
	}
	results := make([]sessionCleanupResult, 0, len(selected))
	deleted, failed := 0, 0
	for _, entry := range selected {
		if err := r.Context().Err(); err != nil {
			fail(w, err)
			return
		}
		result := sessionCleanupResult{Engine: entry.Engine, ID: entry.ID, Path: entry.Path, Error: entry.Error}
		if result.Error == "" {
			var trash sessions.TrashEntry
			trash, err = s.sessions.DeletePlanned(r.Context(), entry.Engine, entry.ID, entry.fingerprint, s.sessionDeleteGuard(entry.session))
			if err != nil {
				result.Error = err.Error()
				if errors.Is(err, providers.ErrTaskSessionBusy) {
					result.Error = providers.SessionBusyMessage(err)
				}
			} else {
				result.Trash = trash.Token
			}
		}
		if result.Error != "" {
			failed++
		} else {
			deleted++
		}
		results = append(results, result)
	}
	writeJSON(w, http.StatusOK, map[string]any{"generation": plan.Generation, "deleted": deleted, "failed": failed, "results": results})
}
