//go:build !linux && !darwin

package main

func isTTY(int) bool { return false }

func tcgetpgrp(int) (int, bool) { return 0, false }

func procTTY(int) (uint64, bool) { return 0, false }

func tcsetpgrp(int, int) error { return nil }

func flushTTYInputFD(int) {}
