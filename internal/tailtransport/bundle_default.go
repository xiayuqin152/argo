//go:build !tailcatbundle

package tailtransport

import "errors"

func Helper(dir string) (string, error) {
	return "", errors.New("Tailcat helper is not bundled: build argo with scripts/build-argo.sh (Go 1.27.1 required)")
}
