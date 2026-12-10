// Package extmgr discovers, supervises, and bridges out-of-process Argo
// extensions installed under $XDG_DATA_HOME/argo/extensions/<id>/,
// $XDG_DATA_HOME/loom/extensions/<id>/, or $ARGO_EXTENSIONS_DIR.
package extmgr

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"

	"loom/internal/paths"
)

const ManifestFile = "argo-extension.json"

// EnvDir overrides the extensions root directory. Empty uses the default XDG
// data path; "-" or "none" disables discovery completely.
const EnvDir = "ARGO_EXTENSIONS_DIR"

var validIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// Manifest describes one installed extension's runtime and contributions.
type Manifest struct {
	ID          string      `json:"id"`
	Name        string      `json:"name"`
	Version     string      `json:"version"`
	Runtime     RuntimeSpec `json:"runtime"`
	Contributes Contributes `json:"contributes"`
}

// RuntimeSpec declares platform binaries for the daemon and CLI entrypoints.
type RuntimeSpec struct {
	Commands    map[string][]string `json:"commands,omitempty"`
	CLICommands map[string][]string `json:"cli_commands,omitempty"`
	HealthPath  string              `json:"health_path,omitempty"`
}

// Contributes declares the host extension points this extension participates in.
type Contributes struct {
	API                  *APISpec           `json:"api,omitempty"`
	CLI                  *CLISpec           `json:"cli,omitempty"`
	CapabilitiesEndpoint string             `json:"capabilities_endpoint,omitempty"`
	Control              *ControlSpec       `json:"control,omitempty"`
	MRBackend            bool               `json:"mr_backend,omitempty"`
	WorktreeProtection   bool               `json:"worktree_protection,omitempty"`
	TitleScrubber        bool               `json:"title_scrubber,omitempty"`
	ConfigSwitches       []ConfigSwitchDef  `json:"config_switches,omitempty"`
	AutomationFailures   []string           `json:"automation_failures,omitempty"`
	NotifyBuilds         bool               `json:"notify_builds,omitempty"`
	DoctorToolsEndpoint  string             `json:"doctor_tools_endpoint,omitempty"`
	CredentialChecks     []CredentialCheck  `json:"credential_checks,omitempty"`
	DomainCleanup        *DomainCleanupSpec `json:"domain_cleanup,omitempty"`
	MRBadgePath          string             `json:"mr_badge_path,omitempty"`
	Web                  *WebSpec           `json:"web,omitempty"`
	VSCode               *VSCodeSpec        `json:"vscode,omitempty"`
	CLIRules             string             `json:"cli_rules,omitempty"`
	AgentPrompts         *AgentPromptsSpec  `json:"agent_prompts,omitempty"`
	HealRulesFile        string             `json:"heal_rules_file,omitempty"`
}

type APISpec struct {
	Prefixes []string `json:"prefixes,omitempty"`
	SSEPaths []string `json:"sse_paths,omitempty"`
}

type CLISpec struct {
	Command string `json:"command"`
	Help    string `json:"help,omitempty"`
}

type ControlSpec struct {
	Prefixes            []string `json:"prefixes,omitempty"`
	TaskReadonlyMethods []string `json:"task_readonly_methods,omitempty"`
}

type ConfigSwitchDef struct {
	Key   string `json:"key"`
	Label string `json:"label"`
}

type CredentialCheck struct {
	CLI      string `json:"cli"`
	Endpoint string `json:"endpoint"`
	Label    string `json:"label"`
	Fix      string `json:"fix,omitempty"`
}

type DomainCleanupSpec struct {
	StatePath  string `json:"state_path"`
	AckPath    string `json:"ack_path"`
	EventsPath string `json:"events_path,omitempty"`
}

type WebSpec struct {
	Dir    string        `json:"dir"`
	Entry  string        `json:"entry"`
	Styles []WebStyleDef `json:"styles,omitempty"`
}

type WebStyleDef struct {
	Path string `json:"path"`
	Cap  string `json:"cap,omitempty"`
}

type VSCodeSpec struct {
	Dir           string   `json:"dir"`
	Entry         string   `json:"entry"`
	EnvEndpoint   string   `json:"env_endpoint,omitempty"`
	BridgeMethods []string `json:"bridge_methods,omitempty"`
}

type AgentPromptsSpec struct {
	LeadAppendFile string `json:"lead_append_file,omitempty"`
}

// Installed represents one discovered extension on disk.
type Installed struct {
	Dir      string
	Manifest Manifest
}

// ExtensionsDirs returns the ordered extensions root directories to scan, or
// nil if discovery is disabled. By default $XDG_DATA_HOME/argo/extensions is
// searched before $XDG_DATA_HOME/loom/extensions.
func ExtensionsDirs() []string {
	if raw, ok := os.LookupEnv(EnvDir); ok {
		raw = strings.TrimSpace(raw)
		if raw == "" || raw == "-" || strings.EqualFold(raw, "none") {
			return nil
		}
		return []string{raw}
	}
	// Under testisolate, XDG_DATA_HOME points into an isolated temp directory,
	// so tests remain hermetic unless they install an extension or set ARGO_EXTENSIONS_DIR.
	dataDir, err := paths.DataDir()
	if err != nil {
		return nil
	}
	argoDir := filepath.Join(filepath.Dir(dataDir), "argo", "extensions")
	loomDir := filepath.Join(dataDir, "extensions")
	if argoDir == loomDir {
		return []string{argoDir}
	}
	return []string{argoDir, loomDir}
}

// ExtensionsDir returns the primary active extensions directory, or "" if disabled.
func ExtensionsDir() string {
	dirs := ExtensionsDirs()
	if len(dirs) == 0 {
		return ""
	}
	return dirs[0]
}

// Discover scans ExtensionsDirs for valid extension manifests, deduplicating
// across directories by ID (preferring earlier directories) and ordered by ID.
func Discover() ([]Installed, error) {
	return DiscoverInDirs(ExtensionsDirs()...)
}

// DiscoverIn scans dir for <subdir>/argo-extension.json manifests.
func DiscoverIn(dir string) ([]Installed, error) {
	return DiscoverInDirs(dir)
}

// DiscoverInDirs scans dirs in priority order for <subdir>/argo-extension.json
// manifests. Duplicate IDs within a single directory are an error; duplicates
// across directories prefer the first directory in which the ID appeared.
func DiscoverInDirs(dirs ...string) ([]Installed, error) {
	var out []Installed
	globalSeen := map[string]bool{}
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		entries, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		dirSeen := map[string]bool{}
		for _, ent := range entries {
			if !ent.IsDir() {
				continue
			}
			extDir := filepath.Join(dir, ent.Name())
			manifestPath := filepath.Join(extDir, ManifestFile)
			b, err := os.ReadFile(manifestPath)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", manifestPath, err)
			}
			var m Manifest
			if err := json.Unmarshal(b, &m); err != nil {
				return nil, fmt.Errorf("parse %s: %w", manifestPath, err)
			}
			if !validIDRE.MatchString(m.ID) {
				return nil, fmt.Errorf("%s: invalid extension id %q", manifestPath, m.ID)
			}
			if dirSeen[m.ID] {
				return nil, fmt.Errorf("duplicate extension id %q", m.ID)
			}
			dirSeen[m.ID] = true
			if globalSeen[m.ID] {
				continue
			}
			globalSeen[m.ID] = true
			out = append(out, Installed{Dir: extDir, Manifest: m})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Manifest.ID < out[j].Manifest.ID })
	return out, nil
}

// platformCommand selects GOOS-GOARCH or "default" argv and resolves relative
// executable paths under extDir.
func platformCommand(extDir string, table map[string][]string) ([]string, bool) {
	if len(table) == 0 {
		return nil, false
	}
	key := runtime.GOOS + "-" + runtime.GOARCH
	argv := table[key]
	if len(argv) == 0 {
		argv = table["default"]
	}
	if len(argv) == 0 {
		return nil, false
	}
	out := append([]string(nil), argv...)
	if !filepath.IsAbs(out[0]) && strings.Contains(out[0], "/") {
		out[0] = filepath.Join(extDir, filepath.FromSlash(out[0]))
	}
	return out, true
}

// safeSubpath resolves rel under base and rejects path traversal.
func safeSubpath(base, rel string) (string, error) {
	if rel == "" || filepath.IsAbs(rel) {
		return "", fmt.Errorf("invalid relative path %q", rel)
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes extension dir: %q", rel)
	}
	full := filepath.Join(base, clean)
	baseClean := filepath.Clean(base)
	if full != baseClean && !strings.HasPrefix(full, baseClean+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes extension dir: %q", rel)
	}
	return full, nil
}
