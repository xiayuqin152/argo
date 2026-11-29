package testisolate

import (
	"encoding/json"
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	var code int
	if os.Getenv("ARGO_GATE_OWNER_CASE") != "" {
		// The lifecycle regression owns this helper and its sibling reader
		// directly. Do not create an un-waitable watcher in its fatal paths.
		code = Helper(m.Run)
	} else {
		code = Main(m.Run)
	}
	if path := os.Getenv("LOOM_MAIN_EXIT_RECEIPT"); path != "" {
		// Observe the defaults after Main returns, when late goroutines may
		// still run. This writes only the parent's explicit receipt path.
		roots := map[string]string{}
		for _, key := range privateEnvKeys {
			roots[key] = os.Getenv(key)
		}
		b, err := json.Marshal(roots)
		if err != nil {
			os.Exit(2)
		}
		if err := os.WriteFile(path, b, 0600); err != nil {
			os.Exit(2)
		}
	}
	os.Exit(code)
}
