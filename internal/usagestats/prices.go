package usagestats

import (
	"encoding/json"
	"math"
	"os"
	"slices"
	"sort"
	"strings"
	"time"
)

// Price is one model's price per million tokens. The fields map to the four
// counters in Event; an omitted field is zero.
type Price struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cache_read"`
	CacheWrite float64 `json:"cache_write"`
}

// isFinite reports whether x is neither NaN nor an infinity. math.IsFinite only
// exists from Go 1.25 while this module targets 1.24, so keep the one-liner.
func isFinite(x float64) bool {
	return !math.IsNaN(x) && !math.IsInf(x, 0)
}

// priceCache keeps the last table read from config.json, so the budget
// guard's per-second reads and summary/session queries do not parse the file
// every time. Guarded by Service.pricesMu.
type priceCache struct {
	loaded   bool
	size     int64
	mod      time.Time
	table    priceTable
	warnings []string
}

// prices returns the configured table, cached until config.json changes.
func (s *Service) prices() priceTable {
	table, _ := s.pricesWithWarnings()
	return table
}

// pricesWithWarnings returns the configured price table and any config warnings,
// cached by config.json size and mtime.
func (s *Service) pricesWithWarnings() (priceTable, []string) {
	if s.configPath == "" {
		return priceTable{}, nil
	}
	info, err := os.Stat(s.configPath)
	if os.IsNotExist(err) {
		s.pricesMu.Lock()
		s.priceCache = priceCache{}
		s.pricesMu.Unlock()
		return priceTable{}, nil
	}
	if err != nil {
		return priceTable{}, []string{"读取价格表失败：" + err.Error()}
	}
	s.pricesMu.Lock()
	defer s.pricesMu.Unlock()
	if s.priceCache.loaded && s.priceCache.size == info.Size() && s.priceCache.mod.Equal(info.ModTime()) {
		return s.priceCache.table, slices.Clone(s.priceCache.warnings)
	}
	table, warnings := loadPrices(s.configPath)
	s.priceCache = priceCache{loaded: true, size: info.Size(), mod: info.ModTime(), table: table, warnings: warnings}
	return table, slices.Clone(warnings)
}

// Cost prices one model's live token counters with the user's table. ok is
// false without a configured price for that model: the caller shows tokens
// only instead of inventing an amount. currency is the table's (USD unless
// the user named another), also when the model itself is unpriced.
func (s *Service) Cost(model string, input, output, cacheRead, cacheWrite int64) (amount float64, currency string, ok bool) {
	table := s.prices()
	if !table.configured() {
		return 0, "", false
	}
	currency = table.currencyOr()
	p, found := table.lookup(model)
	if !found {
		return 0, currency, false
	}
	// Convert the counters to millions before multiplying so an intermediate
	// token×price product cannot overflow while the final amount is finite.
	amount = (float64(input)/1e6)*p.Input + (float64(output)/1e6)*p.Output +
		(float64(cacheRead)/1e6)*p.CacheRead + (float64(cacheWrite)/1e6)*p.CacheWrite
	// A finite, very large unit price can still overflow once multiplied by the
	// counters: report the run as unpriced rather than returning Inf/NaN, which
	// no JSON response can encode.
	if !isFinite(amount) {
		return 0, currency, false
	}
	return amount, currency, true
}

type priceFile struct {
	Usage struct {
		Currency string           `json:"currency"`
		Pricing  map[string]Price `json:"pricing"`
	} `json:"usage"`
}

type pricePrefix struct {
	prefix string // lowercased model name + "-"
	price  Price
}

// priceTable holds the user's optional, self-declared prices. No price is
// built in: a user on a self-hosted gateway decides what a model costs.
type priceTable struct {
	currency   string
	exact      map[string]Price
	lowerExact map[string]Price
	prefixes   []pricePrefix // longest key first for prefix matching
}

func (t priceTable) configured() bool { return len(t.exact) > 0 }

func (t priceTable) currencyOr() string {
	if t.currency != "" {
		return t.currency
	}
	return "USD"
}

// lookup matches a model name exactly (case-insensitive), then by a configured
// base name followed by a numeric version/date suffix ("claude-sonnet-4-5"
// matches "claude-sonnet-4-5-20250929"). A named variant such as gpt-5-mini is
// not silently priced as gpt-5; configure that model separately.
func (t priceTable) lookup(model string) (Price, bool) {
	if model == "" {
		return Price{}, false
	}
	if p, ok := t.exact[model]; ok {
		return p, true
	}
	lower := strings.ToLower(model)
	if p, ok := t.lowerExact[lower]; ok {
		return p, true
	}
	for _, entry := range t.prefixes {
		if rest, ok := strings.CutPrefix(lower, entry.prefix); ok && numericPrefix(rest) {
			return entry.price, true
		}
	}
	return Price{}, false
}

// numericPrefix reports whether s begins with a version or date component
// (20250929, 4-1, v2, latest). It deliberately rejects words like "mini" or
// "codex", which name a different model rather than a version.
func numericPrefix(s string) bool {
	if s == "" {
		return false
	}
	if s == "latest" || s == "v" {
		return true
	}
	if s[0] >= '0' && s[0] <= '9' {
		return true
	}
	if s[0] == 'v' && len(s) > 1 && s[1] >= '0' && s[1] <= '9' {
		return true
	}
	return false
}

// loadPrices reads usage.pricing from Argo's config.json. A missing file or an
// empty table means "tokens only". A malformed table is an explicit warning
// and no prices; it never breaks the usage report or invents a price.
func loadPrices(path string) (priceTable, []string) {
	if path == "" {
		return priceTable{}, nil
	}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return priceTable{}, nil
	}
	if err != nil {
		return priceTable{}, []string{"读取价格表失败：" + err.Error()}
	}
	var cfg priceFile
	if err := json.Unmarshal(b, &cfg); err != nil {
		return priceTable{}, []string{"价格表配置不是合法 JSON：" + err.Error()}
	}
	table := priceTable{currency: strings.TrimSpace(cfg.Usage.Currency), exact: map[string]Price{}}
	var warnings []string
	for name, p := range cfg.Usage.Pricing {
		// Ignore entries that are not actual model names; otherwise they
		// would silently change prefix matching.
		if strings.TrimSpace(name) != "" {
			table.exact[name] = p
		}
	}
	for _, p := range table.exact {
		if p.Input < 0 || p.Output < 0 || p.CacheRead < 0 || p.CacheWrite < 0 {
			warnings = append(warnings, "价格表包含负数，已忽略该价格表")
			return priceTable{}, warnings
		}
	}
	keys := make([]string, 0, len(table.exact))
	for name := range table.exact {
		keys = append(keys, name)
	}
	sort.Slice(keys, func(i, j int) bool {
		if len(keys[i]) != len(keys[j]) {
			return len(keys[i]) > len(keys[j])
		}
		return keys[i] < keys[j]
	})
	table.lowerExact = make(map[string]Price, len(keys))
	table.prefixes = make([]pricePrefix, 0, len(keys))
	for _, key := range keys {
		lower := strings.ToLower(key)
		p := table.exact[key]
		if _, exists := table.lowerExact[lower]; !exists {
			table.lowerExact[lower] = p
		}
		table.prefixes = append(table.prefixes, pricePrefix{prefix: lower + "-", price: p})
	}
	return table, warnings
}

// cost returns the price of one event's tokens. ok is false when the model is
// not priced; the caller reports that as partial, never as a zero cost. A
// priced event whose amount is non-finite still returns ok=true: callers run
// it through the shared accum entry, which rejects non-finite values and raises
// an explicit warning instead of emitting JSON that cannot be encoded.
func (t priceTable) cost(e Event) (float64, bool) {
	p, ok := t.lookup(e.Model)
	if !ok {
		return 0, false
	}
	return (float64(e.Input)/1e6)*p.Input +
		(float64(e.Output)/1e6)*p.Output +
		(float64(e.CacheRead)/1e6)*p.CacheRead +
		(float64(e.CacheWrite)/1e6)*p.CacheWrite, true
}
