//go:build !linux && !darwin

package ptyd

import (
	"errors"
	"os"
)

func flushAgentInput(*os.File) error {
	return errors.New("当前平台不支持安全清理终端输入")
}

func flushSlaveInputByPID(int, string) error {
	return errors.New("当前平台不支持安全清理终端输入")
}

func unreadSlaveInputByPID(int, string) int {
	return 0
}

func setSlaveOutputPausedByPID(int, string, bool) {}
