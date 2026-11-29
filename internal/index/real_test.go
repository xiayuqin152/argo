package index

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestRealRepos is a read-only smoke benchmark over real checkouts. It runs
// only when LOOM_INDEX_REAL names directories (colon-separated) whose
// */main subdirectories are indexed together, for example:
//
//	LOOM_INDEX_REAL=~/workspaces/style_demand/repos go test -run TestRealRepos -v ./internal/index
//
// The cache goes to a temporary directory; nothing is written to the repos.
func TestRealRepos(t *testing.T) {
	env := os.Getenv("LOOM_INDEX_REAL")
	if env == "" {
		t.Skip("LOOM_INDEX_REAL not set")
	}
	dirs := filepath.SplitList(env)
	var roots []string
	for _, dir := range dirs {
		r, _ := filepath.Glob(filepath.Join(dir, "*", "main"))
		if len(r) == 0 {
			t.Fatalf("no */main under %s", dir)
		}
		roots = append(roots, r...)
	}
	m, err := NewManager(Options{CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	var peak uint64
	stop := make(chan struct{})
	go func() {
		var ms runtime.MemStats
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
			}
			runtime.ReadMemStats(&ms)
			if ms.HeapInuse > peak {
				peak = ms.HeapInuse
			}
		}
	}()
	start := time.Now()
	for _, r := range roots {
		if err := m.Ensure(r); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Wait(context.Background(), roots...); err != nil {
		t.Fatal(err)
	}
	build := time.Since(start)
	close(stop)
	files, syms := 0, 0
	for _, s := range m.Status(roots) {
		if s.State != StateReady {
			t.Errorf("%s: %s %s", s.Root, s.State, s.Error)
		}
		files += s.Files
		syms += s.Symbols
	}
	var ms runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&ms)
	t.Logf("roots=%d files=%d symbols=%d build=%s heapPeak=%dMiB heapAfterGC=%dMiB workers=%d",
		len(roots), files, syms, build.Round(time.Millisecond), peak>>20, ms.HeapInuse>>20, m.cfg.workers)

	queries := strings.Fields(os.Getenv("LOOM_INDEX_QUERIES"))
	if len(queries) == 0 {
		queries = []string{"Handle", "union", "Arbiter", "GetAd", "a", "ctx", "StyleArbiter", "pack"}
	}
	for _, q := range queries {
		var lat []time.Duration
		var top []Match
		for i := 0; i < 30; i++ {
			s := time.Now()
			res, err := m.Symbols(context.Background(), q, roots, 100)
			if err != nil {
				t.Fatal(err)
			}
			lat = append(lat, time.Since(s))
			top = res
		}
		sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
		names := []string{}
		for _, r := range top[:min(5, len(top))] {
			names = append(names, r.Name+"("+r.Kind.String()+")")
		}
		t.Logf("query %-14q p50=%s p99=%s n=%d top=%v", q, lat[len(lat)/2].Round(time.Microsecond), lat[len(lat)*99/100].Round(time.Microsecond), len(top), names)
	}

	for _, dir := range dirs {
		definitionProbes(t, m, filepath.Clean(dir), roots)
	}

	// Reload from cache.
	m2, err := NewManager(Options{CacheDir: m.cfg.cacheDir})
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close()
	start = time.Now()
	for _, r := range roots {
		_ = m2.Ensure(r)
	}
	_ = m2.Wait(context.Background(), roots...)
	t.Logf("warm start (load cache + re-stat all files) = %s", time.Since(start).Round(time.Millisecond))
}

// realProbe is a real call site with its verified definition. The "tuned"
// probes were looked at while tuning the ranking; the others were picked
// afterwards and only checked.
type realProbe struct {
	file  string // relative to LOOM_INDEX_REAL
	line  int
	ident string // first occurrence on the line is the cursor
	want  string // "relpath:line" of the expected first candidate
	tuned bool
}

var styleDemandProbes = []realProbe{
	{"go_union_i18n/main/reqcontext/antispam_themis/antispam_themis.go", 48, "GetAntispamThemisRate", "go_union_i18n/main/common/tcc/tcc.go:2131", true},
	{"go_union_i18n/main/reqcontext/antispam_themis/antispam_themis.go", 47, "Intn", "go_union_i18n/main/utils/rand_util.go:56", true},
	{"go_union_i18n/main/reqcontext/antispam_themis/antispam_themis.go", 97, "SourceType_Web", "go_union_i18n/main/common/const.go:1750", true},
	{"go_union_i18n/main/reqcontext/antispam_themis/antispam_themis.go", 127, "AntispamThemisClient", "go_union_i18n/main/caller/caller.go:119", true},
	{"go_union_i18n/main/v2/adfetch/build_context/node/antispam_themis_decide_node.go", 30, "FlowContext", "go_union_i18n/main/v2/adfetch/entity/flowcontext.go:177", true},
	{"acme_style_arbiter_framework/main/src/style_arbiter_config.cpp", 327, "get_message_level_by_name", "acme_style_arbiter_framework/main/src/style_arbiter_config.cpp:32", true},
	{"acme_style_arbiter_framework/main/src/style_arbiter_message.cpp", 36, "FieldManager", "acme_style_arbiter_framework/main/src/style_arbiter_field_manager.h:137", true},
	{"acme_style_arbiter_framework/main/src/style_arbiter_message.cpp", 36, "get_field_adaptor", "acme_style_arbiter_framework/main/src/style_arbiter_field_manager.cpp:476", true},
	{"ad_comm/main/adstatus/adstatus.thrift", 47, "AdStatusInfo", "ad_comm/main/adstatus/adstatus.thrift:40", true},
	{"acme_predict/main/conf/i18n/degrade/gen_degrade_ins.py", 170, "gen_one", "acme_predict/main/conf/i18n/degrade/gen_degrade_ins.py:66", true},
	{"feature_engine_i18n/main/search_server/resource_ctx_afs.cpp", 13, "init_per_request", "feature_engine_i18n/main/search_server/common/creative_meta_operator.h:16", true},

	{"union_engine_i18n/main/processor/i18n_ug_ltv/common.go", 29, "NewDelimitedBuilder", "union_engine_i18n/main/util/str_util/delimited_builder.go:15", false},
	{"union_engine_i18n/main/processor/i18n_ug_ltv/common.go", 30, "AppendInt64", "union_engine_i18n/main/util/str_util/delimited_builder.go:39", false},
	{"go_union_i18n/main/v2/adfetch/build_context/node/antispam_themis_decide_node.go", 95, "GetThemisClient", "go_union_i18n/main/v2/adfetch/build_context/node/antispam_themis_decide_node.go:99", false},
	{"product_targeting/main/src/filter/toko_search_filter.cpp", 64, "kTokoSearchFilterStreamFieldPrefix", "product_targeting/main/src/data/toko_search_filter_data.h:12", false},
	{"product_targeting/main/src/filter/toko_search_filter.cpp", 76, "canonicalize_metric_filter_field", "product_targeting/main/src/filter/toko_search_filter.cpp:56", false},
	{"product_targeting/main/src/filter/toko_search_filter.cpp", 64, "starts_with", "product_targeting/main/src/filter/toko_search_filter.cpp:52", false},
	{"acme_targeting_i18n/main/src/cypher/op/user_viking_op.cpp", 139, "CypherMetrics", "acme_targeting_i18n/main/src/cypher/relying.h:24", false},
	{"acme_targeting_i18n/main/src/cypher/op/user_viking_op.cpp", 139, "emit_counter", "acme_targeting_i18n/main/src/common/targeting_metrics.cpp:46", false},
	{"stylex-i18n/main/apps/aggregation/src/utils/log.ts", 37, "jsbSendLog", "stylex-i18n/main/apps/aggregation/src/utils/jsb.ts:207", false},
	{"acme_predict/main/conf/i18n/degrade/gen_degrade_ins.py", 120, "get_tmax", "acme_predict/main/conf/i18n/degrade/gen_degrade_ins.py:53", false},
}

func definitionProbes(t *testing.T, m *Manager, dir string, roots []string) {
	if filepath.Base(dir) != "repos" || filepath.Base(filepath.Dir(dir)) != "style_demand" {
		return
	}
	hits := map[bool][2]int{}
	for _, p := range styleDemandProbes {
		path := filepath.Join(dir, p.file)
		content, err := os.ReadFile(path)
		if err != nil {
			t.Logf("probe %s: %v", p.file, err)
			continue
		}
		ls, _ := lines(content)
		if p.line > len(ls) {
			t.Logf("probe %s:%d: file changed", p.file, p.line)
			continue
		}
		at := strings.Index(string(ls[p.line-1]), p.ident)
		if at < 0 {
			t.Logf("probe %s:%d: %s not on line (file changed?)", p.file, p.line, p.ident)
			continue
		}
		col := utf16Len(ls[p.line-1][:at]) + 1
		start := time.Now()
		res, err := m.Definition(context.Background(), path, content, p.line, col, roots)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		if len(res) > 0 {
			got = strings.TrimPrefix(res[0].Path, dir+"/") + ":" + strconv.Itoa(res[0].Line)
		}
		h := hits[p.tuned]
		h[1]++
		if got == p.want {
			h[0]++
		}
		hits[p.tuned] = h
		t.Logf("definition %-34s ok=%-5v %s (%d candidates, %s)", p.ident, got == p.want, got, len(res), time.Since(start).Round(time.Microsecond))
	}
	t.Logf("definition top-1: tuned %d/%d, fresh %d/%d", hits[true][0], hits[true][1], hits[false][0], hits[false][1])
}
