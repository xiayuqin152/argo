//go:build !linux && !darwin

package providers

import "errors"

const hasWaitChildExitNoReap = false

func waitChildExitNoReap(int) error {
	return errors.New("waitChildExitNoReap is not supported on this platform")
}
