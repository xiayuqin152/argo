package server

// A resumed terminal links to original read-only handoffs and uncertain PTY
// input. The original item, attempt and target never enter the new send queue.
import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/paths"
)

type nativeHistorySource struct {
	SourceRun     string                `json:"sourceRun"`
	Target        terminalAgentIdentity `json:"target"`
	NativeHistory int                   `json:"nativeHistory"`
}

var errNativeSourcesUnreadable = errors.New("部分续接前交接记录暂不可读，请修复来源后刷新")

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
	origin, home := managedOrigin(m), providers.NativeHome(m)
	if !origin.Valid() || home == "" {
		return nil, nil
	}
	teamsCache, err := providers.LoadReadOnlyTeamsFor(ctx, m.WorkspaceID, m.Profile.Engine)
	if cancel := ctx.Err(); cancel != nil {
		return nil, cancel
	}
	if err != nil {
		return nil, errNativeSourcesUnreadable
	}
	return h.nativeHistorySourcesFrom(ctx, run, &teamsCache)
}

func (h *queueHub) nativeHistorySourcesFrom(ctx context.Context, run string, teamsCache **providers.ReadOnlyTeams) ([]nativeHistorySource, error) {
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
	origin, home := managedOrigin(m), providers.NativeHome(m)
	if !origin.Valid() || home == "" {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var teams *providers.ReadOnlyTeams
	if teamsCache != nil {
		if *teamsCache == nil {
			loaded, err := providers.LoadReadOnlyTeams(ctx)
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
		if !loaded {
			if path, perr := sessionQueuePath(id); perr == nil {
				if _, serr := os.Stat(path); errors.Is(serr, os.ErrNotExist) {
					continue
				}
			}
		}
		q, err := h.getContext(ctx, id)
		if err != nil {
			if cancel := ctx.Err(); cancel != nil {
				return nil, cancel
			}
			unreadable = true
			continue
		}
		q.mu.Lock()
		byTarget := map[terminalAgentIdentity]int{}
		for _, it := range q.doc.Items {
			if ctx.Err() != nil {
				break
			}
			if it.Target == nil || !it.Target.Valid() || it.Target.Run != id || it.Target.Engine != origin.Engine || it.Target.Session != origin.Session {
				continue
			}
			itemHome := ""
			if it.Native != nil {
				itemHome = it.Native.home
			} else if it.DeliveryUnknown != "" && filepath.IsAbs(previous.NativeHome) && filepath.IsAbs(m.NativeHome) {
				// PTY input has no Native metadata. Only captured launch homes
				// can establish its scope, never the current CLI environment or
				// profile defaults. Incomplete historical evidence stays unlinked.
				itemHome = previous.NativeHome
			}
			if itemHome != "" && paths.SameDir(itemHome, home) {
				byTarget[*it.Target]++
			}
		}
		q.mu.Unlock()
		h.release(id, q)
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
