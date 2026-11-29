//go:build !linux && !darwin

package ports

func ephemeralPlatform() (int, int, bool) { return 0, 0, false }
