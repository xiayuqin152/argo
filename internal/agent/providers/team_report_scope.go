package providers

import (
	"context"
	"errors"
	"io"
	"os"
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
		out.KnownRuns[entry.Name()] = true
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
		if err != nil {
			out.Unreadable++
			continue
		}
		listed = append(listed, manifest)
	}
	if out.Stopped != nil {
		return out, nil // only the selected manifest grants access so far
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
		// A missing binding may legitimately fall back to the launch. If
		// neither supplies a complete native identity, an older resume can
		// no longer be associated; keep that loss visible without joining it.
		if out.Stopped == nil && (!ok || identity.session == "" || identity.transcript == "") {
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
