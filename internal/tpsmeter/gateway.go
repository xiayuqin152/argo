package tpsmeter

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"loom/internal/configfile"
)

// Gateway calibration (U163 S6): an optional Prometheus /metrics endpoint is
// read-only and needs no credential, so Argo stores only its URL. Per model it
// exports the output tokens, the summed request duration and the summed time
// to first token; two samples give the gateway's pure generation speed,
// Δoutput ÷ (Δduration − Δfirst token), which a transcript cannot measure.
// The counters cover every client of the gateway, not one host. Off unless a
// URL is configured; sampled only while the history is being read.

const (
	// gatewayEvery is the shortest interval between two fetches.
	gatewayEvery = 10 * time.Second
	// gatewayWindow is how far back the speed is measured.
	gatewayWindow  = 10 * time.Minute
	gatewayTimeout = 3 * time.Second
	// gatewayMaxBody bounds the metrics page (the deployed gateway's is
	// about 340 KB).
	gatewayMaxBody = 8 << 20
	// configKey is the config.json key holding the TPS settings.
	configKey = "tps"
)

// GatewaySettings is the user's calibration setting.
type GatewaySettings struct {
	// MetricsURL is the Prometheus /metrics URL; empty turns calibration off.
	MetricsURL string `json:"gatewayMetricsURL"`
}

// Validate accepts an empty URL (off) or an http(s) URL without credentials.
func (g GatewaySettings) Validate() error {
	if g.MetricsURL == "" {
		return nil
	}
	u, err := url.Parse(g.MetricsURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("网关指标地址必须是 http:// 或 https:// 开头的完整地址")
	}
	if u.User != nil {
		return errors.New("网关指标地址不能包含账号或密码；/metrics 不需要凭据")
	}
	return nil
}

// LoadGatewaySettings reads the setting from config.json.
func LoadGatewaySettings() (GatewaySettings, error) {
	cfg, _, err := configfile.Read()
	if err != nil {
		return GatewaySettings{}, err
	}
	var g GatewaySettings
	if raw := cfg[configKey]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &g); err != nil {
			return GatewaySettings{}, fmt.Errorf("config.json 的 tps 不是合法的对象：%v", err)
		}
	}
	return g, nil
}

// SaveGatewaySettings writes the setting into config.json, keeping every
// other key.
func SaveGatewaySettings(g GatewaySettings) error {
	if err := g.Validate(); err != nil {
		return err
	}
	return configfile.Update(func(cfg map[string]json.RawMessage) error {
		b, err := json.Marshal(g)
		if err != nil {
			return err
		}
		cfg[configKey] = b
		return nil
	})
}

// GatewaySpeeds is the calibration part of the history.
type GatewaySpeeds struct {
	Source string `json:"source"` // the metrics URL's host
	// Window is the seconds between the two samples the speeds compare.
	Window float64        `json:"window"`
	Speeds []GatewaySpeed `json:"speeds"`
	// Sampling: only one sample so far; speeds follow after gatewayEvery.
	Sampling bool   `json:"sampling,omitempty"`
	Error    string `json:"error,omitempty"`
}

// GatewaySpeed is one model's speed at the gateway over Window.
type GatewaySpeed struct {
	Model string `json:"model"`
	// Generation is Δgenerated ÷ (Δduration − Δfirst token): tokens per
	// second while streaming. EndToEnd is Δgenerated ÷ Δduration. Generated is
	// output, plus reasoning for providers that report it outside output
	// (reasoningSemantic).
	Generation float64 `json:"generation"`
	EndToEnd   float64 `json:"endToEnd"`
	Requests   int     `json:"requests"`
	// Partial: some requests had no first token (not streamed or failed);
	// their whole duration counts as generation time.
	Partial bool `json:"partial,omitempty"`
	// ReasoningUnclear: the provider's token semantic is unknown to the
	// gateway and it reported reasoning tokens; only output is counted.
	ReasoningUnclear bool `json:"reasoningUnclear,omitempty"`
}

type modelCounters struct {
	// output is the generated tokens: output, plus reasoning where the
	// provider reports it outside output. unclearReasoning is reasoning of a
	// provider whose semantic is unknown, not counted.
	output, unclearReasoning                             float64
	duration, durationCount, firstToken, firstTokenCount float64
}

// reasoningSemantic says whether a provider's reasoning tokens are already in
// its output count: the Gemini family reports reasoning outside output
// (separate_reasoning); Anthropic (independent) and OpenAI-compatible
// providers (subset) inside; any other provider is unclassified.
func reasoningSemantic(provider string) (separate, known bool) {
	p := strings.ToLower(strings.TrimSpace(provider))
	has := func(markers ...string) bool {
		for _, m := range markers {
			if strings.Contains(p, m) {
				return true
			}
		}
		return false
	}
	switch {
	case p == "" || p == "unknown":
		return false, false
	case has("claude", "anthropic"):
		return false, true
	case has("gemini", "aistudio", "antigravity", "vertex", "interaction"):
		return true, true
	case has("openai", "codex", "xai", "grok", "kimi", "qwen", "deepseek", "openrouter", "cursor"):
		return false, true
	}
	return false, false
}

type metricsSample struct {
	at     time.Time
	models map[string]modelCounters
}

// Gateway samples the configured metrics endpoint on demand.
type Gateway struct {
	client *http.Client
	now    func() time.Time

	mu       sync.Mutex
	settings GatewaySettings
	samples  []metricsSample
	last     time.Time // last fetch attempt
	err      string

	// HealthChanged is called when the sampling error appears, changes or
	// clears (FT16-01). Set before the gateway is used.
	HealthChanged func()
}

// NewGateway returns a calibration source with settings; client nil uses a
// client that never follows redirects.
func NewGateway(settings GatewaySettings, client *http.Client, now func() time.Time) *Gateway {
	if client == nil {
		client = &http.Client{
			Timeout:       gatewayTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	if now == nil {
		now = time.Now
	}
	return &Gateway{client: client, now: now, settings: settings}
}

// Settings returns the current setting.
func (g *Gateway) Settings() GatewaySettings {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.settings
}

// SetSettings switches the source; the samples of the previous one are
// dropped.
func (g *Gateway) SetSettings(s GatewaySettings) {
	g.mu.Lock()
	hadErr := false
	if s != g.settings {
		hadErr = g.err != ""
		g.settings, g.samples, g.last, g.err = s, nil, time.Time{}, ""
	}
	g.mu.Unlock()
	if hadErr {
		g.healthChanged()
	}
}

// Speeds fetches a sample when the last one is gatewayEvery old and answers
// from the samples of the last gatewayWindow. nil when calibration is off.
func (g *Gateway) Speeds(ctx context.Context) *GatewaySpeeds {
	g.mu.Lock()
	src := g.settings.MetricsURL
	due := src != "" && g.now().Sub(g.last) >= gatewayEvery
	if due {
		g.last = g.now()
	}
	g.mu.Unlock()
	if src == "" {
		return nil
	}
	if due {
		g.sample(ctx, src)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	out := &GatewaySpeeds{Source: hostOf(src), Error: g.err, Speeds: []GatewaySpeed{}}
	if len(g.samples) < 2 {
		out.Sampling = g.err == ""
		return out
	}
	first, last := g.samples[0], g.samples[len(g.samples)-1]
	out.Window = last.at.Sub(first.at).Seconds()
	out.Speeds = compare(first, last)
	return out
}

// sample fetches once and records the result for src.
func (g *Gateway) sample(ctx context.Context, src string) error {
	sample, err := g.fetch(ctx, src)
	g.mu.Lock()
	changed := false
	if g.settings.MetricsURL == src {
		prev := g.err
		if err != nil {
			g.err = err.Error()
		} else {
			g.err = ""
			g.add(sample)
		}
		changed = prev != g.err
	}
	g.mu.Unlock()
	if changed {
		g.healthChanged()
	}
	return err
}

func (g *Gateway) healthChanged() {
	if g.HealthChanged != nil {
		g.HealthChanged()
	}
}

// add appends a sample, dropping samples older than gatewayWindow and all of
// them when a counter went down (the gateway restarted).
func (g *Gateway) add(s metricsSample) {
	if n := len(g.samples); n > 0 && restarted(g.samples[n-1], s) {
		g.samples = nil
	}
	g.samples = append(g.samples, s)
	// Samples are only taken while someone reads; after a pause the oldest
	// would make the speed the pause's average (BG197-02).
	cutoff := s.at.Add(-gatewayWindow)
	i := 0
	for g.samples[i].at.Before(cutoff) {
		i++
	}
	if i > 0 {
		n := copy(g.samples, g.samples[i:])
		clear(g.samples[n:])
		g.samples = g.samples[:n]
	}
}

func restarted(prev, next metricsSample) bool {
	for model, p := range prev.models {
		n, ok := next.models[model]
		if !ok || n.output < p.output || n.duration < p.duration || n.durationCount < p.durationCount {
			return true
		}
	}
	return false
}

func compare(a, b metricsSample) []GatewaySpeed {
	out := []GatewaySpeed{}
	for model, nb := range b.models {
		na := a.models[model]
		out1 := nb.output - na.output
		dur := nb.duration - na.duration
		gen := dur - (nb.firstToken - na.firstToken)
		count := nb.durationCount - na.durationCount
		if out1 <= 0 || dur <= 0 || gen <= 0 || count <= 0 {
			continue
		}
		out = append(out, GatewaySpeed{
			Model: model, Generation: round1(out1 / gen), EndToEnd: round1(out1 / dur), Requests: int(count),
			Partial:          nb.firstTokenCount-na.firstTokenCount < count,
			ReasoningUnclear: nb.unclearReasoning > na.unclearReasoning,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		return out[i].Model < out[j].Model
	})
	return out
}

func hostOf(raw string) string {
	if u, err := url.Parse(raw); err == nil {
		return u.Host
	}
	return ""
}

func (g *Gateway) fetch(ctx context.Context, src string) (metricsSample, error) {
	// The sample is shared by every reader for gatewayEvery: the request that
	// happens to take it may go away, the fetch does not (BG197-03).
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), gatewayTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
	if err != nil {
		return metricsSample{}, err
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return metricsSample{}, fmt.Errorf("读取网关指标失败：%v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return metricsSample{}, fmt.Errorf("读取网关指标失败：HTTP %d", resp.StatusCode)
	}
	models, err := parseMetrics(io.LimitReader(resp.Body, gatewayMaxBody+1))
	if err != nil {
		return metricsSample{}, err
	}
	return metricsSample{at: g.now(), models: models}, nil
}

// parseMetrics reads the 模型网关 families the speed needs from Prometheus
// text exposition, summing each model's series over the other labels
// (provider, connection type).
func parseMetrics(r io.Reader) (map[string]modelCounters, error) {
	models := map[string]modelCounters{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	var read int
	found := false
	for sc.Scan() {
		line := sc.Text()
		read += len(line) + 1
		if read > gatewayMaxBody {
			return nil, errors.New("网关指标超过 8 MiB")
		}
		name, labels, value, ok := parseSample(line)
		if !ok {
			continue
		}
		model := labels["model"]
		if model == "" {
			continue
		}
		c := models[model]
		switch name {
		case "modelgw_tokens_total":
			switch labels["type"] {
			case "output":
				c.output += value
			case "reasoning":
				switch separate, known := reasoningSemantic(labels["provider"]); {
				case separate:
					c.output += value
				case !known:
					c.unclearReasoning += value
				default:
					continue // already inside output
				}
			default:
				continue
			}
		case "modelgw_request_duration_seconds_sum":
			c.duration += value
		case "modelgw_request_duration_seconds_count":
			c.durationCount += value
		case "modelgw_time_to_first_token_seconds_sum":
			c.firstToken += value
		case "modelgw_time_to_first_token_seconds_count":
			c.firstTokenCount += value
		default:
			continue
		}
		found = true
		models[model] = c
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("读取网关指标失败：%v", err)
	}
	if !found {
		return nil, errors.New("网关指标里没有 modelgw_tokens_total 等指标，地址可能不是 模型网关 的 /metrics")
	}
	return models, nil
}

// parseSample parses `name{k="v",…} value [timestamp]`; comments and
// malformed lines report ok false.
func parseSample(line string) (name string, labels map[string]string, value float64, ok bool) {
	if line == "" || line[0] == '#' {
		return "", nil, 0, false
	}
	i := strings.IndexAny(line, "{ ")
	if i <= 0 {
		return "", nil, 0, false
	}
	name, rest := line[:i], line[i:]
	labels = map[string]string{}
	if rest[0] == '{' {
		rest = rest[1:]
		for {
			rest = strings.TrimLeft(rest, " ,")
			if strings.HasPrefix(rest, "}") {
				rest = rest[1:]
				break
			}
			eq := strings.Index(rest, `="`)
			if eq <= 0 {
				return "", nil, 0, false
			}
			key := rest[:eq]
			rest = rest[eq+2:]
			var b strings.Builder
			j := 0
			for ; j < len(rest) && rest[j] != '"'; j++ {
				if rest[j] == '\\' && j+1 < len(rest) {
					j++
					switch rest[j] {
					case 'n':
						b.WriteByte('\n')
					default:
						b.WriteByte(rest[j])
					}
					continue
				}
				b.WriteByte(rest[j])
			}
			if j >= len(rest) {
				return "", nil, 0, false
			}
			labels[key] = b.String()
			rest = rest[j+1:]
		}
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return "", nil, 0, false
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return "", nil, 0, false
	}
	return name, labels, v, true
}
