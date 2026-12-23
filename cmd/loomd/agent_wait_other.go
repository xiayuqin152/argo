//go:build !linux && !darwin

package main

import "errors"

const hasWaitChildExitNoReap = false

func waitChildExitNoReap(int) (bool, error) {
	return false, errors.New("waitChildExitNoReap is not supported on this platform")
}
