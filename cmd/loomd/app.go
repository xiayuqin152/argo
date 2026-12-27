package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"loom/internal/appupdate"
)

// `loomd app publish <zip>` (api.md「应用内更新」): copy a built
// Argo-macos-<arch>.zip into loomd's private state directory, derive its
// manifest from the bundle's Info.plist, archive that version and advance the
// architecture's latest manifest only after the complete package is stored.
const appHelp = `Usage:
  argo app dir        print the directory holding published Argo versions.
  argo app next-build --arch arm64|amd64 [--minimum N]
                       print a build number newer than the published version.
  argo app next-version --arch arm64|amd64
                       increment only the published version's final component;
                       start at 1.0.1 when no version has been published.
  argo app publish <Argo-macos-<arch>.zip> [--arch arm64|amd64] [--commit SHA] [--notes FILE] [--force]
                       copy a built Mac app zip into the private state directory
                       and make it the package the Mac app offers to update to.
                       --notes: what changed, in plain Chinese, shown in the
                       Mac's update dialog and About panel (at most 30 lines of
                       80 characters). A build not greater than the published
                       one is refused unless --force is given.
  argo app verify [--arch arm64|amd64] [--serve] [--json]
                       read-only check of the index, ZIP size/SHA-256/CRC and,
                       with --serve, the running daemon's latest + Range APIs.
`

func appCommand(args []string, stdout io.Writer) error {
	usage := usageError(errors.New("usage: argo app publish <Argo-macos-<arch>.zip> [--arch arm64|amd64] [--commit SHA] [--notes FILE] [--force]"))
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		_, err := fmt.Fprint(stdout, appHelp)
		if err != nil {
			return err
		}
		return flag.ErrHelp
	}
	if len(args) == 1 && args[0] == "dir" {
		dir, err := appupdate.Dir()
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, dir)
		return err
	}
	if len(args) > 0 && args[0] == "next-build" {
		f := flag.NewFlagSet("argo app next-build", flag.ContinueOnError)
		arch := f.String("arch", "arm64", "arm64 或 amd64")
		minimum := f.Uint64("minimum", 1, "最小 build 号")
		if err := parseCommand(f, args[1:]); err != nil {
			return err
		}
		if f.NArg() != 0 {
			return usage
		}
		build, err := appupdate.NextBuild(*arch, *minimum)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, build)
		return err
	}
	if len(args) > 0 && args[0] == "next-version" {
		f := flag.NewFlagSet("argo app next-version", flag.ContinueOnError)
		arch := f.String("arch", "arm64", "arm64 或 amd64")
		if err := parseCommand(f, args[1:]); err != nil {
			return err
		}
		if f.NArg() != 0 {
			return usage
		}
		version, err := appupdate.NextVersion(*arch)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, version)
		return err
	}
	if len(args) > 0 && args[0] == "verify" {
		return appVerifyCommand(args[1:], stdout)
	}
	if len(args) == 0 || args[0] != "publish" {
		return usage
	}
	f := flag.NewFlagSet("argo app publish", flag.ContinueOnError)
	arch := f.String("arch", "", "arm64 或 amd64（默认从 zip 文件名识别）")
	commit := f.String("commit", "", "git commit（默认读取包内的 argo manifest）")
	force := f.Bool("force", false, "允许发布不大于已发布 build 的包（重发或回退）")
	notesFile := f.String("notes", "", "更新说明文件（纯文本，最多 30 行、每行 80 字）")
	// The help writes the zip first; Go's flag package stops at the first
	// positional, so take the zip out before parsing when it leads.
	rest := args[1:]
	var zipPath string
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		zipPath, rest = rest[0], rest[1:]
	}
	if err := parseCommand(f, rest); err != nil {
		return err
	}
	if zipPath == "" && f.NArg() == 1 {
		zipPath = f.Arg(0)
	} else if zipPath == "" || f.NArg() != 0 {
		return usage
	}
	if *arch != "" && !appupdate.ValidArch(*arch) {
		return usageError(appupdate.ErrInvalidArch)
	}
	if err := requireOperatorCLI("argo app publish", false, "发布 Mac 客户端更新包属于全局操作，仅允许用户交互终端直接执行"); err != nil {
		return err
	}
	notes, err := readNotes(*notesFile)
	if err != nil {
		return err
	}
	m, err := appupdate.Publish(zipPath, *arch, *commit, notes, *force)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "已发布 Argo 更新包（%s）\n", m.Arch)
	fmt.Fprintf(stdout, "  版本：%s（build %s）\n", m.Version, m.Build)
	if m.Commit != "" {
		fmt.Fprintf(stdout, "  提交：%s\n", m.Commit)
	}
	fmt.Fprintf(stdout, "  大小：%s\n", humanBytes(m.Size))
	fmt.Fprintf(stdout, "  sha256：%s\n", m.SHA256)
	fmt.Fprintf(stdout, "  签名：%s\n", appupdate.SignerLabel(m.Signer))
	fmt.Fprintf(stdout, "  文件：%s\n", m.File)
	if m.Notes == "" {
		fmt.Fprintln(stdout, "  更新说明：无（Mac 只显示版本信息）")
	} else {
		fmt.Fprintf(stdout, "  更新说明：%d 行\n", strings.Count(m.Notes, "\n")+1)
	}
	return nil
}

// maxNotesFile bounds the notes file; 30 lines of 80 four-byte characters
// fit with room to spare.
const maxNotesFile = 64 << 10

func readNotes(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("读取更新说明：%w", err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxNotesFile+1))
	if err != nil {
		return "", fmt.Errorf("读取更新说明：%w", err)
	}
	if len(b) > maxNotesFile {
		return "", fmt.Errorf("更新说明文件超过 %d KB", maxNotesFile>>10)
	}
	return string(b), nil
}

func humanBytes(n int64) string {
	const (
		ki = 1024
		mi = ki * 1024
		gi = mi * 1024
	)
	switch {
	case n >= gi:
		return fmt.Sprintf("%.2f GiB（%d 字节）", float64(n)/gi, n)
	case n >= mi:
		return fmt.Sprintf("%.2f MiB（%d 字节）", float64(n)/mi, n)
	case n >= ki:
		return fmt.Sprintf("%.1f KiB（%d 字节）", float64(n)/ki, n)
	}
	return fmt.Sprintf("%d 字节", n)
}
