package usagestats

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"

	"loom/internal/apierr"
	"loom/internal/configfile"
)

// Register mounts the usage statistics API next to the core routes.
func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/usage/summary", s.handleSummary)
	mux.HandleFunc("GET /api/usage/pricing", s.handlePricingGet)
	mux.HandleFunc("PUT /api/usage/pricing", s.handlePricingPut)
	mux.HandleFunc("GET /api/usage/upstream", s.handleUpstream)
	mux.HandleFunc("GET /api/upstream/gate", s.handleUpstreamGate)
}

// PricingView is the user's price table as GET/PUT /api/usage/pricing exposes
// it. Pricing is empty when the user has not priced anything; Argo has no
// built-in prices. Warnings reports an unreadable table on a read.
type PricingView struct {
	Currency string           `json:"currency"`
	Pricing  map[string]Price `json:"pricing"`
	Warnings []string         `json:"warnings,omitempty"`
}

func (s *Service) handlePricingGet(w http.ResponseWriter, r *http.Request) {
	table, warnings := loadPrices(s.configPath)
	pricing := table.exact
	if pricing == nil {
		pricing = map[string]Price{}
	}
	writeJSON(w, http.StatusOK, PricingView{Currency: table.currencyOr(), Pricing: pricing, Warnings: warnings})
}

// handlePricingPut saves the page's table with one minimal edit of config.json:
// usage.pricing and usage.currency change, every other key (including other
// usage settings and the gateway's) stays exactly as it was.
func (s *Service) handlePricingPut(w http.ResponseWriter, r *http.Request) {
	var body *struct {
		Currency string                     `json:"currency"`
		Pricing  map[string]json.RawMessage `json:"pricing"`
	}
	if err := decodePricingBody(w, r, &body); err != nil {
		apierr.Write(w, http.StatusBadRequest, err)
		return
	}
	if body == nil || body.Pricing == nil {
		apierr.Write(w, http.StatusBadRequest, fmt.Errorf("pricing 必须是 JSON 对象；清空价格表请传 {}"))
		return
	}
	prices, err := validPrices(body.Pricing)
	if err != nil {
		apierr.Write(w, http.StatusBadRequest, err)
		return
	}
	currency := strings.TrimSpace(body.Currency)
	if err := savePricing(currency, prices); err != nil {
		apierr.Write(w, http.StatusInternalServerError, err)
		return
	}
	effective := currency
	if effective == "" {
		effective = "USD"
	}
	writeJSON(w, http.StatusOK, PricingView{Currency: effective, Pricing: prices})
}

func decodePricingBody(w http.ResponseWriter, r *http.Request, v any) error {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("读取请求失败：%v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("JSON 格式错误：%v", err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("请求只能包含一个 JSON 对象")
	}
	return nil
}

// validPrices normalises the page's model names and rejects a table that
// would make an amount wrong: an empty or repeated name, a negative price or
// a value that is not a finite number.
func validPrices(in map[string]json.RawMessage) (map[string]Price, error) {
	out := make(map[string]Price, len(in))
	for name, raw := range in {
		model := strings.TrimSpace(name)
		if model == "" {
			return nil, fmt.Errorf("模型名不能为空")
		}
		if _, dup := out[model]; dup {
			return nil, fmt.Errorf("模型 %s 重复", model)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
			return nil, fmt.Errorf("模型 %s 的价格必须是 JSON 对象", model)
		}
		for _, value := range fields {
			if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				return nil, fmt.Errorf("模型 %s 的单价必须是 0 或正数", model)
			}
		}
		var p Price
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&p); err != nil {
			return nil, fmt.Errorf("模型 %s 的单价格式错误：%v", model, err)
		}
		for _, v := range []float64{p.Input, p.Output, p.CacheRead, p.CacheWrite} {
			if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
				return nil, fmt.Errorf("模型 %s 的单价必须是 0 或正数", model)
			}
		}
		out[model] = p
	}
	return out, nil
}

// savePricing rewrites only usage.currency and usage.pricing through
// configfile's single read-modify-write path, so a concurrent gateway setting
// or another feature's key is never dropped. An empty currency or table
// removes the key instead of leaving a misleading zero.
func savePricing(currency string, prices map[string]Price) error {
	return configfile.Update(func(cfg map[string]json.RawMessage) error {
		usage := map[string]json.RawMessage{}
		if raw, ok := cfg["usage"]; ok {
			if err := json.Unmarshal(raw, &usage); err != nil {
				return fmt.Errorf("config.json 的 usage 不是 JSON 对象，未保存：%v", err)
			}
			if usage == nil {
				usage = map[string]json.RawMessage{}
			}
		}
		if currency == "" {
			delete(usage, "currency")
		} else {
			b, err := json.Marshal(currency)
			if err != nil {
				return err
			}
			usage["currency"] = b
		}
		if len(prices) == 0 {
			delete(usage, "pricing")
		} else {
			b, err := json.Marshal(prices)
			if err != nil {
				return err
			}
			usage["pricing"] = b
		}
		if len(usage) == 0 {
			delete(cfg, "usage")
		} else {
			b, err := json.Marshal(usage)
			if err != nil {
				return err
			}
			cfg["usage"] = b
		}
		return nil
	})
}

func (s *Service) handleUpstreamGate(w http.ResponseWriter, r *http.Request) {
	if !s.ensureFreshHTTP(r.Context()) {
		return
	}
	gate, err := s.Gate()
	if err != nil {
		apierr.Write(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, gate)
}

func (s *Service) handleUpstream(w http.ResponseWriter, r *http.Request) {
	days, err := parseDays(r.URL.Query().Get("days"))
	if err != nil {
		apierr.Write(w, http.StatusBadRequest, err)
		return
	}
	if s.opts.ObserveTZ != nil {
		s.opts.ObserveTZ(r.URL.Query().Get("tz"))
	}
	if !s.ensureFreshHTTP(r.Context()) {
		return
	}
	if r.URL.Query().Get("refresh") == "1" && !s.scanInFlight() {
		s.Refresh()
	}
	writeJSON(w, http.StatusOK, s.UpstreamStatus(days))
}

func (s *Service) handleSummary(w http.ResponseWriter, r *http.Request) {
	days, err := parseDays(r.URL.Query().Get("days"))
	if err != nil {
		apierr.Write(w, http.StatusBadRequest, err)
		return
	}
	// The page names its zone; a change switches the day cut before reading.
	if s.opts.ObserveTZ != nil {
		s.opts.ObserveTZ(r.URL.Query().Get("tz"))
	}
	// A page is reading: keep the background scan alive (S4: no page, no
	// periodic transcript walk). After an idle period this waits for one
	// incremental scan so the first response is current (F10); if a scan is
	// already running the page re-reads as soon as Summary says scanning.
	if !s.ensureFreshHTTP(r.Context()) {
		return
	}
	if r.URL.Query().Get("refresh") == "1" && !s.scanInFlight() {
		s.Refresh()
	}
	writeJSON(w, http.StatusOK, s.Summary(days))
}

func parseDays(raw string) (int, error) {
	if raw == "" {
		return 7, nil
	}
	days, err := strconv.Atoi(raw)
	if err != nil || days < 1 || days > historyDays {
		return 0, fmt.Errorf("days 必须是 1–%d 的整数", historyDays)
	}
	return days, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	// Marshal before committing the status line: an unencodable value (e.g. an
	// Inf/NaN cost that slipped through) must be a real 500 JSON error, not an
	// HTTP 200 with a truncated/empty body the client cannot parse.
	b, err := json.Marshal(v)
	if err != nil {
		apierr.Write(w, http.StatusInternalServerError, fmt.Errorf("响应无法编码为 JSON：%v", err))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(append(b, '\n'))
}
