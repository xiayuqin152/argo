//go:build !linux && !darwin

package main

func isTTY(int) bool { return false }

func tcsetpgrp(int, int) error { return nil }

func flushTTYInputFD(int) {}
