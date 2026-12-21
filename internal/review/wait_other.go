//go:build !linux && !darwin

package review

import "errors"

const hasWaitReviewChildExitNoReap = false

func waitReviewChildExitNoReap(int) error {
	return errors.New("waitReviewChildExitNoReap is not supported on this platform")
}
