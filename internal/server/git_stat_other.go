//go:build !linux && !darwin

package server

import "os"

func fillSysStamp(*fileStamp, os.FileInfo) {}
