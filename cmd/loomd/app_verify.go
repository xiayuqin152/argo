package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"loom/internal/appupdate"
	"loom/internal/auth"
	"loom/internal/paths"
	"loom/internal/procid"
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
		port, tokenPath, err := appVerifyServeTarget()
		if err != nil {
			return err
		}
		token, err := appVerifyToken(tokenPath)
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

func resolveVerifiedTokenPath(state string, pid int, start string, tokenFile string) (string, error) {
	if tokenFile == "" {
		return filepath.Join(state, "token"), nil
	}
	if filepath.IsAbs(tokenFile) {
		return filepath.Clean(tokenFile), nil
	}
	cwd := procid.Cwd(pid)
	if cwd == "" || procid.Start(pid) != start {
		return "", fmt.Errorf("无法解析相对路径 --token-file %q", tokenFile)
	}
	return filepath.Join(cwd, tokenFile), nil
}

func appVerifyServeTarget() (int, string, error) {
	state, err := paths.StateDir()
	if err != nil {
		return 0, "", err
	}
	localBody, localErr := os.ReadFile(filepath.Join(state, "serve-local.json"))
	if localErr == nil {
		var s localStatus
		if err := json.Unmarshal(localBody, &s); err != nil {
			return 0, "", fmt.Errorf("解析本地 serve 状态失败：%w", err)
		}
		rec, err := verifyRecordedLocalServe(s)
		if err != nil {
			return 0, "", fmt.Errorf("本地 serve 身份校验失败：%w", err)
		}
		tokenPath, err := resolveVerifiedTokenPath(state, s.PID, s.Start, rec.tokenFile)
		if err != nil {
			return 0, "", err
		}
		return s.Port, tokenPath, nil
	} else if !errors.Is(localErr, os.ErrNotExist) {
		return 0, "", fmt.Errorf("读取本地 serve 状态失败：%w", localErr)
	}

	pidBody, pidErr := os.ReadFile(filepath.Join(state, "loomd.pid"))
	execBody, execErr := os.ReadFile(filepath.Join(state, "loomd.exec"))
	if errors.Is(pidErr, os.ErrNotExist) && errors.Is(execErr, os.ErrNotExist) {
		return 0, "", errors.New("argo serve 未运行；无法执行 --serve 在线校验")
	}
	if pidErr != nil || execErr != nil {
		return 0, "", fmt.Errorf("serve 身份记录不完整：pid=%v，exec=%v", pidErr, execErr)
	}
	fields := strings.Fields(string(pidBody))
	if len(fields) != 3 {
		return 0, "", errors.New("serve 身份记录不完整")
	}
	pid, pidErr := strconv.Atoi(fields[0])
	port, portErr := strconv.Atoi(fields[1])
	if pidErr != nil || portErr != nil || pid <= 0 || port <= 0 {
		return 0, "", errors.New("serve 身份记录中的 pid 或端口无效")
	}
	start := fields[2]
	exec := strings.TrimSpace(string(execBody))
	rec, err := verifyRecordedLoomdProcess(pid, start, exec, "serve", port, false)
	if err != nil {
		return 0, "", fmt.Errorf("serve 身份校验失败：%w", err)
	}
	tokenPath, err := resolveVerifiedTokenPath(state, pid, start, rec.tokenFile)
	if err != nil {
		return 0, "", err
	}
	return port, tokenPath, nil
}

// appVerifyToken deliberately does not use auth.LoadToken: a read-only verify
// must never create a missing token or its parent directories.
func appVerifyToken(path string) (string, error) {
	if path == "" {
		state, err := paths.StateDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(state, "token")
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("读取 serve token 失败：%w", err)
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("serve token 不是普通文件")
	}
	if info.Mode().Perm()&0077 != 0 {
		return "", fmt.Errorf("serve token 对其他用户可读（权限 %v）", info.Mode().Perm())
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return "", errors.New("serve token 属于其他用户")
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("读取 serve token 失败：%w", err)
	}
	token := strings.TrimSpace(string(body))
	if !auth.ValidToken(token) {
		return "", errors.New("serve token 内容无效")
	}
	return token, nil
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
