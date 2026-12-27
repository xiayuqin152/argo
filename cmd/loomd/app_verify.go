package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"loom/internal/appupdate"
)

const appVerifyTimeout = 10 * time.Second

type appVerifyServeResult struct {
	LatestStatus int    `json:"latestStatus"`
	RangeStatus  int    `json:"rangeStatus"`
	ContentRange string `json:"contentRange"`
	ETag         string `json:"etag"`
}

type appVerifyResult struct {
	OK         bool                  `json:"ok"`
	Arch       string                `json:"arch"`
	Directory  string                `json:"directory"`
	Manifest   appupdate.Manifest    `json:"manifest"`
	ZIPEntries int                   `json:"zipEntries"`
	Serve      *appVerifyServeResult `json:"serve,omitempty"`
}

func appVerifyCommand(args []string, stdout io.Writer) error {
	f := flag.NewFlagSet("argo app verify", flag.ContinueOnError)
	arch := f.String("arch", "arm64", "arm64 或 amd64")
	asJSON := f.Bool("json", false, "输出 JSON")
	serve := f.Bool("serve", false, "同时校验运行中的本地 serve 更新接口")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError(errors.New("usage: argo app verify [--arch arm64|amd64] [--serve] [--json]"))
	}
	if !appupdate.ValidArch(*arch) {
		return usageError(appupdate.ErrInvalidArch)
	}
	verified, err := appupdate.Verify(*arch)
	if err != nil {
		return fmt.Errorf("更新目录校验失败：%w", err)
	}
	result := appVerifyResult{
		OK: true, Arch: *arch, Directory: verified.Directory,
		Manifest: verified.Manifest, ZIPEntries: verified.Entries,
	}
	if *serve {
		port, tokenPath, err := runningServeTarget()
		if err != nil {
			return err
		}
		token, err := readServeToken(tokenPath)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), appVerifyTimeout)
		defer cancel()
		online, err := verifyAppServe(ctx, port, token, verified.Manifest)
		if err != nil {
			return fmt.Errorf("serve 更新接口校验失败：%w", err)
		}
		result.Serve = &online
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(result)
	}
	m := verified.Manifest
	fmt.Fprintf(stdout, "校验通过：Argo 更新包（%s）\n", m.Arch)
	fmt.Fprintf(stdout, "  目录：%s\n", verified.Directory)
	fmt.Fprintf(stdout, "  版本：%s（build %s）\n", m.Version, m.Build)
	fmt.Fprintf(stdout, "  文件：%s\n", m.File)
	fmt.Fprintf(stdout, "  大小：%s（与索引一致）\n", humanBytes(m.Size))
	fmt.Fprintf(stdout, "  sha256：%s（与索引一致）\n", m.SHA256)
	fmt.Fprintf(stdout, "  ZIP：完整（%d 个条目，CRC 全部通过）\n", verified.Entries)
	if result.Serve != nil {
		fmt.Fprintf(stdout, "  serve：latest %d，Range %d（%s）\n",
			result.Serve.LatestStatus, result.Serve.RangeStatus, result.Serve.ContentRange)
	} else {
		fmt.Fprintln(stdout, "  serve：未检查（需要时加 --serve）")
	}
	return nil
}

func verifyAppServe(ctx context.Context, port int, token string, want appupdate.Manifest) (appVerifyServeResult, error) {
	var result appVerifyServeResult
	if port < 1 || port > 65535 {
		return result, fmt.Errorf("serve 端口无效：%d", port)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}
	base := "http://127.0.0.1:" + strconv.Itoa(port)
	query := "?arch=" + want.Arch

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/app/latest"+query, nil)
	if err != nil {
		return result, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return result, fmt.Errorf("连接 latest 失败：%w", err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return result, appVerifyStatusError("latest", resp)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	closeErr := resp.Body.Close()
	if readErr != nil {
		return result, fmt.Errorf("读取 latest 失败：%w", readErr)
	}
	if closeErr != nil {
		return result, fmt.Errorf("关闭 latest 响应失败：%w", closeErr)
	}
	if len(body) > 1<<20 {
		return result, errors.New("latest 响应超过 1 MiB")
	}
	var got appupdate.Manifest
	if err := json.Unmarshal(body, &got); err != nil {
		return result, fmt.Errorf("latest 不是有效 JSON：%w", err)
	}
	if err := got.Validate(); err != nil {
		return result, fmt.Errorf("latest manifest 无效：%w", err)
	}
	if got != want {
		return result, errors.New("latest manifest 与磁盘索引不一致（发布可能正在变化，请重跑校验）")
	}
	result.LatestStatus = resp.StatusCode

	req, err = http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/app/download"+query, nil)
	if err != nil {
		return result, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Range", "bytes=0-0")
	req.Header.Set("If-Match", strconv.Quote(want.SHA256))
	resp, err = client.Do(req)
	if err != nil {
		return result, fmt.Errorf("连接 download 失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		return result, appVerifyStatusError("download Range", resp)
	}
	body, err = io.ReadAll(io.LimitReader(resp.Body, 2))
	if err != nil {
		return result, fmt.Errorf("读取 Range 响应失败：%w", err)
	}
	if len(body) != 1 {
		return result, fmt.Errorf("Range 响应应恰好有 1 字节，实际 %d", len(body))
	}
	wantRange := fmt.Sprintf("bytes 0-0/%d", want.Size)
	if gotRange := resp.Header.Get("Content-Range"); gotRange != wantRange {
		return result, fmt.Errorf("Content-Range 是 %q，应为 %q", gotRange, wantRange)
	}
	if gotLength := resp.Header.Get("Content-Length"); gotLength != "1" {
		return result, fmt.Errorf("Range Content-Length 是 %q，应为 1", gotLength)
	}
	wantETag := strconv.Quote(want.SHA256)
	if gotETag := resp.Header.Get("ETag"); gotETag != wantETag {
		return result, fmt.Errorf("ETag 是 %q，应为 %q", gotETag, wantETag)
	}
	result.RangeStatus = resp.StatusCode
	result.ContentRange = wantRange
	result.ETag = wantETag
	return result, nil
}

func appVerifyStatusError(endpoint string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var detail struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &detail) == nil && detail.Error != "" {
		return fmt.Errorf("%s 返回 HTTP %d：%s", endpoint, resp.StatusCode, detail.Error)
	}
	return fmt.Errorf("%s 返回 HTTP %d", endpoint, resp.StatusCode)
}
