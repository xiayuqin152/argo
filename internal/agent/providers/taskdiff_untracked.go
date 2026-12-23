package providers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"loom/internal/gitx"
)

var errTaskUntrackedBatchUnsupported = errors.New("untracked batch diff unsupported")

func taskUntrackedDiff(dir string, paths []string) (string, error) {
	if len(paths) > 1 && filepath.IsAbs(dir) && os.Getenv("GIT_EXTERNAL_DIFF") == "" {
		out, err := taskUntrackedBatchDiff(dir, paths)
		// Only known compatibility limitations use the per-file path. Git
		// failures, including deadlines, retain their original error.
		if !errors.Is(err, errTaskUntrackedBatchUnsupported) {
			return out, err
		}
	}
	var result strings.Builder
	for _, path := range paths {
		out, err := gitx.Run(context.Background(), dir, nil, "diff", "--no-index", "--", os.DevNull, filepath.Join(dir, path))
		if err != nil && gitx.ExitCode(err) != 1 {
			return result.String(), err
		}
		result.Write(out)
	}
	return result.String(), nil
}

func taskUntrackedBatchDiff(dir string, paths []string) (string, error) {
	for _, name := range []string{"GIT_LITERAL_PATHSPECS", "GIT_GLOB_PATHSPECS", "GIT_NOGLOB_PATHSPECS", "GIT_ICASE_PATHSPECS"} {
		if os.Getenv(name) != "" {
			return "", fmt.Errorf("%w: inherited pathspec handling", errTaskUntrackedBatchUnsupported)
		}
	}
	ctx := context.Background()
	settings, err := gitx.Run(ctx, dir, nil, "config", "--null", "--get-regexp", `^(diff\.|filter\.)`)
	if err != nil && gitx.ExitCode(err) != 1 {
		return "", err
	}
	noPrefix, mnemonicPrefix := false, false
	for _, entry := range strings.Split(string(settings), "\x00") {
		key, value, found := strings.Cut(entry, "\n")
		if !found {
			continue
		}
		if strings.HasPrefix(key, "filter.") || strings.Contains(strings.TrimPrefix(key, "diff."), ".") {
			continue
		}
		switch key {
		case "diff.noprefix", "diff.mnemonicprefix", "diff.algorithm", "diff.renames", "diff.orderfile":
		default:
			return "", fmt.Errorf("%w: per-file configuration", errTaskUntrackedBatchUnsupported)
		}
		if key == "diff.noprefix" || key == "diff.mnemonicprefix" {
			var enabled bool
			switch strings.ToLower(value) {
			case "", "true", "yes", "on", "1":
				enabled = true
			case "false", "no", "off", "0":
			default:
				return "", fmt.Errorf("%w: per-file prefix configuration", errTaskUntrackedBatchUnsupported)
			}
			if key == "diff.noprefix" {
				noPrefix = enabled
			} else {
				mnemonicPrefix = enabled
			}
		}
	}
	attributes, err := gitx.Run(ctx, dir, nil, "ls-files", "--cached", "-z", "--", ".gitattributes", ":(glob)**/.gitattributes")
	if err != nil {
		return "", err
	}
	for _, path := range strings.Split(string(attributes), "\x00") {
		if path == "" {
			continue
		}
		info, err := os.Lstat(filepath.Join(dir, path))
		if os.IsNotExist(err) || err == nil && !info.Mode().IsRegular() {
			return "", fmt.Errorf("%w: original index attributes", errTaskUntrackedBatchUnsupported)
		}
		if err != nil {
			return "", err
		}
	}
	var input strings.Builder
	sizes := make([]int64, 0, len(paths))
	for _, path := range paths {
		info, err := os.Lstat(filepath.Join(dir, path))
		if os.IsNotExist(err) {
			// Preserve the legacy no-index handling of files removed after
			// the untracked path list was read, before any batch execution.
			return "", fmt.Errorf("%w: untracked file disappeared", errTaskUntrackedBatchUnsupported)
		}
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
			return "", fmt.Errorf("%w: per-file special file handling", errTaskUntrackedBatchUnsupported)
		}
		input.WriteString(path)
		input.WriteByte(0)
		sizes = append(sizes, info.Size())
	}
	activeAttributes, err := gitx.Run(ctx, dir, []byte(input.String()), "check-attr", "-z", "--stdin", "diff", "filter")
	if err != nil {
		return "", err
	}
	values := strings.Split(strings.TrimSuffix(string(activeAttributes), "\x00"), "\x00")
	if len(values)%3 != 0 {
		return "", fmt.Errorf("invalid untracked diff attributes")
	}
	for offset := 0; offset < len(values); offset += 3 {
		attribute, value := values[offset+1], values[offset+2]
		if value == "unspecified" || value == "unset" || attribute == "diff" && value == "set" {
			continue
		}
		return "", fmt.Errorf("%w: per-file attribute driver", errTaskUntrackedBatchUnsupported)
	}
	objects, err := gitx.Run(ctx, dir, nil, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return "", err
	}
	temporary, err := os.MkdirTemp("", "loom-taskdiff-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(temporary)
	objectDir := filepath.Join(temporary, "objects")
	if err := os.Mkdir(objectDir, 0700); err != nil {
		return "", err
	}
	alternates := taskDiffQuoteAlternate(strings.TrimSuffix(string(objects), "\n"))
	if inherited := os.Getenv("GIT_ALTERNATE_OBJECT_DIRECTORIES"); inherited != "" {
		alternates += string(os.PathListSeparator) + inherited
	}
	env := []string{
		"GIT_INDEX_FILE=" + filepath.Join(temporary, "index"),
		"GIT_OBJECT_DIRECTORY=" + objectDir,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + alternates,
		"GIT_LITERAL_PATHSPECS=1",
	}
	// A private index still inherits repository hooks and sparse-checkout rules.
	// Disable both for private-index commands without changing attribute or
	// driver settings.
	options := []string{"-c", "core.hooksPath=" + os.DevNull, "-c", "core.splitIndex=false", "-c", "core.sparseCheckout=false", "-c", "core.filemode=true", "-c", "core.symlinks=true", "-c", "core.ignorecase=false", "-c", "core.fsmonitor=false"}
	addArgs := append(append([]string{}, options...), "add", "--intent-to-add", "--pathspec-from-file=-", "--pathspec-file-nul")
	if _, err := gitx.RunEnv(ctx, dir, env, []byte(input.String()), addArgs...); err != nil {
		return "", err
	}
	source, destination := "a/", "b/"
	if mnemonicPrefix {
		source, destination = "1/", "2/"
	}
	if noPrefix {
		source, destination = "", ""
	}
	root := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(dir)), "/") + "/"
	diffArgs := append(append([]string{}, options...), "diff", "--ita-invisible-in-index", "-O"+os.DevNull, "--src-prefix="+source+root, "--dst-prefix="+destination+root)
	var result strings.Builder
	for start := 0; start < len(paths); {
		end, argumentBytes, contentBytes := start, 0, int64(0)
		for end < len(paths) && end-start < 256 {
			if end > start && (argumentBytes+len(paths[end])+1 > 32*1024 || contentBytes+sizes[end] > 8*1024*1024) {
				break
			}
			argumentBytes += len(paths[end]) + 1
			contentBytes += sizes[end]
			end++
		}
		args := append(append(append([]string{}, diffArgs...), "--"), paths[start:end]...)
		out, err := gitx.RunEnv(ctx, dir, env, nil, args...)
		if err != nil {
			return "", err
		}
		result.Write(out)
		start = end
	}
	return result.String(), nil
}

func taskDiffQuoteAlternate(path string) string {
	var quoted strings.Builder
	quoted.WriteByte('"')
	for offset := 0; offset < len(path); offset++ {
		character := path[offset]
		switch {
		case character == '\\' || character == '"':
			quoted.WriteByte('\\')
			quoted.WriteByte(character)
		case character < 32 || character >= 127:
			fmt.Fprintf(&quoted, `\%03o`, character)
		default:
			quoted.WriteByte(character)
		}
	}
	quoted.WriteByte('"')
	return quoted.String()
}
