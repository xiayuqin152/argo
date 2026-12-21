package server

// A resumed terminal links to original read-only handoffs and uncertain PTY
// input. The original item, attempt and target never enter the new send queue.
import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

type nativeHistorySource struct {
	SourceRun     string                `json:"sourceRun"`
	Target        terminalAgentIdentity `json:"target"`
	NativeHistory int                   `json:"nativeHistory"`
}

var errNativeSourcesUnreadable = errors.New("部分续接前交接记录暂不可读，请修复来源后刷新")

// loadReadOnlyTeamsFor is providers.LoadReadOnlyTeamsFor; replaceable in tests
// to verify ReadOnlyTeams caching across repeated GET /api/agents requests.
var loadReadOnlyTeamsFor = providers.LoadReadOnlyTeamsFor

const readOnlyTeamsCacheTTL = 5 * time.Second

type readOnlyTeamsKey struct {
	root   string
	ws     string
	engine string
}

type runTeamFileStamps struct {
	manifest fileStamp
	binding  fileStamp
}

type cachedReadOnlyTeams struct {
	teams        *providers.ReadOnlyTeams
	rootStamp    fileStamp
	loadedAt     time.Time
	memberStamps map[string]runTeamFileStamps
}

func (h *queueHub) invalidateTeamsCache() {
	if h == nil {
		return
	}
	h.teamsMu.Lock()
	clear(h.teamsCache)
	h.teamsMu.Unlock()
}

func readRunTeamStamps(root, id string) runTeamFileStamps {
	dir := filepath.Join(root, id)
	return runTeamFileStamps{
		manifest: statAnyStamp(filepath.Join(dir, "manifest.json")),
		binding:  statAnyStamp(filepath.Join(dir, "binding.json")),
	}
}

func (h *queueHub) loadOrGetReadOnlyTeams(ctx context.Context, ws, engine string, m model.Manifest) (*providers.ReadOnlyTeams, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root, rerr := store.Root()
	if rerr != nil {
		return loadReadOnlyTeamsFor(ctx, ws, engine)
	}
	key := readOnlyTeamsKey{root: root, ws: ws, engine: engine}
	curRoot := statAnyStamp(root)

	h.teamsMu.Lock()
	ent := h.teamsCache[key]
	h.teamsMu.Unlock()

	if ent != nil && curRoot.ok && curRoot == ent.rootStamp && time.Since(ent.loadedAt) < readOnlyTeamsCacheTTL {
		if runs, unreadable, ok := ent.teams.RunsFor(m); ok && !unreadable {
			valid := true
			// Validate the manifest and binding stamps of every run in m's team
			// chain and any previously observed member directories so direct disk
			// edits, faults, and repairs invalidate immediately.
			for id := range runs {
				if _, tracked := ent.memberStamps[id]; !tracked {
					valid = false
					break
				}
			}
			if valid {
				for id, want := range ent.memberStamps {
					if readRunTeamStamps(root, id) != want {
						valid = false
						break
					}
				}
			}
			if valid {
				h.teamsCacheHits.Add(1)
				return ent.teams, nil
			}
		}
	}

	loaded, err := loadReadOnlyTeamsFor(ctx, ws, engine)
	if cancel := ctx.Err(); cancel != nil {
		return nil, cancel
	}
	if err != nil {
		return nil, err
	}
	postRoot := statAnyStamp(root)
	if postRoot.ok && postRoot == curRoot {
		if runs, unreadable, ok := loaded.RunsFor(m); ok && !unreadable {
			stamps := make(map[string]runTeamFileStamps, len(runs))
			for id := range runs {
				stamps[id] = readRunTeamStamps(root, id)
			}
			if m.TeamID != "" && m.TeamID != m.ID {
				if _, already := stamps[m.TeamID]; !already {
					stamps[m.TeamID] = readRunTeamStamps(root, m.TeamID)
				}
			}
			if entries, derr := os.ReadDir(root); derr == nil {
				for _, de := range entries {
					if !de.IsDir() {
						continue
					}
					id := de.Name()
					if _, already := stamps[id]; already || len(stamps) >= 64 {
						continue
					}
					if _, hasManifest := loaded.Manifest(id); !hasManifest {
						if !statAnyStamp(filepath.Join(root, id, "manifest.json")).ok {
							stamps[id] = readRunTeamStamps(root, id)
						}
					}
				}
			}
			if ent != nil {
				for id := range ent.memberStamps {
					if _, already := stamps[id]; !already && len(stamps) < 64 {
						if statAnyStamp(filepath.Join(root, id)).ok {
							stamps[id] = readRunTeamStamps(root, id)
						}
					}
				}
			}
			h.teamsMu.Lock()
			if h.teamsCache == nil || len(h.teamsCache) > 64 {
				h.teamsCache = map[readOnlyTeamsKey]*cachedReadOnlyTeams{}
			}
			h.teamsCache[key] = &cachedReadOnlyTeams{
				teams:        loaded,
				rootStamp:    postRoot,
				loadedAt:     time.Now(),
				memberStamps: stamps,
			}
			h.teamsMu.Unlock()
		}
	}
	return loaded, nil
}

// No caller queue/run/submit lock is held. Inspect one original queue at a
// time; taking predecessor locks from a locked queue view reverses adopt's
// source-before-destination order.
func (h *queueHub) nativeHistorySources(ctx context.Context, run string) ([]nativeHistorySource, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m, err := store.ManifestReadOnly(run)
	if err != nil {
		return nil, err
	}
	if !m.Resume {
		return nil, nil
	}
	origin, binding := managedBinding(m)
	if !origin.Valid() || providers.RunSessionHomeFor(m, binding) == "" {
		return nil, nil
	}
	teamsCache, err := h.loadOrGetReadOnlyTeams(ctx, m.WorkspaceID, m.Profile.Engine, m)
	if cancel := ctx.Err(); cancel != nil {
		return nil, cancel
	}
	if err != nil {
		return nil, errNativeSourcesUnreadable
	}
	return h.nativeHistorySourcesForManifest(ctx, m, m.WorkspaceID, &teamsCache)
}

func (h *queueHub) nativeHistorySourcesFrom(ctx context.Context, run string, teamsCache **providers.ReadOnlyTeams) ([]nativeHistorySource, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m, err := store.ManifestReadOnly(run)
	if err != nil {
		return nil, err
	}
	return h.nativeHistorySourcesForManifest(ctx, m, "", teamsCache)
}

func (h *queueHub) nativeHistorySourcesForManifest(ctx context.Context, m model.Manifest, wsFilter string, teamsCache **providers.ReadOnlyTeams) ([]nativeHistorySource, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	run := m.ID
	if !m.Resume {
		return nil, nil
	}
	origin, binding := managedBinding(m)
	home := providers.RunSessionHomeFor(m, binding)
	if !origin.Valid() || home == "" {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var teams *providers.ReadOnlyTeams
	if teamsCache != nil {
		if *teamsCache == nil {
			loaded, err := h.loadOrGetReadOnlyTeams(ctx, wsFilter, "", m)
			if cancel := ctx.Err(); cancel != nil {
				return nil, cancel
			}
			if err != nil {
				return nil, errNativeSourcesUnreadable
			}
			*teamsCache = loaded
		}
		teams = *teamsCache
	}
	runs, unreadable, ok := teams.RunsFor(m)
	if !ok {
		var err error
		runs, unreadable, err = providers.TeamRunsWithDiagnostics(run)
		if cancel := ctx.Err(); cancel != nil {
			return nil, cancel
		}
		if err != nil {
			return nil, errNativeSourcesUnreadable
		}
	}
	sources := []nativeHistorySource{}
	for id := range runs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if id == run {
			continue
		}
		previous, found := teams.Manifest(id)
		if !found {
			var err error
			previous, err = store.ManifestReadOnly(id)
			if cancel := ctx.Err(); cancel != nil {
				return nil, cancel
			}
			if err != nil {
				unreadable = true
				continue
			}
		}
		if previous.WorkspaceID != m.WorkspaceID || previous.Profile.Engine != origin.Engine || !previous.Created.Before(m.Created) {
			continue
		}
		h.mu.Lock()
		_, loaded := h.runs[id]
		h.mu.Unlock()
		var items []queueItem
		if !loaded {
			if path, perr := sessionQueuePath(id); perr == nil {
				if _, serr := os.Stat(path); errors.Is(serr, os.ErrNotExist) {
					continue
				}
			}
			// Read closed predecessor session queue transiently without
			// inserting into h.runs (which would wake deliverAll every 1s
			// to evict it and force /api/agents to reload it again).
			var tmp runQueue
			if lerr := tmp.loadSession(id); lerr != nil {
				if cancel := ctx.Err(); cancel != nil {
					return nil, cancel
				}
				unreadable = true
				continue
			}
			items = tmp.doc.Items
		} else {
			q, err := h.getContext(ctx, id)
			if err != nil {
				if cancel := ctx.Err(); cancel != nil {
					return nil, cancel
				}
				unreadable = true
				continue
			}
			if err := q.mu.LockContext(ctx); err != nil {
				h.releaseContext(ctx, id, q)
				return nil, err
			}
			items = slices.Clone(q.doc.Items)
			q.mu.Unlock()
			h.releaseContext(ctx, id, q)
		}
		byTarget := map[terminalAgentIdentity]int{}
		for _, it := range items {
			if ctx.Err() != nil {
				break
			}
			if it.Target == nil || !it.Target.Valid() || it.Target.Run != id || it.Target.Engine != origin.Engine || it.Target.Session != origin.Session {
				continue
			}
			itemHome := ""
			if it.Native != nil {
				itemHome = it.Native.home
			} else if it.DeliveryUnknown != "" && filepath.IsAbs(m.NativeHome) {
				itemHome = it.targetHome
				// Legacy PTY receipts predate the per-message home. Only
				// captured launch homes can link them to a resumed queue.
				if itemHome == "" && filepath.IsAbs(previous.NativeHome) {
					itemHome = previous.NativeHome
				}
			}
			if itemHome != "" && providers.SameSessionDir(itemHome, home) {
				byTarget[*it.Target]++
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for target, count := range byTarget {
			sources = append(sources, nativeHistorySource{SourceRun: id, Target: target, NativeHistory: count})
		}
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].SourceRun < sources[j].SourceRun })
	if unreadable {
		return sources, errNativeSourcesUnreadable
	}
	return sources, nil
}

func (s *Server) writeQueueResponse(w http.ResponseWriter, r *http.Request, run string, value any) {
	sources, err := s.queue.nativeHistorySources(r.Context(), run)
	if r.Context().Err() != nil {
		return // idempotency must not cache an empty success after cancellation
	}
	if err != nil && !errors.Is(err, errNativeSourcesUnreadable) {
		queueFail(w, err)
		return
	}
	decorate := func(v queueView) queueView {
		v.NativeSources = sources
		if err != nil {
			v.NativeSourcesError = errNativeSourcesUnreadable.Error()
		}
		for _, source := range sources {
			v.NativeHistory += source.NativeHistory
		}
		return v
	}
	switch v := value.(type) {
	case queueView:
		value = decorate(v)
	case DeliverResult:
		v.Queue = decorate(v.Queue)
		value = v
	}
	writeQueueJSON(w, http.StatusOK, value)
}
