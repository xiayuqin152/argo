package devicetools

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Manifest is the remotely published index of managed device tools. Argo
// fetches one JSON document over HTTPS (through the shared proxy policy) and
// compares each tool's pinned Version against the manifest entry to decide
// whether a self-update is available. The document itself is small and
// versioned; archives keep their own per-artifact SHA256 pins, so a manifest
// only needs to name the current version and where its archives live.
type Manifest struct {
	// SchemaVersion lets the parser reject documents from an incompatible
	// future format. Only 1 is defined now.
	SchemaVersion int                     `json:"schemaVersion"`
	Tools         map[string]ManifestTool `json:"tools"`
}

// ManifestTool is one tool entry in the remote index, keyed by Spec.ID.
type ManifestTool struct {
	Version   string                 `json:"version"`
	Platforms map[string]ManifestArc `json:"platforms"`
	// MinAppVersion, when set, hides updates that need a newer Argo than the
	// running build, so an old app never downloads an archive it cannot use.
	MinAppVersion string `json:"minAppVersion,omitempty"`
}

// ManifestArc is one platform archive descriptor. The platform key is
// "GOOS-GOARCH" (e.g. "linux-amd64").
type ManifestArc struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// CurrentSchemaVersion is the only manifest format this build understands.
const CurrentSchemaVersion = 1

// ParseManifest decodes and validates a manifest document.
func ParseManifest(raw []byte) (Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Manifest{}, fmt.Errorf("设备工具清单不是合法 JSON：%w", err)
	}
	if m.SchemaVersion != CurrentSchemaVersion {
		return Manifest{}, fmt.Errorf("设备工具清单版本 %d 不受支持（需要 %d）", m.SchemaVersion, CurrentSchemaVersion)
	}
	if len(m.Tools) == 0 {
		return Manifest{}, fmt.Errorf("设备工具清单里没有任何工具")
	}
	for id, t := range m.Tools {
		if !component.MatchString(t.Version) {
			return Manifest{}, fmt.Errorf("工具 %s 缺少 version", id)
		}
		if t.MinAppVersion != "" && !component.MatchString(t.MinAppVersion) {
			return Manifest{}, fmt.Errorf("工具 %s 的最低应用版本无效", id)
		}
		for _, arc := range t.Platforms {
			u, err := url.Parse(arc.URL)
			checksum, checksumErr := hex.DecodeString(arc.SHA256)
			if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || checksumErr != nil || len(checksum) != 32 || arc.Size <= 0 || arc.Size > 128<<20 {
				return Manifest{}, fmt.Errorf("工具 %s 的归档 URL、SHA256 或大小无效", id)
			}
		}
	}
	return m, nil
}

var defaultManifestClient = &http.Client{Timeout: 30 * time.Second}

// FetchManifest retrieves and parses the manifest at url using the supplied
// HTTP client (callers pass one built with the shared proxy policy). A nil
// client uses a dedicated 30s-timeout HTTP client.
func FetchManifest(ctx context.Context, client *http.Client, endpoint string) (Manifest, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return Manifest{}, fmt.Errorf("设备工具清单必须使用 HTTPS 地址")
	}
	if client == nil {
		client = defaultManifestClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return Manifest{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return Manifest{}, fmt.Errorf("拉取设备工具清单失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return Manifest{}, fmt.Errorf("设备工具清单返回 HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20)) // manifests are tiny; cap at 2 MiB
	if err != nil {
		return Manifest{}, err
	}
	return ParseManifest(raw)
}

// CompareVersion reports whether candidate is newer than current. It parses
// dotted numeric versions (e.g. 37.0.1 vs 37.1.0) component by component;
// non-numeric suffixes fall back to a string comparison so unknown formats
// never silently compare equal.
func CompareVersion(candidate, current string) int {
	cp := strings.FieldsFunc(candidate, isVersionSep)
	cu := strings.FieldsFunc(current, isVersionSep)
	n := len(cp)
	if len(cu) > n {
		n = len(cu)
	}
	for i := 0; i < n; i++ {
		a, b := "0", "0"
		if i < len(cp) {
			a = cp[i]
		}
		if i < len(cu) {
			b = cu[i]
		}
		an, aerr := strconv.Atoi(a)
		bn, berr := strconv.Atoi(b)
		if aerr != nil || berr != nil {
			return strings.Compare(candidate, current)
		}
		if an != bn {
			return an - bn
		}
	}
	return 0
}

func isVersionSep(r rune) bool { return r == '.' || r == '-' || r == '_' }

// Update describes an available newer tool version, or nil when up to date.
type Update struct {
	ID      string
	Version string
	Arc     ManifestArc
}

// CheckUpdate looks up id in the manifest and returns an Update when the
// published version is newer than the spec's pinned Version and ships an
// archive for the running platform.
func (m Manifest) CheckUpdate(s Spec, appVersion ...string) (*Update, error) {
	t, ok := m.Tools[s.ID]
	if !ok {
		return nil, nil // tool not managed by this manifest: nothing to offer
	}
	if t.MinAppVersion != "" && (len(appVersion) == 0 || appVersion[0] == "dev" || CompareVersion(t.MinAppVersion, appVersion[0]) > 0) {
		return nil, fmt.Errorf("设备工具 %s 需要 Argo %s 或更新版本", s.PublicIDString(), t.MinAppVersion)
	}
	if CompareVersion(t.Version, s.Version) <= 0 {
		return nil, nil
	}
	arc, ok := t.Platforms[CurrentPlatform().GOOS+"-"+CurrentPlatform().GOARCH]
	if !ok {
		return nil, fmt.Errorf("新版本 %s 没有当前平台的归档", t.Version)
	}
	if strings.TrimSpace(arc.URL) == "" || strings.TrimSpace(arc.SHA256) == "" {
		return nil, fmt.Errorf("新版本 %s 的归档缺少 URL 或校验和", t.Version)
	}
	return &Update{ID: s.ID, Version: t.Version, Arc: arc}, nil
}
