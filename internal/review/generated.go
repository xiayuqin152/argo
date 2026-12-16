package review

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"loom/internal/gitx"
	"loom/internal/paths"
)

// Generated files (FT71-02): lock files, vendored and generated code are
// counted apart from 正式 and 测试 and do not ask for 「已看」. Only the
// classification changes; nothing is hidden. In order:
//   - the repository's .gitattributes (git check-attr): linguist-generated
//     set, or diff unset (-diff), makes a file generated;
//     linguist-generated=false keeps it out whatever its name;
//   - fixed names: go.sum, *.lock, package-lock.json, pnpm-lock.yaml,
//     *.min.js, *.pb.go, and anything below a vendor/ or kitex_gen/
//     directory;
//   - a 「Code generated … DO NOT EDIT」 line in the first 512 bytes of the
//     compared version (the working tree, or the head commit).

const generatedHead = 512

var generatedMark = regexp.MustCompile(`Code generated .*DO NOT EDIT`)

// generatedName is the fixed-name rule.
func generatedName(p string) bool {
	p = filepath.ToSlash(p)
	for _, d := range strings.Split(path.Dir(p), "/") {
		if d == "vendor" || d == "kitex_gen" {
			return true
		}
	}
	name := path.Base(p)
	switch {
	case name == "go.sum", name == "package-lock.json", name == "pnpm-lock.yaml":
		return true
	case strings.HasSuffix(name, ".lock"), strings.HasSuffix(name, ".min.js"), strings.HasSuffix(name, ".pb.go"):
		return true
	}
	return false
}

// markGenerated sets Generated (and clears Test) on c's files.
func markGenerated(ctx context.Context, c Compare, files []File) {
	if len(files) == 0 {
		return
	}
	attrs := generatedAttrs(ctx, c, files)
	var header []int // files left for the header rule
	for i := range files {
		switch attrs[files[i].Path] {
		case 1:
			files[i].Generated = true
		case -1: // linguist-generated=false: not generated, whatever the name
			files[i].Generated = false
		default:
			if generatedName(files[i].Path) {
				files[i].Generated = true
			} else if files[i].Status != "D" && files[i].Status != "?" && !files[i].Binary {
				// Untracked files already supplied their header in untrackedStats.
				header = append(header, i)
			}
		}
	}
	for i, ok := range headerMarks(ctx, c, files, header) {
		if ok {
			files[i].Generated = true
		}
	}
	for i := range files {
		if files[i].Generated {
			files[i].Test = false
		}
	}
}

// generatedAttrs reads linguist-generated and diff for the files in one git
// process: 1 generated, -1 explicitly not, 0 no say.
func generatedAttrs(ctx context.Context, c Compare, files []File) map[string]int {
	var in bytes.Buffer
	for _, f := range files {
		in.WriteString(f.Path)
		in.WriteByte(0)
	}
	args := gitx.WithoutHooks("check-attr", "-z", "--stdin", "linguist-generated", "diff")
	out, err := gitx.RunEnv(ctx, c.Repo, c.sharedIdx.env, in.Bytes(), args...)
	res := map[string]int{}
	if err != nil {
		return res
	}
	// path NUL attribute NUL value NUL, repeated
	f := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	for i := 0; i+2 < len(f); i += 3 {
		p, attr, val := f[i], f[i+1], f[i+2]
		switch {
		case attr == "linguist-generated" && (val == "set" || val == "true"):
			res[p] = 1
		case attr == "linguist-generated" && (val == "unset" || val == "false"):
			res[p] = -1
		case attr == "diff" && val == "unset" && res[p] == 0:
			res[p] = 1
		}
	}
	return res
}

// headerMarks reports, for the files at idx, whether the compared version
// starts with a generated-code line: the working tree file, or the blob of
// c.Head read in one `git cat-file --batch` (blobs over 1 MiB skipped).
func headerMarks(ctx context.Context, c Compare, files []File, idx []int) map[int]bool {
	out := map[int]bool{}
	if len(idx) == 0 {
		return out
	}
	if c.Head == "" {
		var headBuf [generatedHead]byte
		for _, i := range idx {
			f, err := paths.OpenRegular(filepath.Join(c.Repo, files[i].Path), os.O_RDONLY, 0)
			if err != nil {
				continue
			}
			n, rerr := io.ReadFull(f, headBuf[:])
			_ = f.Close()
			if rerr == nil || rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
				out[i] = generatedMark.Match(headBuf[:n])
			}
		}
		return out
	}
	var in bytes.Buffer
	for _, i := range idx {
		in.WriteString(c.Head + ":" + files[i].Path + "\n")
	}
	sizes, err := gitx.Run(ctx, c.Repo, in.Bytes(), "cat-file", "--batch-check=%(objecttype) %(objectsize)")
	if err != nil {
		return out
	}
	var want bytes.Buffer
	var asked []int
	for k, line := range strings.Split(strings.TrimRight(string(sizes), "\n"), "\n") {
		f := strings.Fields(line)
		if k >= len(idx) || len(f) != 2 || f[0] != "blob" {
			continue
		}
		if n, err := strconv.Atoi(f[1]); err != nil || n > maxCountBytes {
			continue
		}
		want.WriteString(c.Head + ":" + files[idx[k]].Path + "\n")
		asked = append(asked, idx[k])
	}
	if len(asked) == 0 {
		return out
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cmdCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, "git", "cat-file", "--batch")
	cmd.Dir = c.Repo
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
	cmd.Stdin = bytes.NewReader(want.Bytes())
	cmd.WaitDelay = time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return out
	}
	if err := cmd.Start(); err != nil {
		return out
	}
	r := bufio.NewReaderSize(stdout, 64<<10)
	var headBuf [generatedHead]byte
	// "<sha> blob <size>\n<content>\n" each — stream only the 512-byte header
	// prefix and discard the remainder so large changed files are never buffered.
	for _, i := range asked {
		hdr, rerr := r.ReadString('\n')
		if rerr != nil && len(hdr) == 0 {
			break
		}
		f := strings.Fields(hdr)
		if len(f) != 3 {
			break
		}
		n, perr := strconv.Atoi(f[2])
		if perr != nil || n < 0 {
			break
		}
		headLen := min(n, generatedHead)
		if headLen > 0 {
			if _, rerr = io.ReadFull(r, headBuf[:headLen]); rerr != nil {
				break
			}
			out[i] = generatedMark.Match(headBuf[:headLen])
		}
		if _, rerr = io.CopyN(io.Discard, r, int64(n-headLen)+1); rerr != nil {
			break
		}
	}
	_ = stdout.Close()
	_ = cmd.Wait()
	return out
}
