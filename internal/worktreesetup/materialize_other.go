//go:build !linux && !darwin

package worktreesetup

import (
	"errors"
	"fmt"
	"os"
)

func platformCloneRegularFile(_ *os.Root, _, _ string, _ os.FileMode) error {
	return fmt.Errorf("%w：当前平台不支持", errCloneUnsupported)
}

func createSharedLink(_ *os.Root, _, _ string) error {
	return errors.New("当前平台不支持共享路径")
}

func readSharedLink(_ *os.Root, _ string) (string, error) {
	return "", errors.New("当前平台不支持共享路径")
}

func removeSharedLink(_ *os.Root, _, _ string) error {
	return errors.New("当前平台不支持共享路径")
}
