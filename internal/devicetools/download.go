package devicetools

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

var defaultDownloadClient = &http.Client{
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ResponseHeaderTimeout: 60 * time.Second,
	},
}

// Download verifies the publisher's checksum before the installer sees bytes.
// The caller owns removal of the temporary archive returned on success.
func Download(ctx context.Context, client *http.Client, art Artifact, dir string) (string, error) {
	if art.Size <= 0 || art.Size > 128<<20 {
		return "", fmt.Errorf("设备工具归档大小无效")
	}
	if client == nil {
		client = defaultDownloadClient
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, "GET", art.URL, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("设备工具下载返回 HTTP %d", resp.StatusCode)
	}
	f, err := os.CreateTemp(dir, ".device-tool-*.zip")
	if err != nil {
		return "", err
	}
	ok := false
	defer func() {
		f.Close()
		if !ok {
			os.Remove(f.Name())
		}
	}()
	if _, err := io.Copy(f, io.LimitReader(resp.Body, art.Size+1)); err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if err := art.Verify(f.Name()); err != nil {
		return "", err
	}
	ok = true
	return f.Name(), nil
}
