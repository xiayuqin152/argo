package vscode

// The workbench HTML embeds its construction options in the
// #vscode-workbench-web-configuration meta tag. The browser bootstrap spreads
// that JSON into the workbench options; WorkspaceConfigurationService registers
// options.configurationDefaults before it initializes user/workspace settings.
// Injecting here makes the official AI-disable defaults effective on the first
// layout, before Chat/agent initialization, without writing User/settings.json.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"
)

const workbenchConfigMetaID = `id="vscode-workbench-web-configuration"`

type workbenchDocumentContextKey struct{}

var workbenchConfigurationDefaults = map[string]any{
	"chat.disableAIFeatures":                       true,
	"workbench.secondarySideBar.defaultVisibility": "hidden",
	"workbench.startupEditor":                      "none",
	"telemetry.telemetryLevel":                     "off",
	"workbench.enableExperiments":                  false,
}

// Argo's resolved :root color-scheme is inherited by the editor iframe,
// including cross-origin hosts. VS Code follows live changes itself; the page
// also confirms the actual startup theme while older configuration is cached.
// Use the same settings at bootstrap and in the frame's private workspace:
// User/settings.json stays untouched, even when it disables auto detection.
func workbenchAppearanceSettings() map[string]any {
	return map[string]any{
		"workbench.colorTheme":               "Default Dark+",
		"window.autoDetectColorScheme":       true,
		"workbench.preferredDarkColorTheme":  "Default Dark+",
		"workbench.preferredLightColorTheme": "Default Light+",
	}
}

func isWorkbenchDocumentPath(path string) bool {
	return path == "/vscode/" || path == "/vscode"
}

// injectWorkbenchConfigurationDefaults rewrites only the workbench meta's
// data-settings JSON. HTML entities are decoded before JSON parsing and the
// replacement is HTML-escaped; all other bytes and options are retained.
func injectWorkbenchConfigurationDefaults(body []byte) ([]byte, error) {
	id := []byte(workbenchConfigMetaID)
	idAt := bytes.Index(body, id)
	if idAt < 0 {
		return nil, errors.New("workbench 配置 meta 缺失")
	}
	tagStart := bytes.LastIndex(body[:idAt], []byte("<meta"))
	if tagStart < 0 {
		return nil, errors.New("workbench 配置 meta 不完整")
	}
	tagEndRel := bytes.IndexByte(body[idAt:], '>')
	if tagEndRel < 0 {
		return nil, errors.New("workbench 配置 meta 未闭合")
	}
	tagEnd := idAt + tagEndRel + 1
	attr := []byte(`data-settings="`)
	attrRel := bytes.Index(body[idAt:tagEnd], attr)
	if attrRel < 0 {
		return nil, errors.New("workbench 配置 meta 缺少 data-settings")
	}
	valueStart := idAt + attrRel + len(attr)
	valueEndRel := bytes.IndexByte(body[valueStart:tagEnd], '"')
	if valueEndRel < 0 {
		return nil, errors.New("workbench 配置 data-settings 未闭合")
	}
	valueEnd := valueStart + valueEndRel

	decoded := html.UnescapeString(string(body[valueStart:valueEnd]))
	var options map[string]any
	if err := json.Unmarshal([]byte(decoded), &options); err != nil {
		return nil, fmt.Errorf("workbench 配置 JSON 无效: %w", err)
	}
	if options == nil {
		return nil, errors.New("workbench 配置不是 JSON 对象")
	}
	defaults, ok := options["configurationDefaults"]
	if !ok || defaults == nil {
		options["configurationDefaults"] = map[string]any{}
	} else if _, ok := defaults.(map[string]any); !ok {
		return nil, errors.New("workbench configurationDefaults 不是 JSON 对象")
	}
	for key, value := range workbenchConfigurationDefaults {
		options["configurationDefaults"].(map[string]any)[key] = value
	}
	for key, value := range workbenchAppearanceSettings() {
		options["configurationDefaults"].(map[string]any)[key] = value
	}
	encoded, err := json.Marshal(options)
	if err != nil {
		return nil, fmt.Errorf("workbench 配置编码失败: %w", err)
	}
	escaped := []byte(html.EscapeString(string(encoded)))

	out := make([]byte, 0, len(body)-(valueEnd-valueStart)+len(escaped))
	out = append(out, body[:valueStart]...)
	out = append(out, escaped...)
	out = append(out, body[valueEnd:]...)
	return out, nil
}

const maxWorkbenchHTMLBytes = 4 << 20

func injectWorkbenchResponse(resp *http.Response) error {
	if resp.Request == nil || resp.Request.Context().Value(workbenchDocumentContextKey{}) == nil {
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil // redirects/errors are normal proxy responses
	}
	if ct := resp.Header.Get("Content-Type"); ct == "" || !bytes.HasPrefix([]byte(ct), []byte("text/html")) {
		return nil // non-target resources and fake/test backends pass through
	}
	if enc := resp.Header.Get("Content-Encoding"); enc != "" && enc != "identity" {
		return fmt.Errorf("workbench 配置无法改写压缩响应: %s", enc)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxWorkbenchHTMLBytes+1))
	resp.Body.Close()
	if err != nil {
		return fmt.Errorf("读取 workbench HTML: %w", err)
	}
	if len(body) > maxWorkbenchHTMLBytes {
		return fmt.Errorf("workbench HTML 超过大小上限（%d 字节）", maxWorkbenchHTMLBytes)
	}
	rewritten, err := injectWorkbenchConfigurationDefaults(body)
	if err != nil {
		return err
	}
	if prefix, ok := resp.Request.Context().Value(keyPrefix{}).(string); ok {
		rewritten = keyNLS(rewritten, prefix)
	}
	resp.Body = io.NopCloser(bytes.NewReader(rewritten))
	resp.ContentLength = int64(len(rewritten))
	resp.Header.Set("Content-Length", strconv.Itoa(len(rewritten)))
	// The injected document contains a session/auth bootstrap and must not be
	// reused from a shared cache. Remove validators tied to the old body.
	resp.Header.Del("ETag")
	resp.Header.Del("Last-Modified")
	resp.Header.Set("Cache-Control", "no-store")
	return nil
}

// keyNLS points the workbench's translation script, which the server takes
// from the absolute nlsCoreBaseUrl it read at start, under the keyed prefix
// the document was requested with (BG27-01), so it carries the page key too.
func keyNLS(body []byte, prefix string) []byte {
	return bytes.Replace(body, []byte(`src="`+languagePackNLSBase), []byte(`src="`+prefix+strings.TrimPrefix(languagePackNLSBase, "/vscode")), 1)
}

// markWorkbenchDocument marks the upstream request with the exact response
// identity required for a safe HTML rewrite. It is called by rewrite before
// the Darwin /vscode prefix is removed.
// MarkWorkbenchDocument is the exported proxy hook used by the local editor
// spike harness; production manager wiring uses the same function.
func MarkWorkbenchDocument(pr *httputil.ProxyRequest) {
	markWorkbenchDocument(pr)
}

// InjectWorkbenchResponse is the exported response hook used by the local
// editor spike harness; production manager wiring uses the same function.
func InjectWorkbenchResponse(resp *http.Response) error {
	return injectWorkbenchResponse(resp)
}

func markWorkbenchDocument(pr *httputil.ProxyRequest) {
	// HEAD returns the document headers but no body; it must retain normal
	// proxy semantics and cannot carry the injected HTML.
	if pr.In.Method != http.MethodGet || !isWorkbenchDocumentPath(pr.In.URL.Path) {
		return
	}
	pr.Out = pr.Out.WithContext(context.WithValue(pr.Out.Context(), workbenchDocumentContextKey{}, true))
	// Avoid gzip/br and conditional 304: the proxy needs the actual HTML body.
	pr.Out.Header.Set("Accept-Encoding", "identity")
	pr.Out.Header.Del("If-None-Match")
	pr.Out.Header.Del("If-Modified-Since")
	pr.Out.Header.Del("If-Range")
}
