package sessions

import (
	"context"
	"strings"

	"loom/internal/agent/providers"
)

// ReadChatNavigation scans through ordinary chat pages until it finds messages
// or exhausts the same byte budget. It retains only the matching page's items.
func ReadChatNavigation(ctx context.Context, engine, path string, at int64, forward bool, query, role string) (Page, []providers.ChatItem, error) {
	return readChatNavigation(ctx, engine, path, at, forward, query, role, pageScanBytes)
}

func readChatNavigation(ctx context.Context, engine, path string, at int64, forward bool, query, role string, budget int64) (Page, []providers.ChatItem, error) {
	var span Page
	remaining := budget
	for {
		var page Page
		var err error
		if forward {
			page, err = readPageAfterBudget(ctx, engine, path, at, PageMessages, true, remaining)
		} else {
			page, err = readPageBudget(ctx, engine, path, at, PageMessages, true, remaining)
		}
		if err != nil {
			return Page{}, nil, err
		}
		if remaining == budget {
			span = Page{Start: page.Start, End: page.End, Size: page.Size}
		}
		span.Skipped += page.Skipped
		span.SkippedEnd = max(span.SkippedEnd, page.SkippedEnd)
		remaining -= page.End - page.Start
		if forward {
			span.End = page.End
		} else {
			span.Start = page.Start
		}
		items := page.ChatNavigation(query, role)
		if len(items) > 0 || remaining <= 0 || forward && page.End >= page.Size || !forward && page.Start == 0 {
			return span, items, nil
		}
		if forward {
			at = page.End
		} else {
			at = page.Start
		}
	}
}

// Navigation is a projection of one bounded, complete-record chat page. Empty
// results still carry its cursors so callers can continue across tool-only pages.
func (p Page) ChatNavigation(query, role string) []providers.ChatItem {
	items := []providers.ChatItem{}
	query = strings.ToLower(strings.TrimSpace(query))
	for _, record := range p.Records {
		for _, item := range record.Chat {
			if item.Type != "message" || item.Role != "user" && item.Role != "assistant" || role != "" && item.Role != role {
				continue
			}
			text := []rune(item.Text)
			at := 0
			if query != "" {
				lower := []rune(strings.ToLower(item.Text))
				byteAt := strings.Index(string(lower), query)
				if byteAt < 0 {
					continue
				}
				at = len([]rune(string(lower)[:byteAt]))
			}
			start := max(0, at-40)
			end := min(len(text), start+160)
			item.Text = string(text[start:end])
			if start > 0 {
				item.Text = "…" + item.Text
			}
			if end < len(text) {
				item.Text += "…"
			}
			items = append(items, item)
		}
	}
	return items
}
