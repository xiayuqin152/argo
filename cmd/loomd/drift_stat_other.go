//go:build !linux && !darwin

package main

import "os"

func fillDriftStat(*driftFileStamp, os.FileInfo) {}
