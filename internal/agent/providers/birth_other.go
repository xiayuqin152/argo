//go:build !linux && !darwin

package providers

import "time"

func fileBirth(string) (time.Time, bool) { return time.Time{}, false }
