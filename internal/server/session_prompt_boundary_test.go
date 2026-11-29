package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/sessions"
)

func TestSessionPromptBoundaryOversized(t *testing.T) {
	if isolate(t) {
		return
	}
	// One record exceeds 8 MiB in bytes, with both CJK and four-byte runes.
	huge := strings.Repeat("界😀", (8<<20)/7+1)
	for _, engine := range []string{"claude", "codex"} {
		for _, direction := range []string{"first", "recent"} {
			t.Run(engine+"/"+direction, func(t *testing.T) {
				s, home := newVaultBodyCacheServer(t)
				root := sessionRoot(t, &env{home: home}, "prompt-boundary")
				id := "synthetic-prompt-boundary"
				first, recent := "首条可读\n保留换行😀", "相邻可读\n保留换行界"
				if direction == "first" {
					first = huge
				} else {
					recent = huge
				}
				writeSessionReadOutput(t, engine, filepath.Join(home, "."+engine), root, id, first, recent, "可读回复")
				if err := s.sessions.Scan(context.Background()); err != nil {
					t.Fatal(err)
				}
				rows, _ := s.sessions.Snapshot()
				if len(rows) != 1 {
					t.Fatalf("fixture indexed %d sources", len(rows))
				}
				// Confirm that the compact index also skipped the physical edge.
				adjacent := "首条可读"
				indexed := rows[0].RecentPrompt
				if direction == "first" {
					adjacent, indexed = "相邻可读", rows[0].FirstPrompt
				}
				if !strings.HasPrefix(indexed, adjacent) {
					t.Fatalf("index fixture did not expose the readable neighbor: %.80q", indexed)
				}
				t.Logf("INDEX_READABLE_NEIGHBOR engine=%s direction=%s value=%.80q", engine, direction, indexed)
				source := sessions.SessionSource(rows[0])
				w := sessionReadOutputRequest(s, id, "details", url.Values{"engine": {engine}, "source": {source}})
				var got vaultDetails
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil {
					t.Fatalf("details failed: %d %.1000s", w.Code, w.Body.String())
				}
				value, truncated := got.FirstPrompt, got.FirstPromptTruncated
				other, otherTruncated, wantOther := got.RecentPrompt, got.RecentPromptTruncated, recent
				if direction == "recent" {
					value, truncated = got.RecentPrompt, got.RecentPromptTruncated
					other, otherTruncated, wantOther = got.FirstPrompt, got.FirstPromptTruncated, first
				}
				if value != "" || !truncated {
					t.Fatalf("PROMPT_EDGE_SUBSTITUTION engine=%s direction=%s value=%.80q truncated=%v", engine, direction, value, truncated)
				}
				if other != wantOther || otherTruncated {
					t.Fatalf("known opposite edge changed: direction=%s value=%.80q truncated=%v", direction, other, otherTruncated)
				}
				if got.Source != source || !got.PreviewTruncated {
					t.Fatalf("source or preview metadata changed: source=%q previewTruncated=%v", got.Source, got.PreviewTruncated)
				}
			})
		}
	}
}

func TestSessionPromptBoundaryMultipleSkipped(t *testing.T) {
	if isolate(t) {
		return
	}
	huge := strings.Repeat("界😀", (8<<20)/7+1)
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			s, home := newVaultBodyCacheServer(t)
			root := sessionRoot(t, &env{home: home}, "multiple-skips")
			id := "synthetic-multiple-skips"
			const middle = "中间可读\n保留界😀"
			path := writeSessionReadOutput(t, engine, filepath.Join(home, "."+engine), root, id, huge, middle, huge)
			if err := s.sessions.Scan(context.Background()); err != nil {
				t.Fatal(err)
			}
			rows, _ := s.sessions.Snapshot()
			if len(rows) != 1 || !strings.HasPrefix(rows[0].FirstPrompt, "中间可读") || !strings.HasPrefix(rows[0].RecentPrompt, "中间可读") {
				t.Fatal("index did not retain the readable middle prompt")
			}
			p, err := sessions.ReadPage(context.Background(), engine, path, 0, 6)
			if err != nil || p.Skipped != 2 || p.SkippedEnd != p.Size || len(p.Records) != 1 {
				t.Fatalf("skip order was lost: count=%d end=%d size=%d records=%d error=%v", p.Skipped, p.SkippedEnd, p.Size, len(p.Records), err)
			}
			// Around merges the skipped prefix with the skipped suffix.
			around, err := sessions.ReadPageAround(context.Background(), engine, path, p.Records[0].Offset)
			if err != nil || around.Skipped != 2 || around.SkippedEnd != p.Size {
				t.Fatalf("around lost a skipped edge: count=%d end=%d error=%v", around.Skipped, around.SkippedEnd, err)
			}
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			source := sessions.SessionSource(rows[0])
			w := sessionReadOutputRequest(s, id, "details", url.Values{"engine": {engine}, "source": {source}})
			var got vaultDetails
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil {
				t.Fatalf("details failed: %d %.1000s", w.Code, w.Body.String())
			}
			if got.FirstPrompt != "" || got.RecentPrompt != "" || !got.FirstPromptTruncated || !got.RecentPromptTruncated {
				t.Fatalf("two unknown edges used the readable middle: first=%.80q recent=%.80q flags=%v/%v", got.FirstPrompt, got.RecentPrompt, got.FirstPromptTruncated, got.RecentPromptTruncated)
			}
			if got.Source != source || !got.PreviewTruncated || len(got.LatestTurns) != 1 || got.LatestTurns[0].Text != middle {
				t.Fatal("known conversation or exact source was discarded")
			}
			after, err := os.Stat(path)
			if err != nil || before.Size() != after.Size() || before.ModTime() != after.ModTime() {
				t.Fatal("read changed the synthetic native record")
			}
		})
	}
}
