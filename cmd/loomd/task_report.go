package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"loom/internal/agent/providers"
	"loom/internal/artifact"
	"loom/internal/control"
)

func taskReportReadError(id string, cause error, detail ...string) error {
	reason := "读取失败"
	switch {
	case errors.Is(cause, artifact.ErrForbidden):
		reason = "文件超出本任务授权读取范围"
	case errors.Is(cause, os.ErrPermission):
		reason = "读取权限不足"
	case errors.Is(cause, os.ErrNotExist):
		reason = "报告文件不存在"
	default:
		// Only fixed validation messages may reach the display. Filesystem
		// errors can contain an undeclared symlink target or other private data.
		switch cause.Error() {
		case "文件超过 20 MiB", "report_file must be UTF-8 text without NUL", "只允许读取普通文件":
			reason = cause.Error()
		}
	}
	if errors.Is(cause, os.ErrNotExist) && len(detail) > 0 && detail[0] != "" {
		reason += "；" + detail[0]
	}
	return &control.Error{
		Msg:  fmt.Sprintf("task %s cannot read declared report_file: %s；绝对路径引用在协议层合法，引用不授予读取权限。请在本任务工作树 research/<topic>/report.md 保存获准交付的报告，并用相对 report_file 声明", id, reason),
		Code: control.CodeFailed,
		Err:  cause,
	}
}

func readTaskReport(id string) (string, error) {
	if err := providers.AuthorizeTaskObservationReadOnly(id); err != nil {
		return "", err
	}
	task, err := providers.ReadTask(id)
	if err != nil {
		return "", err
	}
	if task.ReportFile == "" {
		return "", fmt.Errorf("task %s has no declared report_file; use `argo task status %s --json` for the structured report or `argo task result %s` for the final answer", id, id, id)
	}
	path := task.ReportFile
	if strings.TrimSpace(path) == "" || strings.ContainsFunc(path, unicode.IsControl) ||
		!filepath.IsAbs(path) && (!filepath.IsLocal(path) || strings.Contains(path, ":")) {
		return "", fmt.Errorf("task %s invalid report_file: 路径须为纯文件路径且不得含控制字符或越界 ../；报告请保存在本任务工作树 research/<topic>/report.md 并用相对 report_file 声明；绝对路径引用不授予读取权限", id)
	}
	if !filepath.IsAbs(path) && !filepath.IsAbs(task.Workdir) {
		return "", fmt.Errorf("task %s report_file requires an absolute workdir", id)
	}
	metadata, err := providers.TaskFile(id, "meta.json")
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(task.Workdir, path)
	}
	file, err := artifact.ReadReport(path, artifact.Scope{Roots: []string{task.Workdir, filepath.Dir(metadata)}})
	if err != nil {
		// Expose only the declared relative path and authorized workdir; absolute
		// and symlink failures retain the existing redacted diagnostics.
		detail := ""
		if !filepath.IsAbs(task.ReportFile) {
			detail = fmt.Sprintf("declared report_file=%q；解析路径=%q；任务工作根=%q", task.ReportFile, path, task.Workdir)
		}
		return "", taskReportReadError(id, err, detail)
	}
	return string(file.Data), nil
}
