package binname

import "testing"

// The daemon is argo; machines upgraded from 1.0.9 still have loomd-named
// files and processes, so recognition accepts both and nothing else.
func TestIsAcceptsBothNamesOnly(t *testing.T) {
	for base, want := range map[string]bool{
		"argo": true, "loomd": true,
		"argo-cli": false, "Argo": false, "loom": false, "loomd.log": false, "argo.service": false, "": false,
	} {
		if got := Is(base); got != want {
			t.Errorf("Is(%q) = %v, want %v", base, got, want)
		}
	}
	for path, want := range map[string]bool{
		"/home/u/.local/bin/argo":                            true,
		"/home/u/.local/share/loom/bin/1.0.9-abcdef12/loomd": true,
		"/home/u/src/argo/main.go":                           false,
		"/opt/loomd/run":                                     false,
	} {
		if got := IsPath(path); got != want {
			t.Errorf("IsPath(%q) = %v, want %v", path, got, want)
		}
	}
}
