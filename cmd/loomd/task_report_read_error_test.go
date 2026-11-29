package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"loom/internal/artifact"
	"loom/internal/control"
)

func TestTaskReportReadErrorCause(t *testing.T) {
	pathError := &os.PathError{Op: "lstat", Path: "/private-target-sentinel/report.md", Err: os.ErrPermission}
	unknown := errors.New("private-body-sentinel at /private-target-sentinel/report.md")
	for _, tc := range []struct {
		name  string
		cause error
	}{
		{"permission", pathError},
		{"wrapped-permission", fmt.Errorf("private-body-sentinel: %w", pathError)},
		{"scope", artifact.ErrForbidden},
		{"unknown", unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := taskReportReadError("fixture", tc.cause)
			if !errors.Is(err, tc.cause) || errors.Unwrap(err) != tc.cause {
				t.Fatal("read failure cause changed")
			}
			var typed *os.PathError
			permission := errors.Is(tc.cause, os.ErrPermission)
			if errors.As(err, &typed) != permission || errors.Is(err, os.ErrPermission) != permission || permission && typed != pathError {
				t.Fatal("structured filesystem cause was lost")
			}
			var status *control.Error
			if !errors.As(err, &status) || status.Code != control.CodeFailed {
				t.Fatal("read failure exit status changed")
			}
			for _, text := range []string{err.Error(), fmt.Sprint(err), fmt.Sprintf("%+v", err)} {
				for _, private := range []string{"private-target-sentinel", "private-body-sentinel", "lstat"} {
					if strings.Contains(text, private) {
						t.Fatal("display formatter exposed filesystem or private error data")
					}
				}
				if !strings.Contains(text, "cannot read declared report_file") || !strings.Contains(text, "不授予读取权限") {
					t.Fatal("read failure lost its safe diagnostic")
				}
			}
		})
	}
}
