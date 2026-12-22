package providers

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"syscall"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

var (
	ErrReportSearchRecords = errors.New("元数据文件数读取预算耗尽")
	ErrReportSearchBytes   = errors.New("元数据字节读取预算耗尽")
)

// ReportSearchBudget is shared by the scope and task reads of one F1 query.
// Reads are synchronous, bounded regular files; cancellation leaves no worker.
type ReportSearchBudget struct {
	Context     context.Context
	RecordsLeft int
	BytesLeft   int64
	RecordLimit int64
}

func (b *ReportSearchBudget) Take() (int64, error) {
	if err := b.Context.Err(); err != nil {
		return 0, err
	}
	if b.RecordsLeft <= 0 {
		return 0, ErrReportSearchRecords
	}
	if b.BytesLeft <= 0 {
		return 0, ErrReportSearchBytes
	}
	b.RecordsLeft--
	return min(b.RecordLimit, b.BytesLeft), nil
}

type ReportSearchTeam struct {
	Runs map[string]bool
	// KnownRuns records encountered directories, including damaged manifests.
	// It deduplicates coverage gaps; only Runs grants membership.
	KnownRuns  map[string]bool
	Unreadable int
	Stopped    error
}

// ReportSearchTeamOf reuses the team trust algorithm with a bounded reading.
// Missing/invalid evidence narrows access and remains a coverage gap. Task
// metadata never supplies a missing manifest or grants a new team membership.
func ReportSearchTeamOf(m model.Manifest, b *ReportSearchBudget) (ReportSearchTeam, error) {
	out := ReportSearchTeam{Runs: map[string]bool{m.ID: true}}
	if err := b.Context.Err(); err != nil {
		out.Stopped = err
		return out, nil
	}
	if !teamScoped(m) {
		return out, nil // same exact-run semantics as teamRuns
	}
	out.KnownRuns = map[string]bool{m.ID: true}
	root, err := store.Root()
	if err != nil {
		return out, err
	}
	f, err := os.OpenFile(root, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return out, err
	}
	defer f.Close()
	entries, err := f.ReadDir(b.RecordsLeft + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return out, err
	}
	if len(entries) > b.RecordsLeft {
		entries = entries[:b.RecordsLeft]
		out.Stopped = ErrReportSearchRecords
	}
	listed := []model.Manifest{m}
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == m.ID {
			continue
		}
		limit, err := b.Take()
		if err != nil {
			out.Stopped = err
			break
		}
		manifest, n, err := store.ManifestLimited(entry.Name(), limit)
		b.BytesLeft -= n
		if b.BytesLeft < 0 {
			out.Stopped = ErrReportSearchBytes
			break
		}
		if errors.Is(err, os.ErrNotExist) {
			// Skip directories without manifest.json (e.g. CreatePending
			// launches) like store.ListChecked; tasks from a damaged run that
			// lost its manifest stay caught by !team.KnownRuns[task.Run].
			continue
		}
		out.KnownRuns[entry.Name()] = true
		if err != nil {
			out.Unreadable++
			continue
		}
		// Other workspaces and engines cannot supply a team root or predecessor.
		if manifest.WorkspaceID != m.WorkspaceID || manifest.Profile.Engine != m.Profile.Engine {
			continue
		}
		listed = append(listed, manifest)
	}
	if out.Stopped != nil {
		return out, nil // only the selected manifest grants access so far
	}
	if m.Resume && m.TeamID != "" && !out.KnownRuns[m.TeamID] {
		out.KnownRuns[m.TeamID] = true
		out.Unreadable++
	}
	var hasHistoricalResume bool
	var maxHistResume model.Manifest
	for _, r := range listed {
		if r.Resume && r.TeamID == "" {
			if !hasHistoricalResume || runBefore(maxHistResume, r) {
				maxHistResume = r
				hasHistoricalResume = true
			}
		}
	}
	if !hasHistoricalResume {
		teamID := ""
		if m.Resume {
			teamID = m.TeamID
		}
		keepIDs := map[string]bool{m.ID: true}
		if teamID != "" {
			byID := make(map[string]model.Manifest, len(listed))
			for _, r := range listed {
				byID[r.ID] = r
			}
			for cur := teamID; cur != "" && !keepIDs[cur]; {
				keepIDs[cur] = true
				parent, ok := byID[cur]
				if !ok || !parent.Resume {
					break
				}
				cur = parent.TeamID
			}
		}
		listed = slices.DeleteFunc(listed, func(r model.Manifest) bool {
			if keepIDs[r.ID] {
				return false
			}
			return !r.Resume || (r.TeamID != m.ID && (teamID == "" || r.TeamID != teamID))
		})
	}
	team, err := teamsFrom(b.Context, m, listed, func(run model.Manifest) (teamSession, bool, error) {
		identity, ok, readErr := recordedTeamSessionWithRead(b.Context, run, func(id, name string, value any) error {
			limit, err := b.Take()
			if err != nil {
				out.Stopped = err
				return err
			}
			n, err := store.ReadLimited(id, name, value, limit)
			b.BytesLeft -= n
			if b.BytesLeft < 0 {
				out.Stopped = ErrReportSearchBytes
				return out.Stopped
			}
			return err
		})
		// A missing binding may legitimately fall back to the launch. Without a
		// complete native identity, an older resume without TeamID can no
		// longer associate earlier runs; keep that loss visible without joining.
		if out.Stopped == nil && (!ok || (hasHistoricalResume && (identity.session == "" || identity.transcript == "") && !runBefore(maxHistResume, run))) {
			out.Unreadable++
		}
		return identity, ok, readErr
	})
	if err != nil {
		out.Stopped = err
	}
	if err := b.Context.Err(); err != nil {
		out.Stopped = err
	}
	if out.Stopped == nil {
		out.Runs, _ = team.of(m.ID)
	}
	return out, nil
}

func runBefore(a, b model.Manifest) bool {
	if a.Created.Equal(b.Created) {
		return a.ID < b.ID
	}
	return a.Created.Before(b.Created)
}
