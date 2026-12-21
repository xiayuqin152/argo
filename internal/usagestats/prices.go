package usagestats

import (
	"encoding/json"
	"math"
	"math/big"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

// Price is one model's price per million tokens. The fields map to the four
// counters in model.ModelTokens; an omitted field is zero.
type Price struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cache_read"`
	CacheWrite float64 `json:"cache_write"`
}

func (p Price) rates() [4]float64 {
	return [4]float64{p.Input, p.Output, p.CacheRead, p.CacheWrite}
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
	stamp    providers.TranscriptStamp
	table    priceTable
	warnings []string
}

// prices returns the configured table, cached until config.json changes.
func (s *Service) prices() priceTable {
	table, _ := s.pricesWithWarnings()
	return table
}

// pricesWithWarnings returns the configured price table and any config warnings,
// cached by file identity, size, mtime and ctime.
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
	stamp := providers.StampTranscript(info)
	s.pricesMu.Lock()
	defer s.pricesMu.Unlock()
	if stamp == s.priceCache.stamp {
		return s.priceCache.table, slices.Clone(s.priceCache.warnings)
	}
	// An in-place edit can preserve even ctime within one Linux clock tick.
	// Only cache a read made after that tick has ended.
	if err := stamp.WaitStable(s.baseCtx); err != nil {
		return loadPrices(s.configPath)
	}
	table, warnings := loadPrices(s.configPath)
	s.priceCache = priceCache{stamp: stamp, table: table, warnings: warnings}
	return table, slices.Clone(warnings)
}

// Cost prices one model's live token counters with the user's table. ok is
// false without a configured price for that model: the caller shows tokens
// only instead of inventing an amount. currency is the table's (USD unless
// the user named another), also when the model itself is unpriced.
func (s *Service) Cost(name string, input, output, cacheRead, cacheWrite int64) (amount float64, currency string, ok bool) {
	return s.CostByModel(model.UsageByModel{{Model: name, Input: input, Output: output, CacheRead: cacheRead, CacheWrite: cacheWrite}})
}

// CostByModel uses one price table for the entire bill. A budget requires
// complete pricing; a partial total cannot be compared with the limit.
func (s *Service) CostByModel(parts model.UsageByModel) (amount float64, currency string, ok bool) {
	table := s.prices()
	if !table.configured() {
		return 0, "", false
	}
	currency = table.currencyOr()
	if len(parts) == 0 {
		return 0, currency, false
	}
	var bill charge
	for _, p := range parts {
		cost := table.cost(p)
		if cost.units == nil {
			return 0, currency, false
		}
		bill.add(cost)
	}
	amount = bill.amount()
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
	prefixes   []pricePrefix        // longest key first for prefix matching
	weights    map[float64]*big.Int // decimal prices on the same scale
	divisor    *big.Int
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
	table.prepareRates()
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

// prepareRates scales all the table's decimal prices to integers once.
// The shortest decimal for each float64 is also what the pricing API saves.
// All charges in a summary, session or budget use this one table.
func (t *priceTable) prepareRates() {
	decimals := make(map[float64]string)
	places := 0
	for _, p := range t.exact {
		for _, rate := range p.rates() {
			if rate != 0 && decimals[rate] == "" {
				text := strconv.FormatFloat(rate, 'f', -1, 64)
				decimals[rate] = text
				_, fraction, _ := strings.Cut(text, ".")
				places = max(places, len(fraction))
			}
		}
	}
	t.weights = make(map[float64]*big.Int, len(decimals))
	for rate, text := range decimals {
		whole, fraction, _ := strings.Cut(text, ".")
		t.weights[rate], _ = new(big.Int).SetString(whole+fraction+strings.Repeat("0", places-len(fraction)), 10)
	}
	// Prices are per million tokens.
	t.divisor = new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(6+places)), nil)
}

// A nil numerator means unpriced. A priced zero participates in the sum.
type charge struct{ units, divisor *big.Int }

func (c *charge) add(part charge) {
	if c.units == nil {
		c.units, c.divisor = new(big.Int), part.divisor
	}
	c.units.Add(c.units, part.units)
}

// Round only the complete bill to the precision of the budget and JSON API.
func (c charge) amount() float64 {
	amount, _ := new(big.Rat).SetFrac(c.units, c.divisor).Float64()
	return amount
}

func (c charge) overflows() bool {
	// Only a quotient reaching exponent 1023 can round to infinity.
	return c.units.BitLen()-c.divisor.BitLen() >= 1023 && !isFinite(c.amount())
}

func (t priceTable) cost(p model.ModelTokens) charge {
	price, ok := t.lookup(p.Model)
	if !ok {
		return charge{}
	}
	rates := price.rates()
	var sum, term big.Int
	for i, n := range [...]int64{p.Input, p.Output, p.CacheRead, p.CacheWrite} {
		if weight := t.weights[rates[i]]; n != 0 && weight != nil {
			term.Mul(term.SetInt64(n), weight)
			sum.Add(&sum, &term)
		}
	}
	return charge{&sum, t.divisor}
}
