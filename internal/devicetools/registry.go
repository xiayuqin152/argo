package devicetools

import (
	"os/exec"
	"sort"
)

// lookPath wraps exec.LookPath so the resolution rule stays in this package.
func lookPath(bin string) string {
	if p, err := exec.LookPath(bin); err == nil {
		return p
	}
	return ""
}

// Plugin describes one managed device tool the way the settings UI and the
// update/manifest layer need to present it. It is the read-only face of a
// registered Spec plus the runtime resolution (installed path/source), so
// callers never reach into a tool-specific package (adbtools, future ios…).
//
// This is Argo's lightweight plugin model: a "plugin" is a versioned,
// checksum-pinned, independently updatable tool bundle with a stable ID. It
// intentionally covers binary tool plugins (the real need today) rather than
// a general JS/UI plugin runtime, which would add complexity with no consumer.
type Plugin struct {
	ID          string   `json:"id"`
	Version     string   `json:"version"`
	Platform    string   `json:"platform"`    // "android" | "ios" | "other"
	BinRelPaths []string `json:"binRelPaths"` // executables the bundle provides
	Builtin     bool     `json:"builtin"`     // true: ships inside Argo, nothing to download
	Installed   string   `json:"installed"`   // absolute path when a binary is installed
	Source      string   `json:"source"`      // managed | path | missing | builtin
	Supported   bool     `json:"supported"`   // false when no archive exists for this GOOS-GOARCH
}

// Registry is the process-wide catalog of managed device-tool plugins. Tools
// register their Spec (and, for built-in protocols, a marker) at init; the
// device-tools HTTP layer and settings page enumerate through it instead of
// hard-coding each tool.
type Registry struct {
	specs    map[string]Spec
	builtins map[string]bool // IDs that are native in-process protocols
	platform func() Platform
}

// NewRegistry builds an empty registry. Production code uses the shared
// DefaultRegistry; tests construct their own.
func NewRegistry() *Registry {
	return &Registry{
		specs:    map[string]Spec{},
		builtins: map[string]bool{},
		platform: CurrentPlatform,
	}
}

// Register adds (or replaces) a downloadable tool plugin.
func (r *Registry) Register(s Spec) { r.specs[s.PublicIDString()] = s }

// MarkBuiltin records an ID as a native, in-process capability with no binary
// (e.g. iOS usbmux). It still appears in listings so the UI can show it as
// ready.
func (r *Registry) MarkBuiltin(id string) { r.builtins[id] = true }

// Plugin resolves one ID to its presentable state. Unknown IDs report
// Supported=false with no error so callers can render the full catalog.
func (r *Registry) Plugin(id string) Plugin {
	if r.builtins[id] {
		return Plugin{ID: id, Version: "builtin", Platform: platformOf(id), Builtin: true, Source: "builtin", Supported: true}
	}
	s, ok := r.Spec(id)
	if !ok {
		return Plugin{ID: id, Supported: false, Source: "missing"}
	}
	out := Plugin{ID: s.PublicIDString(), Version: s.Version, Platform: platformOf(s.PublicIDString()), BinRelPaths: s.BinRelPaths, Supported: true}
	if _, err := s.ArtifactFor(r.platform()); err != nil {
		out.Supported = false
	}
	// Resolution mirrors adbtools' precedence: pinned install first, then a
	// same-named binary on PATH. Tool packages expose their primary binary as
	// BinRelPaths[0].
	if len(s.BinRelPaths) > 0 {
		if installed := s.InstalledBinary(s.BinRelPaths[0]); installed != "" {
			out.Installed, out.Source = installed, "managed"
			return out
		}
		if onPath := lookPath(s.BinRelPaths[0]); onPath != "" {
			out.Installed, out.Source = onPath, "path"
			return out
		}
	}
	out.Source = "missing"
	return out
}

// List returns every registered plugin sorted by ID for stable rendering.
func (r *Registry) List() []Plugin {
	keys := make([]string, 0, len(r.specs)+len(r.builtins))
	seen := map[string]bool{}
	for id := range r.specs {
		keys = append(keys, id)
		seen[id] = true
	}
	for id := range r.builtins {
		if !seen[id] {
			keys = append(keys, id)
		}
	}
	out := make([]Plugin, 0, len(keys))
	for _, id := range keys {
		out = append(out, r.Plugin(id))
	}
	// Sort by the public ID so rendering order is stable regardless of the
	// on-disk directory name (e.g. package "platform-tools" presents as "adb").
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Spec returns the registered spec for a downloadable plugin, false when the
// ID is unknown or built-in. The manifest/update layer uses this.
func (r *Registry) Spec(id string) (Spec, bool) {
	s, ok := r.specs[id]
	if !ok {
		for _, spec := range r.specs {
			if spec.ID == id {
				return spec, true
			}
		}
	}
	return s, ok
}

// platformOf maps a plugin ID to the mobile platform it serves. It is data the
// tool owns conceptually; keeping the small map here avoids dragging platform
// enums into every Spec. Unknown IDs fall back to "other".
func platformOf(id string) string {
	switch id {
	case "adb", "platform-tools":
		return "android"
	case "usbmux":
		return "ios"
	default:
		return "other"
	}
}
