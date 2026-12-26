// Package fetch downloads pinned release files (api.md v1.8): the dev machine
// fetches ripgrep and openvscode-server itself instead of the Mac app
// shipping them. Every file has a fixed URL and sha256; a download that does
// not match is deleted and never used.
//
// Proxy selection is owned by network.go: an explicit env/custom/off setting,
// stored in ~/.config/loom/config.json "network". The same selection is used
// by downloads and by the gateway's browser egress (connect).
package fetch

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"loom/internal/configfile"
)

// File is one pinned download.
type File struct {
	URL    string
	SHA256 string
	// Max bytes accepted; 0 means 1 GiB.
	Max int64
}

// Progress receives bytes written so far and the total (0 when unknown).
type Progress func(done, total int64)

// ErrChecksum means the downloaded or given file is not the pinned one.
var ErrChecksum = errors.New("sha256 不一致")

// ConfigPath is the Argo config.json, honoring an explicit XDG_CONFIG_HOME.
func ConfigPath() (string, error) {
	return configfile.Path()
}

func parseProxy(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		// A malformed URL can contain a password that redact cannot parse.
		return nil, errors.New("代理地址无效（如 http://127.0.0.1:7890）")
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return nil, errors.New("代理端口必须在 1 到 65535 之间")
		}
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
		return u, nil
	}
	return nil, fmt.Errorf("「%s」的协议只能是 http、https、socks5 或 socks5h", redact(raw))
}

// redact drops a password from a proxy URL before it is printed.
func redact(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.User != nil {
		u.User = url.User(u.User.Username())
		return u.String()
	}
	return raw
}

// Client is the HTTP client used by Download; tests replace it.
var Client = func(proxy func(*http.Request) (*url.URL, error)) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = proxy
	tr.ResponseHeaderTimeout = 60 * time.Second
	return &http.Client{Transport: tr}
}

// Download fetches f into dir and returns the path of the verified file
// (named after the URL's last segment). A file already there with the right
// hash is reused. The partial file lives under a random hidden name in dir
// and is removed on any failure.
func Download(ctx context.Context, f File, dir string, progress Progress) (string, error) {
	name := filepath.Base(f.URL)
	if name == "." || name == "/" || strings.HasPrefix(name, ".") {
		return "", fmt.Errorf("内部错误：下载地址 %s 没有文件名", f.URL)
	}
	dest := filepath.Join(dir, name)
	if err := Verify(dest, f.SHA256); err == nil {
		if progress != nil {
			info, err := os.Stat(dest)
			if err != nil {
				return "", err
			}
			progress(info.Size(), info.Size())
		}
		return dest, nil
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	proxy, via, err := ProxyFunc()
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.URL, nil)
	if err != nil {
		return "", err
	}
	client := Client(proxy)
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("下载 %s 失败（%s）：%v；远程不能直接访问公网时，请设置 HTTPS_PROXY 或运行 argo setup --proxy 配置代理", f.URL, via, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("下载 %s 失败（%s）：HTTP %d", f.URL, via, resp.StatusCode)
	}
	limit := f.Max
	if limit <= 0 {
		limit = 1 << 30
	}
	if resp.ContentLength > limit {
		return "", fmt.Errorf("下载 %s 失败：大小 %d 超过上限 %d", f.URL, resp.ContentLength, limit)
	}
	tmp := filepath.Join(dir, "."+name+"."+randomHex())
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	ok := false
	defer func() {
		if !ok {
			out.Close()
			os.Remove(tmp)
		}
	}()
	h := sha256.New()
	w := &counter{w: io.MultiWriter(out, h), total: max(resp.ContentLength, 0), progress: progress}
	n, err := io.Copy(w, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return "", fmt.Errorf("下载 %s 中断：%w", f.URL, err) // %w: a full disk stays recognisable (IN-07)
	}
	if n > limit {
		return "", fmt.Errorf("下载 %s 失败：超过大小上限 %d", f.URL, limit)
	}
	// EOF makes an unknown Content-Length known. The consumer can now show
	// verification/installation instead of leaving the UI in download state.
	if progress != nil {
		progress(n, n)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != f.SHA256 {
		return "", fmt.Errorf("%s 的 %w：得到 %s，应为 %s，已删除", name, ErrChecksum, got, f.SHA256)
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, dest); err != nil {
		return "", err
	}
	ok = true
	return dest, nil
}

// Verify checks a local file against a pinned sha256.
func Verify(path, want string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("%s 的 %w：得到 %s，应为 %s", filepath.Base(path), ErrChecksum, got, want)
	}
	return nil
}

type counter struct {
	w        io.Writer
	done     int64
	total    int64
	progress Progress
	last     time.Time
}

func (c *counter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.done += int64(n)
	if c.progress != nil && (time.Since(c.last) >= 200*time.Millisecond || c.done == c.total) {
		c.last = time.Now()
		c.progress(c.done, c.total)
	}
	return n, err
}

func randomHex() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
