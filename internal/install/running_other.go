//go:build !linux && !darwin

package install

import "errors"

func protectVersion(string) (func(), bool, error) {
	return nil, false, errors.New("running executable discovery is unsupported on this platform")
}
