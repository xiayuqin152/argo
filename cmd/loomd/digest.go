package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"loom/internal/digest"
	"loom/internal/gitx"
	"loom/internal/notify"
	"loom/internal/usagestats"
	"loom/internal/usertz"
	"loom/internal/workspace"
	"loom/internal/worktrees"
)

func init() {
	featureHelp = append(featureHelp, func() string {
		return "  argo digest [--yesterday|--days N] [--json|--markdown] [--ws ID]\n" +
			"                       print the daily review from the running Argo\n" +
			"  argo digest send [--target ID]\n" +
			"                       send today's review to the configured targets\n"
	})
}

// newDigest wires the daily review (v1.46). It reads the same Agent snapshots,
// background tasks, races, scheduled rounds and usage cache the UI already
// has; the internal scheduler is part of loomd serve, not a scheduled task.
func newDigest(f *features) (*digest.Service, error) {
	now := time.Now
	// Acceptance tests inject a fixed clock; production never sets this.
	if v := os.Getenv("LOOM_DIGEST_TEST_NOW"); v != "" {
		if at, err := time.Parse(time.RFC3339, v); err == nil {
			now = func() time.Time { return at }
		}
	}
	merger := &digest.Merger{DefaultBranch: func(ctx context.Context, dir string) (string, error) {
		name, _, err := worktrees.RepoBase(ctx, dir)
		return name, err
	}}
	return digest.New(digest.Options{
		Now:       now,
		Location:  f.zone.Location,
		ObserveTZ: f.zone.Observe,
		Build: func(w digest.Window, ws string, branches map[string]string) (digest.Report, error) {
			s := f.srv.Load()
			if s == nil {
				return digest.Report{}, errors.New("Argo 尚未就绪")
			}
			at := now()
			in, err := s.DigestInput(w, ws, at)
			if err != nil {
				return digest.Report{}, err
			}
			if w.MultiDay() {
				in.Merged = merger.Collect(context.Background(), in.Repos, branches, w)
			}
			if f.usage != nil {
				// The digest is a consumer too: scan on demand, so a report
				// generated while no page was open is not built from a cache
				// that stopped refreshing (S4).
				_ = f.usage.Scan(context.Background())
				in.Usage, err = digestUsage(func(id string) ([]workspace.Root, error) {
					space, err := s.WS.Get(id)
					return space.Roots, err
				}, f.usage, in, ws)
				if err != nil {
					return digest.Report{}, err
				}
			}
			return digest.Build(in, at), nil
		},
		Send:          digestSender{f: f},
		HealthChanged: f.health.Changed,
		ValidTargets: func(ids []string) error {
			if f.notify == nil {
				return errors.New("通知外发尚未就绪")
			}
			for _, id := range ids {
				if !f.notify.TargetExists(id) {
					return fmt.Errorf("通知目标 %s 不存在", id)
				}
			}
			return nil
		},
		ValidBranch: validDigestBranch,
		TestHook:    os.Getenv("LOOM_DIGEST_TEST_HOOK") == "1",
	})
}

func validDigestBranch(repo, branch string) error {
	ctx := context.Background()
	resolved := digest.ResolveBranchRef(ctx, repo, branch)
	if _, err := gitx.Run(ctx, repo, nil, "rev-parse", "--verify", "--quiet", "--end-of-options", resolved+"^{commit}"); err != nil {
		return fmt.Errorf("仓库里没有分支 %s", branch)
	}
	return nil
}

// digestUsage is the review's usage: the whole machine, or, for a review
// filtered to one workspace, only usage whose cwd is inside its roots or a
// directory its window's runs used (US-09, BG61-03).
func digestUsage(rootsOf func(ws string) ([]workspace.Root, error), usage *usagestats.Service, in digest.Input, ws string) (digest.Usage, error) {
	w := in.Window
	if ws == "" {
		return digest.UsageFromSummary(usage.Range(w.From, w.To), digest.UsageMachine), nil
	}
	saved, err := rootsOf(ws)
	if err != nil {
		return digest.Usage{}, err
	}
	roots := make([]string, 0, len(saved))
	for _, r := range saved {
		roots = append(roots, r.Path)
	}
	return digest.UsageFromSummary(usage.RangeWithin(w.From, w.To, digest.UsageRoots(in, ws, roots)), digest.UsageWorkspace), nil
}

type digestSender struct{ f *features }

func (d digestSender) SendDigest(ids []string, title, markdown, plain string) []digest.DeliveryState {
	now := time.Now().UTC()
	if d.f.notify == nil {
		out := make([]digest.DeliveryState, len(ids))
		for i, id := range ids {
			out[i] = digest.DeliveryState{Target: id, Error: "通知外发尚未就绪", At: now}
		}
		return out
	}
	results := d.f.notify.SendDigest(ids, notify.DigestMessage{Title: title, Markdown: markdown, Plain: plain, At: now})
	out := make([]digest.DeliveryState, len(results))
	for i, r := range results {
		out[i] = digest.DeliveryState{Target: r.Target, Name: r.Name, OK: r.OK, Status: r.Status, Code: r.Code, Error: r.Error, At: r.At}
	}
	return out
}

// digestCommand is `loomd digest` and `loomd digest send`. It talks to the
// running loomd over its loopback API, so the report is always the same one
// the page and the scheduler see.
func digestCommand(args []string) error {
	if len(args) > 0 && args[0] == "send" {
		return digestSend(args[1:])
	}
	f := flag.NewFlagSet("argo digest", flag.ContinueOnError)
	f.SetOutput(os.Stderr)
	var (
		port      = f.Int("port", 0, "argo port (default: from the running serve)")
		tokenFile = f.String("token-file", "", "access token file")
		asJSON    = f.Bool("json", false, "print the JSON response")
		asMD      = f.Bool("markdown", false, "print the Markdown review")
		yesterday = f.Bool("yesterday", false, "review yesterday (00:00–24:00 local)")
		days      = f.Int("days", 0, "review the last N local days (1–31)")
		ws        = f.String("ws", "", "only this workspace id")
	)
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() > 0 {
		return usageError(errors.New("usage: argo digest [--yesterday|--days N] [--json|--markdown] [--ws ID]"))
	}
	if *asJSON && *asMD {
		return usageError(errors.New("--json 和 --markdown 只能选一个"))
	}
	if *yesterday && *days > 0 {
		return usageError(errors.New("--yesterday 和 --days 只能选一个"))
	}
	if *days > 31 {
		return usageError(errors.New("--days 必须在 1–31 之间"))
	}
	if err := requireOperatorCLIWithTargets("argo digest", true, "每日复盘聚合全机跨工作区数据，仅允许用户交互终端直接执行", *tokenFile); err != nil {
		return err
	}
	loc, err := serverZone(*port, *tokenFile)
	if err != nil {
		return err
	}
	now := time.Now().In(loc)
	query := url.Values{}
	if *yesterday {
		w := digest.Yesterday(now, loc)
		query.Set("from", w.From.Format(time.RFC3339))
		query.Set("to", w.To.Format(time.RFC3339))
	} else if *days > 0 {
		w := digest.Days(now, loc, *days)
		query.Set("from", w.From.Format(time.RFC3339))
		query.Set("to", w.To.Format(time.RFC3339))
	}
	if *ws != "" {
		query.Set("ws", *ws)
	}
	body, err := digestRequest(*port, *tokenFile, http.MethodGet, "/api/digest", query, nil)
	if err != nil {
		return err
	}
	if *asJSON {
		var pretty bytes.Buffer
		if err := json.Indent(&pretty, body, "", "  "); err == nil {
			fmt.Println(pretty.String())
		} else {
			fmt.Println(string(body))
		}
		return nil
	}
	var payload struct {
		Markdown string `json:"markdown"`
		Error    string `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return fmt.Errorf("Argo 返回了无法解析的响应：%w", err)
	}
	if payload.Error != "" {
		return errors.New(payload.Error)
	}
	fmt.Print(payload.Markdown)
	return nil
}

func digestSend(args []string) error {
	f := flag.NewFlagSet("argo digest send", flag.ContinueOnError)
	f.SetOutput(os.Stderr)
	var (
		port      = f.Int("port", 0, "argo port (default: from the running serve)")
		tokenFile = f.String("token-file", "", "access token file")
		target    = f.String("target", "", "send only to this notification target id")
		yesterday = f.Bool("yesterday", false, "send yesterday's review")
		days      = f.Int("days", 0, "send the last N local days")
	)
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() > 0 {
		return usageError(errors.New("usage: argo digest send [--target ID] [--yesterday|--days N]"))
	}
	if *yesterday && *days > 0 {
		return usageError(errors.New("--yesterday 和 --days 只能选一个"))
	}
	if *days > 31 {
		return usageError(errors.New("--days 必须在 1–31 之间"))
	}
	if err := requireOperatorCLIWithTargets("argo digest send", true, "外发每日复盘通知属于 write-global，仅允许用户交互终端直接执行", *tokenFile); err != nil {
		return err
	}
	loc, err := serverZone(*port, *tokenFile)
	if err != nil {
		return err
	}
	now := time.Now().In(loc)
	body := map[string]any{}
	if *target != "" {
		body["targets"] = []string{*target}
	}
	if *yesterday {
		w := digest.Yesterday(now, loc)
		body["from"], body["to"] = w.From.Format(time.RFC3339), w.To.Format(time.RFC3339)
	} else if *days > 0 {
		w := digest.Days(now, loc, *days)
		body["from"], body["to"] = w.From.Format(time.RFC3339), w.To.Format(time.RFC3339)
	}
	raw, _ := json.Marshal(body)
	resp, err := digestRequest(*port, *tokenFile, http.MethodPost, "/api/digest/send", nil, raw)
	if err != nil {
		return err
	}
	var out struct {
		At      time.Time              `json:"at"`
		Skipped string                 `json:"skipped"`
		Results []digest.DeliveryState `json:"results"`
		Error   string                 `json:"error"`
	}
	if err := json.Unmarshal(resp, &out); err != nil {
		return fmt.Errorf("Argo 返回了无法解析的响应：%w", err)
	}
	if out.Error != "" {
		return errors.New(out.Error)
	}
	if out.Skipped == "empty" {
		fmt.Println("今天没有内容，按设置未发送。")
		return nil
	}
	failed := 0
	for _, r := range out.Results {
		name := r.Name
		if name == "" {
			name = r.Target
		}
		if r.OK {
			fmt.Printf("已发送：%s\n", name)
			continue
		}
		failed++
		detail := r.Error
		if detail == "" && r.Status != 0 {
			detail = fmt.Sprintf("HTTP %d", r.Status)
		}
		fmt.Fprintf(os.Stderr, "发送失败：%s（%s）\n", name, detail)
	}
	if failed > 0 {
		return fmt.Errorf("%d 个目标发送失败", failed)
	}
	return nil
}

// serverZone is the running loomd's user timezone, so --yesterday and --days
// cut the same days as the page and the scheduled review (US-07), not the
// zone of the shell running the CLI.
func serverZone(port int, tokenFile string) (*time.Location, error) {
	body, err := digestRequest(port, tokenFile, http.MethodGet, "/api/timezone", nil, nil)
	if err != nil {
		return nil, err
	}
	var info struct {
		Timezone string `json:"timezone"`
		Error    string `json:"error"`
	}
	if err := json.Unmarshal(body, &info); err != nil {
		return nil, fmt.Errorf("Argo 返回了无法解析的时区：%w", err)
	}
	if info.Error != "" {
		return nil, errors.New(info.Error)
	}
	return usertz.Load(info.Timezone)
}

func digestRequest(port int, tokenFile, method, path string, query url.Values, body []byte) ([]byte, error) {
	if port == 0 {
		p, file, err := runningServeTarget()
		if err != nil {
			return nil, err
		}
		port, tokenFile = p, cmp.Or(tokenFile, file)
	}
	if tokenFile == "" {
		p, err := identityPath("token")
		if err != nil {
			return nil, err
		}
		tokenFile = p
	}
	token, err := readServeToken(tokenFile)
	if err != nil {
		return nil, err
	}
	u := "http://127.0.0.1:" + strconv.Itoa(port) + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, u, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("连接 Argo 失败：%w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &e) == nil && strings.TrimSpace(e.Error) != "" {
			return nil, errors.New(e.Error)
		}
		return nil, fmt.Errorf("HTTP %d：%s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return data, nil
}
