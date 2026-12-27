//go:build !linux && !darwin

package loginenv

import "errors"

const hasWaitLoginEnvChildExitNoReap = false

func waitLoginEnvChildExitNoReap(int) error {
	return errors.New("waitLoginEnvChildExitNoReap is not supported on this platform")
}
