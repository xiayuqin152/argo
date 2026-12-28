package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/clienv"
	"loom/internal/configfile"
	"loom/internal/control"
	"loom/internal/gateway"
	"loom/internal/herdrcore"
	"loom/internal/logrotate"
	"loom/internal/paths"
	"loom/internal/ptyd"
	"loom/internal/rgdist"
	"loom/internal/server"
	"loom/internal/skills"
	"loom/internal/statefile"
	"loom/internal/supervise"
	"loom/internal/workspace"
)

type doctorCheck struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Status string `json:"status"` // ok, warn, error, unknown
	Detail string `json:"detail"`
	Remedy string `json:"remedy,omitempty"`
	More   string `json:"more,omitempty"` // a list the Mac row folds away

}

type diagnosticReport struct {
	Schema      int           `json:"schema"`
	Version     string        `json:"version"`
	Commit      string        `json:"commit"`
	Host        string        `json:"host"`
	Platform    string        `json:"platform"`
	GeneratedAt string        `json:"generatedAt"`
	Checks      []doctorCheck `json:"checks"`
}

func init() {
	featureHelp = append(featureHelp, func() string {
		return "  argo doctor [--json] generate a read-only, copyable diagnostic report\n"
	})
}

func doctorCommand(args []string, stdout io.Writer) error {
	f := flag.NewFlagSet("argo doctor", flag.ContinueOnError)
	f.SetOutput(stdout)
	asJSON := f.Bool("json", false, "print the diagnostic report as JSON")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError(errors.New("usage: argo doctor [--json]"))
	}
	ctx, cancel := interruptible()
	defer cancel()
	report := collectDoctor(ctx, nil)
	if *asJSON {
		if err := json.NewEncoder(stdout).Encode(report); err != nil {
			return err
		}
	} else {
		fmt.Fprintf(stdout, "Argo 体检 · %s · %s\nargo %s (%s) · %s\n", report.Host, report.GeneratedAt, report.Version, report.Commit, report.Platform)
		for _, c := range report.Checks {
			if _, err := fmt.Fprintf(stdout, "[%s] %s：%s\n", c.Status, c.Label, model.OneLine(c.Detail)); err != nil {
				return err
			}
			if c.Remedy != "" {
				fmt.Fprintln(stdout, "  建议："+model.OneLine(c.Remedy))
			}
			if c.More != "" {
				fmt.Fprintln(stdout, "  "+strings.ReplaceAll(c.More, "\n", "\n  "))
			}
		}
	}
	for _, c := range report.Checks {
		if c.Status == "error" {
			return &control.Error{Msg: "体检发现错误，详见报告中的 error 项", Code: control.CodeFailed}
		}
	}
	return nil
}

// doctorFeature is mounted behind the same auth guard as all other APIs.
// It only observes state; it never starts serve, installs tools or requests TCC.
type doctorFeature struct{ f *features }

func (d doctorFeature) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/doctor", func(w http.ResponseWriter, r *http.Request) {
		b, err := json.Marshal(collectDoctor(r.Context(), d.f))
		if err != nil {
			http.Error(w, "体检报告无法编码", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		w.Write(b)
	})
	registerCLIEnv(mux, d.login)
}

type doctorCatalog struct {
	list   []providers.ProfileInfo
	config string
	err    error
}

func doctorWorkspaceRootPaths(store *workspace.Store) []string {
	if store == nil {
		var err error
		store, err = workspace.Open()
		if err != nil {
			return nil
		}
	}
	list, _ := store.List() // an unreadable store is reported by its own pages
	var roots []string
	for _, w := range list {
		for _, r := range w.Roots {
			roots = append(roots, r.Path)
		}
	}
	return roots
}

func collectDoctor(ctx context.Context, f *features) diagnosticReport {
	host, err := os.Hostname()
	if err != nil {
		host = "未知主机：" + err.Error()
	}
	r := diagnosticReport{Schema: 1, Version: server.Version, Commit: server.Commit, Host: host,
		Platform: runtime.GOOS + "/" + runtime.GOARCH, GeneratedAt: time.Now().UTC().Format(time.RFC3339)}

	serving := f != nil
	var (
		warnings []statefile.Warning
		loginFn  func() ([]string, error)
		wsStore  *workspace.Store
	)
	if f != nil {
		if s := f.srv.Load(); s != nil {
			warnings = s.StartupWarnings
			loginFn = s.LoginEnv // serve's shared snapshot
			wsStore = s.WS
		}
	}
	if loginFn == nil {
		loginFn = doctorLogin
	}
	// Construct memoized loaders before spawning goroutines so every concurrent
	// check shares one login-shell run, one catalog scan, and one workspace read.
	login := sync.OnceValues(loginFn)
	loadCatalog := sync.OnceValue(func() doctorCatalog {
		list, config, err := doctorProfileCatalog(serving)
		return doctorCatalog{list: list, config: config, err: err}
	})
	loadRoots := sync.OnceValue(func() []string {
		return doctorWorkspaceRootPaths(wsStore)
	})

	var (
		inotify   doctorCheck
		procs     []doctorCheck
		clis      []doctorCheck
		envChecks []doctorCheck
		wg        sync.WaitGroup
	)
	wg.Add(4)
	go func() {
		defer wg.Done()
		inotify = doctorInotify("/proc", os.Getuid())
	}()
	go func() {
		defer wg.Done()
		procs = doctorProcesses(serving, warnings, loadRoots)
	}()
	go func() {
		defer wg.Done()
		clis = doctorCLIsWithCatalog(ctx, loadCatalog)
	}()
	go func() {
		defer wg.Done()
		processEnv := os.Environ()
		agentPath, pathSource := doctorAgentPath(login)
		cliEnv := cliEnvInputWith(login, loadCatalog, loadRoots)
		envChecks = []doctorCheck{
			doctorEnv(nil, login),
			doctorProxyEnv(processEnv, login),
			doctorLocale(processEnv, providers.UTF8LocaleName()),
			doctorToolCLIs(agentPath, pathSource, doctorTools(), doctorProfileCommandsFromCatalog(loadCatalog())),
			doctorCLIEnv(clienv.Scan(cliEnv), cliEnv.Login != nil),
		}
	}()

	address, err := gateway.ListenAddress()
	gw := doctorCheck{ID: "gateway", Label: "网关端口", Status: "unknown", Detail: "配置监听 " + address + "；连通性由 Mac 体检页从 Mac 实测"}
	if err != nil {
		gw.Status, gw.Detail = "error", err.Error()
	}
	cert := doctorCertificate()
	if f != nil {
		if g := f.gateway.Load(); g != nil {
			gw.Detail = "运行中，监听 " + g.Addr().String() + "；连通性由 Mac 实测"
			cert.Detail += "；运行中网关 SHA-256 (base64url) " + g.Fingerprint()
		}
	}
	rg := doctorRG()

	wg.Wait()
	r.Checks = append(r.Checks, gw, cert, inotify, rg)
	r.Checks = append(r.Checks, procs...)
	r.Checks = append(r.Checks, clis...)
	r.Checks = append(r.Checks, envChecks...)
	return r
}

func doctorRG() doctorCheck {
	rg := doctorCheck{ID: "rg", Label: "ripgrep", Status: "ok", Detail: server.FindRG()}
	if rg.Detail != "" {
		return rg
	}
	rg.Status, rg.Detail = "error", "未安装"
	if _, err := rgdist.For(runtime.GOARCH); err != nil {
		rg.Remedy = err.Error()
	} else {
		rg.Remedy = "argo rg install 或 argo setup"
	}
	return rg
}

func doctorCertificate() doctorCheck {
	c := doctorCheck{ID: "certificate", Label: "网关证书指纹", Status: "warn", Remedy: "argo setup 或 argo pair 生成证书；Mac 端会核对配对时固定的指纹"}
	dir, err := paths.ConfigDir() // do not call gateway.Dir: that creates state
	if err != nil {
		c.Detail = err.Error()
		return c
	}
	b, err := os.ReadFile(filepath.Join(dir, "gateway", "cert.pem"))
	if err != nil {
		c.Detail = err.Error()
		return c
	}
	block, _ := pem.Decode(b)
	if block == nil || block.Type != "CERTIFICATE" {
		c.Status, c.Detail = "error", "cert.pem 不是有效的 PEM 证书"
		return c
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		c.Status, c.Detail = "error", err.Error()
		return c
	}
	c.Status, c.Remedy = "ok", ""
	c.Detail = "SHA-256 (base64url) " + gateway.Fingerprint(cert.Raw) + "；有效期至 " + cert.NotAfter.UTC().Format(time.RFC3339)
	if now := time.Now(); now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
		c.Status, c.Remedy = "warn", "检查系统时间和网关证书有效期"
	}
	return c
}

const inotifyWatchPrefix = "inotify wd:"

func readDirNames(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	names, err := f.Readdirnames(-1)
	_ = f.Close()
	if err != nil {
		return nil, err
	}
	return names, nil
}

func countInotifyWatches(path string, buf []byte) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	if len(buf) == 0 {
		buf = make([]byte, 32<<10)
	}
	var watches int64
	match := 0 // 0..len(inotifyWatchPrefix)-1 while matching line start; -1 while skipping to '\n'
	for {
		n, rerr := f.Read(buf)
		chunk := buf[:n]
		for len(chunk) > 0 {
			if match < 0 {
				nl := bytes.IndexByte(chunk, '\n')
				if nl < 0 {
					break
				}
				chunk = chunk[nl+1:]
				match = 0
				continue
			}
			b := chunk[0]
			chunk = chunk[1:]
			if b == '\n' {
				match = 0
			} else if b == inotifyWatchPrefix[match] {
				match++
				if match == len(inotifyWatchPrefix) {
					watches++
					match = -1
				}
			} else {
				match = -1
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return watches, nil
			}
			return 0, rerr
		}
	}
}

// Count the inotify descriptors visible for this uid, rather than reporting
// max_user_watches alone as free capacity. Duplicated/inherited descriptors
// can overcount: the result is explicitly an estimate. Unreadable processes
// make remaining capacity unknown instead of silently understating usage.
func doctorInotify(proc string, uid int) doctorCheck {
	c := doctorCheck{ID: "inotify", Label: "inotify 余量估算", Status: "unknown"}
	limits := make([]int64, 2)
	for i, name := range []string{"max_user_watches", "max_user_instances"} {
		b, err := os.ReadFile(filepath.Join(proc, "sys", "fs", "inotify", name))
		if err != nil {
			c.Detail = "无法读取 inotify 限额：" + err.Error()
			return c
		}
		limits[i], err = strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		if err != nil || limits[i] <= 0 {
			c.Detail = "inotify 限额不是正整数：" + name
			return c
		}
	}
	names, err := readDirNames(proc)
	if err != nil {
		c.Detail = err.Error()
		return c
	}
	var watches, instances int64
	var unreadable int
	buf := make([]byte, 32<<10)
	for _, name := range names {
		if _, err := strconv.Atoi(name); err != nil {
			continue
		}
		base := filepath.Join(proc, name)
		info, err := os.Lstat(base)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				unreadable++
			}
			continue
		}
		if !info.IsDir() {
			continue
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(stat.Uid) != uid {
			continue
		}
		fds, err := readDirNames(filepath.Join(base, "fd"))
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				unreadable++
			}
			continue
		}
		for _, fd := range fds {
			target, err := os.Readlink(filepath.Join(base, "fd", fd))
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					unreadable++
				}
				continue
			}
			if target != "anon_inode:inotify" && target != "anon_inode:[inotify]" {
				continue
			}
			n, err := countInotifyWatches(filepath.Join(base, "fdinfo", fd), buf)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					unreadable++
				}
				continue
			}
			instances++
			watches += n
		}
	}
	c.Detail = fmt.Sprintf("本 UID 可读 fd：watches %d/%d，instances %d/%d", watches, limits[0], instances, limits[1])
	if unreadable != 0 {
		c.Detail += fmt.Sprintf("；%d 项不可读，余量未知", unreadable)
		c.Remedy = "检查 /proc 访问权限后重新运行 argo doctor"
		return c
	}
	c.Status = "ok"
	c.Detail += fmt.Sprintf("；估算余量 watches %d，instances %d（重复或继承的 fd 会重复计数）", max(0, limits[0]-watches), max(0, limits[1]-instances))
	if watches >= limits[0] || instances >= limits[1] {
		c.Status, c.Remedy = "warn", "检查监听进程的用量；按需提高 fs.inotify.max_user_watches / max_user_instances"
	}
	return c
}

// Only --version and --help are used: no prompt, model request or login.
func doctorCLI(ctx context.Context, name string) []doctorCheck {
	c := doctorCheck{ID: name, Label: name + " 版本", Status: "warn", Detail: "未安装", Remedy: "安装该 CLI 后重新运行体检（Agent 可选）"}
	path, problem := doctorFind(name)
	if path == "" {
		if problem != "" {
			c.Detail, c.Remedy = problem, "chmod +x 该文件，或重新安装该 CLI"
		}
		return []doctorCheck{c}
	}
	type probeResult struct {
		out string
		err error
	}
	helpCtx, cancelHelp := context.WithCancel(ctx)
	defer cancelHelp()
	helpCh := make(chan probeResult, 1)
	go func() {
		out, err := doctorCLIOutput(helpCtx, path, "--help")
		helpCh <- probeResult{out: out, err: err}
	}()
	version, err := doctorCLIOutput(ctx, path, "--version")
	if err != nil {
		cancelHelp()
		<-helpCh
		c.Status, c.Detail, c.Remedy = "error", path+"："+err.Error(), "检查该 CLI 的 --version 输出或超时原因"
		return []doctorCheck{c}
	}
	c.Status, c.Detail, c.Remedy = "ok", path+" · "+model.Clip(model.OneLine(version), 160), ""
	if strings.TrimSpace(version) == "" {
		c.Status, c.Detail = "warn", path+"：--version 未返回版本"
	}
	checks := []doctorCheck{c}
	helpRes := <-helpCh
	help, err := helpRes.out, helpRes.err
	features := doctorCheck{ID: name + ".features", Label: name + " 所需特性", Status: "ok"}
	if err != nil {
		features.Status, features.Detail = "unknown", "--help 检查失败："+err.Error()
		return append(checks, features)
	}
	required := []string{"--plugin-dir", "--session-id", "--append-system-prompt", "--resume", "--fork-session"}
	if name == "codex" {
		required = []string{"--config", "resume", "fork", "exec"}
	}
	var supported, missing []string
	for _, feature := range required {
		if doctorHasFeature(help, feature) {
			supported = append(supported, feature)
		} else {
			missing = append(missing, feature)
		}
	}
	features.Detail = "已支持 " + strings.Join(supported, ", ")
	if len(missing) > 0 {
		features.Status = "warn"
		features.Detail += "；未发现 " + strings.Join(missing, ", ")
		features.Remedy = "升级该 CLI 后重检；特性按该 CLI 的 --help 实测，不按版本号推断"
	}
	if name == "claude" {
		features.Detail += "；会话 hooks 由 --plugin-dir 提供，各 hook 事件支持情况未探测"
	}
	checks = append(checks, features)
	optional := []string{"agents", "attach"}
	if name == "codex" {
		optional = []string{"queue"}
	}
	for _, feature := range optional {
		status, detail := "warn", "--help 未列出 "+feature
		if doctorHasFeature(help, feature) {
			status, detail = "ok", "--help 已列出 "+feature
		}
		checks = append(checks, doctorCheck{ID: name + "." + feature, Label: name + " " + feature + "（可选）", Status: status, Detail: detail})
	}
	return checks
}

var doctorFeatureRegexes sync.Map

func doctorHasFeature(help, feature string) bool {
	var re *regexp.Regexp
	if v, ok := doctorFeatureRegexes.Load(feature); ok {
		re = v.(*regexp.Regexp)
	} else {
		pattern := `(?m)^\s*` + regexp.QuoteMeta(feature) + `(?:[\s,\[]|$)`
		if strings.HasPrefix(feature, "--") {
			pattern = `(?:^|[\s,])` + regexp.QuoteMeta(feature) + `(?:[\s=,\[]|$)`
		}
		v, _ := doctorFeatureRegexes.LoadOrStore(feature, regexp.MustCompile(pattern))
		re = v.(*regexp.Regexp)
	}
	return re.MatchString(help)
}

type doctorOutput struct {
	// Embedding bytes.Buffer would let io.Copy bypass Write via ReadFrom.
	buf bytes.Buffer
}

func (b *doctorOutput) Len() int       { return b.buf.Len() }
func (b *doctorOutput) String() string { return b.buf.String() }

func (b *doctorOutput) Write(p []byte) (int, error) {
	if room := (64 << 10) - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// doctorProbeTimeout bounds each --version / --help run.
const doctorProbeTimeout = 5 * time.Second

// Test hooks for verifying that doctor CLI probe process-group signals are
// never sent after cmd.Wait has reaped the session leader PID.
var (
	doctorProbeGrace       = time.Second
	killDoctorProcessGroup = func(pid int, sig syscall.Signal) error {
		return syscall.Kill(-pid, sig)
	}
	waitDoctorCmd = func(cmd *exec.Cmd) error {
		return cmd.Wait()
	}
)

type doctorProcessGroup struct {
	mu     sync.Mutex
	pid    int
	reaped bool
}

func (g *doctorProcessGroup) signal(sig syscall.Signal) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reaped || g.pid <= 0 {
		return
	}
	_ = killDoctorProcessGroup(g.pid, sig)
}

func (g *doctorProcessGroup) finishAndRelease(killRemaining bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reaped {
		return
	}
	if killRemaining && g.pid > 0 {
		_ = killDoctorProcessGroup(g.pid, syscall.SIGKILL)
	}
	g.reaped = true
}

func waitDoctorProbe(ctx context.Context, cmd *exec.Cmd, group *doctorProcessGroup) (err error, canceled bool) {
	if !hasWaitChildExitNoReap {
		done := make(chan error, 1)
		go func() {
			werr := waitDoctorCmd(cmd)
			group.finishAndRelease(false)
			done <- werr
		}()
		select {
		case err = <-done:
			return err, false
		case <-ctx.Done():
			if !errors.Is(cmd.Process.Signal(syscall.Signal(0)), os.ErrProcessDone) {
				group.signal(syscall.SIGTERM)
			}
			grace := time.NewTimer(doctorProbeGrace)
			select {
			case err = <-done:
				grace.Stop()
				return err, true
			case <-grace.C:
				if !errors.Is(cmd.Process.Signal(syscall.Signal(0)), os.ErrProcessDone) {
					group.signal(syscall.SIGKILL)
				}
				return <-done, true
			}
		}
	}
	exited := make(chan error, 1)
	go func() {
		_, werr := waitChildExitNoReap(group.pid)
		exited <- werr
	}()
	var waitNoReapErr error
	select {
	case waitNoReapErr = <-exited:
	case <-ctx.Done():
		canceled = true
		// SIGTERM first: wrapper scripts write per-run settings (with keys) and
		// remove them in an EXIT trap, which SIGKILL would skip.
		group.signal(syscall.SIGTERM)
		grace := time.NewTimer(doctorProbeGrace)
		select {
		case waitNoReapErr = <-exited:
			grace.Stop()
		case <-grace.C:
			group.signal(syscall.SIGKILL)
			waitNoReapErr = <-exited
		}
	}
	// While the session leader PID is still an unreaped zombie pinning PGID pid,
	// terminate any remaining group members on cancellation and disable further
	// group signals before cmd.Wait reaps pid.
	group.finishAndRelease(canceled && waitNoReapErr == nil)
	return waitDoctorCmd(cmd), canceled
}

func doctorCLIOutput(parent context.Context, path string, arg string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, doctorProbeTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	cmd := providers.CLIProbeCommand(context.Background(), path, arg)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = nil
	cmd.WaitDelay = time.Second
	var out doctorOutput
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		return "", err
	}
	group := &doctorProcessGroup{pid: cmd.Process.Pid}
	err, canceled := waitDoctorProbe(ctx, cmd, group)
	if canceled || ctx.Err() != nil {
		if ctx.Err() != nil {
			return "", ctx.Err() // never expose arbitrary CLI error output in the report
		}
		return "", err
	}
	if err != nil {
		return "", err
	}
	return model.Clean(out.String()), nil
}

// doctorFind looks a command up the way the CLI detection does (CLIDirs, the
// first regular executable wins). When none qualifies, problem names the
// first file that exists without being runnable: a wrapper that lost its
// execute bit is otherwise indistinguishable from one never installed.
func doctorFind(command string) (path, problem string) {
	candidates := []string{command}
	if !strings.Contains(command, "/") {
		candidates = nil
		for _, dir := range providers.CLIDirs() {
			candidates = append(candidates, filepath.Join(dir, command))
		}
	}
	for _, p := range candidates {
		info, err := os.Stat(p)
		switch {
		case err != nil:
			continue
		case !info.Mode().IsRegular():
			if problem == "" {
				problem = p + " 不是普通文件"
			}
		case info.Mode()&0111 == 0:
			if problem == "" {
				problem = p + " 存在但没有可执行位"
			}
		default:
			return p, ""
		}
	}
	return "", problem
}

// doctorCLIs checks claude and codex in depth and every other Agent profile
// once, all at the same time; the order of the report stays fixed.
func doctorCLIs(ctx context.Context, serving bool) []doctorCheck {
	return doctorCLIsWithCatalog(ctx, func() doctorCatalog {
		list, config, err := doctorProfileCatalog(serving)
		return doctorCatalog{list: list, config: config, err: err}
	})
}

func doctorCLIsWithCatalog(ctx context.Context, loadCatalog func() doctorCatalog) []doctorCheck {
	cat := loadCatalog()
	profiles := visibleDoctorProfiles(cat.list)
	groups := make([][]doctorCheck, 2+len(profiles))
	var wg sync.WaitGroup
	run := func(i int, check func() []doctorCheck) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			groups[i] = check()
		}()
	}
	for i, name := range []string{"claude", "codex"} {
		run(i, func() []doctorCheck { return doctorCLI(ctx, name) })
	}
	for i, p := range profiles {
		run(2+i, func() []doctorCheck { return []doctorCheck{doctorProfile(ctx, p, cat.config)} })
	}
	var skillsCheck doctorCheck
	if cat.err == nil {
		skillProfiles := make([]model.Profile, 0, len(cat.list))
		for _, p := range cat.list {
			if !p.Hidden {
				skillProfiles = append(skillProfiles, p.Profile)
			}
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			skillsCheck = doctorArgoCLISkills(skillProfiles)
		}()
	}
	wg.Wait()
	var out []doctorCheck
	for _, g := range groups {
		out = append(out, g...)
	}
	if cat.err == nil {
		out = append(out, skillsCheck, doctorStatusLine(cat.list))
	} else {
		out = append(out, doctorCheck{ID: "profiles", Label: "Agent CLI 配置", Status: "error", Detail: cat.err.Error(), Remedy: "修正 " + cat.config + " 的 profiles 后重检"})
	}
	return out
}

func doctorArgoCLISkills(profiles []model.Profile) doctorCheck {
	c := doctorCheck{ID: "skills.argo-cli", Label: "argo-cli 技能", Status: "ok"}
	targets, problems := skills.ArgoCLITargets(profiles)
	missing := []string{}
	for _, target := range targets {
		if target.Missing {
			missing = append(missing, target.Target.Root)
		}
	}
	if len(missing) != 0 || len(problems) != 0 {
		c.Status = "warn"
		parts := []string{}
		if len(missing) != 0 {
			parts = append(parts, fmt.Sprintf("%d 个 CLI 技能目录缺少 argo-cli", len(missing)))
		}
		if len(problems) != 0 {
			parts = append(parts, fmt.Sprintf("%d 个 CLI 配置或技能目录检查失败", len(problems)))
		}
		c.Detail = strings.Join(parts, "；")
		c.Remedy = "修正列出的检查问题；可解析的缺失目录可在技能中心预览安装"
		lines := append([]string{}, missing...)
		for _, problem := range problems {
			lines = append(lines, problem.Profile+"："+problem.Reason)
		}
		c.More = strings.Join(lines, "\n")
		return c
	}
	if len(targets) == 0 {
		c.Status, c.Detail = "unknown", "未检测到 Claude、Codex 或 Gemini CLI"
		return c
	}
	c.Detail = fmt.Sprintf("已检测的 %d 个 CLI 技能目录均已安装 argo-cli", len(targets))
	return c
}

func visibleDoctorProfiles(list []providers.ProfileInfo) []providers.ProfileInfo {
	out := []providers.ProfileInfo{}
	for _, p := range list {
		if p.Hidden || p.Command == "claude" || p.Command == "codex" {
			continue
		}
		out = append(out, p)
	}
	return out
}

// doctorProfileCatalog reads serve's catalog, or screens CLI directories for
// the standalone doctor without starting the detector's cache-writing rescan.
// Configured profiles come first and replace a screened command of the same
// name; aliases and commands learned from use only exist in serve's catalog.
func doctorProfileCatalog(serving bool) ([]providers.ProfileInfo, string, error) {
	config, err := providers.ConfigPath()
	if err != nil {
		return nil, "config.json", err
	}
	var list []providers.ProfileInfo
	if serving {
		if list, err = providers.Catalog(); err != nil {
			return nil, config, err
		}
	} else {
		cfg, _, err := configfile.Read()
		if err != nil {
			return nil, config, err
		}
		var configured []model.Profile
		if raw, ok := cfg["profiles"]; ok {
			if err := json.Unmarshal(raw, &configured); err != nil {
				return nil, config, fmt.Errorf("读取 %s 的 profiles 失败：%w", config, err)
			}
		}
		seen := map[string]bool{}
		screened := providers.ScreenCLIs(providers.CLIDirs())
		detected := map[string]int{}
		for i, c := range screened {
			detected[c.Command] = i
		}
		for _, p := range configured {
			if p.Name == "" {
				p.Name = p.Command
			}
			if i, ok := detected[p.Command]; ok {
				if p.Engine == "" {
					p.Engine = screened[i].Hint
				}
				if p.Path == "" {
					p.Path = screened[i].Path
				}
			}
			seen[p.Command] = true
			list = append(list, providers.ProfileInfo{Profile: p, Source: "config"})
		}
		for _, c := range screened {
			if seen[c.Command] {
				continue
			}
			engine := c.Hint
			if engine == "" {
				engine = "other"
			}
			list = append(list, providers.ProfileInfo{Profile: model.Profile{Name: c.Command, Engine: engine, Command: c.Command, Path: c.Path}, Source: c.Source})
		}
	}
	return list, config, nil
}

// doctorProfile checks that one profile can start: its executable resolves,
// a wrapper's engine is installed, and --version answers in time. Only
// claude/codex-engine commands are run, as the CLI detection never runs a
// command of another engine (it may start services before it execs anything).
func doctorProfile(ctx context.Context, p providers.ProfileInfo, config string) doctorCheck {
	c := doctorCheck{ID: "profile." + p.Name, Label: p.Name + " 可启动", Status: "ok"}
	declared := ""
	if p.Source == "config" {
		declared = "；声明于 " + config
	}
	if p.Alias {
		c.Status, c.Detail = "unknown", p.Command+" 是登录 shell 的别名或函数，经 $SHELL -ilc 启动，体检不执行"+declared
		return c
	}
	path, problem := doctorFind(p.Command)
	if p.Path != "" {
		path, problem = doctorFind(p.Path)
	}
	if path == "" {
		c.Status, c.Remedy = "warn", "安装 "+p.Command+" 后重检"
		c.Detail = "未找到 " + p.Command + "（查找 " + strings.Join(providers.CLIDirs(), ":") + "）"
		if problem != "" {
			c.Detail, c.Remedy = problem, "chmod +x 该文件，或重新安装 "+p.Command
		}
		if declared != "" {
			c.Detail += declared
			c.Remedy += "；不再使用就从该文件的 profiles 删掉这一项"
		}
		return c
	}
	if p.Engine != "claude" && p.Engine != "codex" {
		c.Detail = path + " · 引擎 " + p.Engine + "：只核对可执行文件，体检不运行"
		return c
	}
	var engine string
	if p.Source == "wrapper" {
		if engine, _ = doctorFind(p.Engine); engine == "" {
			c.Status, c.Remedy = "warn", "安装 "+p.Engine+"；包装器启动时要用到它"
			engine = "；包装器的底层引擎 " + p.Engine + " 不在 CLI 目录中"
		} else {
			engine = "；底层引擎 " + engine
		}
	}
	version, err := doctorCLIOutput(ctx, path, "--version")
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		c.Status, c.Detail, c.Remedy = "error", path+"：--version "+doctorProbeTimeout.String()+" 内没有返回"+engine, "在终端里运行 "+p.Command+" --version 查看卡在哪里"
	case err != nil:
		c.Status, c.Detail, c.Remedy = "error", path+"：--version 失败："+err.Error()+engine, "在终端里运行 "+p.Command+" --version 查看报错"
	case strings.TrimSpace(version) == "":
		c.Status, c.Detail = "warn", path+"：--version 未返回版本"+engine
	default:
		c.Detail = path + " · " + model.Clip(model.OneLine(version), 160) + engine
	}
	return c
}

// doctorProcesses is the health of Argo's own processes and their state:
// ptyd, the supervisor, free disk, quarantined state files and loomd.log.
// It only reads; nothing here starts ptyd or creates the state directory.
func doctorProcesses(serving bool, warnings []statefile.Warning, loadRoots func() []string) []doctorCheck {
	state, err := paths.StateDir()
	if err != nil {
		return []doctorCheck{{ID: "state", Label: "状态目录", Status: "error", Detail: err.Error()}}
	}
	now := time.Now()
	var (
		ptydCheck      doctorCheck
		herdrCheck     doctorCheck
		superviseCheck doctorCheck
		diskCheck      doctorCheck
		logCheck       doctorCheck
		freezeChecks   []doctorCheck
		wg             sync.WaitGroup
	)
	wg.Add(6)
	go func() {
		defer wg.Done()
		c := doctorCheck{ID: "ptyd", Label: "终端服务 ptyd", Status: "error"}
		if socket, err := paths.ResolveSocketPath(filepath.Join(state, ptyd.SocketName)); err != nil {
			c.Detail = err.Error()
		} else {
			c = doctorPTYD(socket, "/proc", "/proc/self/exe")
		}
		ptydCheck = c
	}()
	go func() {
		defer wg.Done()
		herdrCheck = doctorHerdrCore()
	}()
	go func() {
		defer wg.Done()
		superviseCheck = doctorSupervise(filepath.Join(state, "supervise"), now)
	}()
	go func() {
		defer wg.Done()
		diskCheck = doctorDisk(doctorDiskTargets(state, loadRoots), doctorStatfs)
	}()
	go func() {
		defer wg.Done()
		logCheck = doctorLog(filepath.Join(state, "loomd.log"), now)
	}()
	go func() {
		defer wg.Done()
		freezeChecks = doctorFreezes(filepath.Join(state, "diag"), now)
	}()
	stateCheck := doctorStateWarnings(serving, warnings)
	wg.Wait()
	checks := []doctorCheck{
		ptydCheck,
		herdrCheck,
		superviseCheck,
		diskCheck,
		stateCheck,
		logCheck,
	}
	if check := legacyEditorCheck(state); check != nil {
		checks = append(checks, *check)
	}
	return append(checks, freezeChecks...)
}

// The old editor supervisor survived a serve restart. Its PID file also
// survived normal exits, so only the held lock is evidence of a live editor.
// It may still own unsaved work. Never signal it or remove its data here.
func legacyEditorCheck(state string) *doctorCheck {
	f, err := os.OpenFile(filepath.Join(state, "vscode", "vscode.pid"), os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err == nil {
		defer f.Close()
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
		if err == nil {
			return nil
		}
	}
	c := &doctorCheck{ID: "legacy-editor", Label: "旧版编辑器"}
	if errors.Is(err, syscall.EWOULDBLOCK) {
		c.Status, c.Detail = "warn", "旧版内嵌编辑器仍在运行"
		c.Remedy = "保存旧窗口里的文件后，使用升级前的 Argo 程序执行 vscode stop。现有终端会保留。"
	} else {
		c.Status, c.Detail = "unknown", err.Error()
	}
	return c
}

// doctorHerdrCore reports the resolved herdr-core binary/seed version and live
// socket status without auto-starting a server or creating any state directories.
func doctorHerdrCore() doctorCheck {
	c := doctorCheck{ID: "herdrcore", Label: "终端底座 herdr-core", Status: "ok"}
	binInfo, bundled, binErr := herdrcore.ResolveInfoReadOnly()
	binDesc := ""
	switch {
	case binErr == nil && binInfo.Path != "":
		binDesc = fmt.Sprintf("%s（v%s）", binInfo.Path, binInfo.Version)
	case binErr == nil && bundled:
		binDesc = fmt.Sprintf("内置种子包（v%s）", binInfo.Version)
	}

	sock, owned, sockErr := herdrcore.ResolveSocketReadOnly()
	if sockErr != nil {
		if binErr != nil {
			c.Status, c.Detail, c.Remedy = "warn", binErr.Error()+"；socket 解析失败："+sockErr.Error(), "运行 argo hc update 安装 herdr-core"
			return c
		}
		c.Status, c.Detail = "warn", binDesc+"；socket 解析失败："+sockErr.Error()
		return c
	}

	ownedCopy := owned
	cl, err := herdrcore.NewClient(herdrcore.ClientOptions{
		Socket:       sock,
		Owned:        &ownedCopy,
		AutoStart:    false,
		DialTimeout:  time.Second,
		HelloTimeout: 2 * time.Second,
	})
	if err != nil {
		c.Status, c.Detail = "warn", err.Error()
		return c
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	st, err := cl.ServerStatus(ctx)
	switch {
	case err == nil && st != nil:
		c.Detail = fmt.Sprintf("运行中（pid %d，v%s，活跃终端 %d 个，socket %s）", st.PID, st.Version, st.Live, sock)
		if binDesc != "" {
			c.Detail += "；候选 " + binDesc
			if binInfo.Version != "" && st.Version != binInfo.Version {
				c.Status = "warn"
				c.Remedy = "运行 argo hc restart 无损热重启切换到新版本二进制"
			}
		}
	case errors.Is(err, herdrcore.ErrNoSocket):
		if binErr != nil {
			c.Status, c.Detail, c.Remedy = "warn", "未运行，且未找到可用的 herdr-core 二进制："+binErr.Error(), "运行 argo hc update 安装 herdr-core"
			return c
		}
		c.Status = "unknown"
		c.Detail = fmt.Sprintf("未运行（打开首个终端时自动启动，socket %s）；候选 %s", sock, binDesc)
	case errors.Is(err, herdrcore.ErrBusy):
		c.Status, c.Detail, c.Remedy = "warn", fmt.Sprintf("socket %s 连接繁忙或未及时应答：%v", sock, err), "执行 argo hc status 查看状态，必要时执行 argo hc restart"
	default:
		c.Status, c.Detail, c.Remedy = "warn", fmt.Sprintf("检查 %s 异常：%v", sock, err), "执行 argo hc status 查看详情"
	}
	return c
}

// doctorPTYD compares the running ptyd with this loomd: the protocol through
// the hello (a mismatch is refused there), the binary through /proc. A ptyd
// left on an older binary keeps working; restarting it ends its terminals,
// so the check says how many are alive (the D68 preflight lists them).
func doctorPTYD(socket, proc, self string) doctorCheck {
	c := doctorCheck{ID: "ptyd", Label: "终端服务 ptyd", Status: "ok"}
	client := &ptyd.Client{Socket: socket} // no Spawn: never starts one
	hello, err := client.ProbeHelloWithin(context.Background(), time.Second, 2*time.Second)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		c.Status, c.Detail = "unknown", "未运行；serve 打开第一个终端时启动"
		return c
	}
	if err != nil {
		c.Status, c.Detail, c.Remedy = "warn", "没有正常应答："+err.Error(), "查看 argo logs ptyd；ptyd 忙或协议不同都会这样"
		return c
	}
	pid := hello.PID
	c.Detail = fmt.Sprintf("pid %d，协议 v%d 与 Argo 一致", pid, ptyd.Version)
	if runtime.GOOS != "linux" {
		c.Detail += "；本平台无 /proc，未核对二进制"
		return c
	}
	exe := filepath.Join(proc, strconv.Itoa(pid), "exe")
	theirs, err := os.Stat(exe)
	if err != nil {
		c.Status, c.Detail = "unknown", c.Detail+"；无法读取 ptyd 的二进制："+err.Error()
		return c
	}
	ours, err := os.Stat(self)
	if err != nil {
		c.Status, c.Detail = "unknown", c.Detail+"；无法读取本 Argo 的二进制："+err.Error()
		return c
	}
	if os.SameFile(theirs, ours) {
		c.Detail += "，与本 Argo 是同一个二进制"
		return c
	}
	name, _ := os.Readlink(exe)
	mine, _ := os.Readlink(self)
	c.Status = "warn"
	c.Detail += "；ptyd 运行的是 " + name + "，本 Argo 是 " + mine
	lossless := ptyd.HelloSupportsLosslessDetach(hello)
	if list, err := client.List(); err != nil {
		c.Detail += "；活终端数未知：" + err.Error()
	} else {
		alive := 0
		for _, t := range list {
			if t.Alive {
				alive++
			}
		}
		if lossless {
			c.Detail += fmt.Sprintf("；还有 %d 个活终端（支持无损热重启）", alive)
		} else {
			c.Detail += fmt.Sprintf("；还有 %d 个活终端，重启 ptyd 前会先列出", alive)
		}
	}
	if lossless {
		c.Remedy = "在「设置 › 关于」点击「无损重启」或运行 argo ptyd restart 无损热重启换到当前版本；现有终端与 Agent 会话保持运行"
	} else {
		c.Remedy = "终端空闲时重启 ptyd 换到当前版本；重启会结束上面这些终端"
	}
	return c
}

// doctorSupervise counts the supervisor's restarts of serve from its record
// (events.jsonl survives the supervisor), so a serve that keeps crashing shows
// up even when every check of the moment passes.
func doctorSupervise(dir string, now time.Time) doctorCheck {
	c := doctorCheck{ID: "supervise", Label: "看护与重启", Status: "ok"}
	running := "看护进程未运行（serve 不是以 --daemon 启动时没有看护）"
	if pid, err := supervise.RunningPID(dir); err != nil {
		c.Status, c.Detail = "unknown", "无法读取看护进程状态："+err.Error()
		return c
	} else if pid > 0 {
		running = fmt.Sprintf("看护进程 pid %d", pid)
	}
	events, err := supervise.ReadEvents(dir, 1000)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		c.Status, c.Detail = "unknown", running+"；读不了重启记录："+err.Error()
		return c
	}
	var hour, day int
	var last *supervise.Event
	for i, e := range events {
		if e.Kind != supervise.KindCrash && e.Kind != supervise.KindStartFail && e.Kind != supervise.KindRollback {
			continue
		}
		last = &events[i]
		if e.Kind != supervise.KindCrash {
			continue
		}
		if age := now.Sub(e.Time); age <= 24*time.Hour {
			day++
			if age <= time.Hour {
				hour++
			}
		}
	}
	c.Detail = fmt.Sprintf("%s；serve 近 1 小时重启 %d 次，近 24 小时 %d 次", running, hour, day)
	if last != nil {
		c.Detail += "；最近一次（" + last.Time.Local().Format("01-02 15:04:05") + "）：" + model.Clip(model.OneLine(last.Message), 200)
	}
	if hour > 3 {
		c.Status, c.Remedy = "warn", "argo logs 查看 serve 退出前的输出；重启太频繁时页面和 Mac 会反复断开"
	}
	return c
}

type doctorDiskTarget struct{ label, path string }

// doctorDiskTargets are the state directory, the data directory (task
// worktrees by default) and every workspace root. A directory that does not
// exist yet is measured where it would be created.
func doctorDiskTargets(state string, loadRoots func() []string) []doctorDiskTarget {
	targets := []doctorDiskTarget{{"状态目录", state}}
	if data, err := paths.DataDir(); err == nil {
		targets = append(targets, doctorDiskTarget{"数据目录", data})
	}
	if loadRoots != nil {
		for _, r := range loadRoots() {
			targets = append(targets, doctorDiskTarget{"仓库", r})
		}
	}
	return targets
}

// doctorStatfs returns the bytes available to this user and the device id
// the filesystem is told apart by.
func doctorStatfs(path string) (free uint64, device uint64, err error) {
	for {
		info, err := os.Stat(path)
		if err == nil {
			var fs syscall.Statfs_t
			if err := syscall.Statfs(path, &fs); err != nil {
				return 0, 0, err
			}
			return fs.Bavail * uint64(fs.Bsize), uint64(info.Sys().(*syscall.Stat_t).Dev), nil
		}
		parent := filepath.Dir(path)
		if !errors.Is(err, os.ErrNotExist) || parent == path {
			return 0, 0, err
		}
		path = parent
	}
}

// doctorDisk reports the free space of each filesystem the targets live on;
// <2 GiB warns and <500 MiB is an error.
func doctorDisk(targets []doctorDiskTarget, statfs func(string) (uint64, uint64, error)) doctorCheck {
	type disk struct {
		free  uint64
		first doctorDiskTarget
		repos int
	}
	c := doctorCheck{ID: "disk", Label: "剩余空间", Status: "ok"}
	var order []uint64
	disks := map[uint64]*disk{}
	var failed []string
	for _, t := range targets {
		free, device, err := statfs(t.path)
		if err != nil {
			failed = append(failed, t.label+" "+t.path+"："+err.Error())
			continue
		}
		d := disks[device]
		if d == nil {
			d = &disk{free: free, first: t}
			disks[device] = d
			order = append(order, device)
		}
		if t.label == "仓库" {
			d.repos++
		}
	}
	rank := map[string]int{"ok": 0, "unknown": 1, "warn": 2, "error": 3}
	var parts []string
	for _, device := range order {
		d := disks[device]
		part := d.first.label + " " + d.first.path
		if d.repos > 0 && d.first.label != "仓库" {
			part += fmt.Sprintf(" 等（含 %d 个仓库）", d.repos)
		} else if d.repos > 1 {
			part += fmt.Sprintf(" 等 %d 个仓库", d.repos)
		}
		status := "ok"
		switch {
		case d.free < 500<<20:
			status = "error"
		case d.free < 2<<30:
			status = "warn"
		}
		if rank[status] > rank[c.Status] {
			c.Status = status
		}
		parts = append(parts, part+"："+doctorBytes(d.free))
	}
	if len(failed) > 0 {
		parts = append(parts, "无法读取 "+strings.Join(failed, "；"))
		if c.Status == "ok" {
			c.Status = "unknown"
		}
	}
	c.Detail = strings.Join(parts, "；")
	if c.Status == "warn" || c.Status == "error" {
		c.Remedy = "清理所在分区：陈旧的工作树、构建产物、Argo 日志；空间不足时状态文件和 git 写入会失败"
	}
	return c
}

func doctorBytes(n uint64) string {
	if n >= 1<<30 {
		return fmt.Sprintf("剩余 %.1f GiB", float64(n)/(1<<30))
	}
	return fmt.Sprintf("剩余 %d MiB", n>>20)
}

// doctorStateWarnings lists the state files this serve set aside as invalid
// when it started (statefile.Quarantine keeps the bytes under a backup name).
func doctorStateWarnings(serving bool, warnings []statefile.Warning) doctorCheck {
	c := doctorCheck{ID: "statefiles", Label: "隔离的状态文件", Status: "ok", Detail: "本次 serve 启动后没有隔离状态文件"}
	if !serving {
		c.Status, c.Detail = "unknown", "只有运行中的 serve 知道；在 Mac 的体检窗口查看"
		return c
	}
	if len(warnings) == 0 {
		return c
	}
	var parts []string
	for _, w := range warnings {
		parts = append(parts, w.Component+"：备份在 "+w.Backup+"（"+model.Clip(model.OneLine(w.Reason), 120)+"）")
	}
	c.Status, c.Detail = "warn", strings.Join(parts, "；")
	c.Remedy = "相关设置已按默认重建；需要找回时从备份文件手动恢复"
	return c
}

// doctorLogLines bounds how far back loomd.log is read.
const doctorLogLines = 5000

var (
	// loomd.log mixes loomd's own lines (RFC 3339 prefix), Go's log
	// package (2006/01/02 15:04:05) and child output without a date, which
	// takes the time of the dated line before it.
	doctorLogRFC3339 = regexp.MustCompile(`^(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?(?:Z|[+-]\d\d:\d\d)) `)
	doctorLogStd     = regexp.MustCompile(`^(\d{4}/\d\d/\d\d \d\d:\d\d:\d\d) `)
	// loomd writes no log levels; these are the error forms its lines use.
	doctorLogError = regexp.MustCompile(`(?i)level=error|\berror[=:]|\bpanic\b|fatal error|失败|错误`)
)

// doctorLog counts the error lines loomd.log got in the last hour.
func doctorLog(path string, now time.Time) doctorCheck {
	c := doctorCheck{ID: "log", Label: "loomd.log 最近 1 小时", Status: "ok"}
	lines, err := logrotate.Tail(path, doctorLogLines, loomdLog)
	if errors.Is(err, os.ErrNotExist) {
		c.Detail = "还没有 loomd.log"
		return c
	}
	if err != nil {
		c.Status, c.Detail = "unknown", err.Error()
		return c
	}
	var at time.Time
	var count int
	var last string
	var lastAt time.Time
	reachedHourAgo := len(lines) < doctorLogLines
	for _, line := range lines {
		if len(line) >= 20 && line[0] >= '0' && line[0] <= '9' {
			switch line[4] {
			case '-':
				if doctorLogRFC3339.MatchString(line) {
					if sp := strings.IndexByte(line, ' '); sp > 0 {
						at, _ = time.Parse(time.RFC3339Nano, line[:sp])
					}
				}
			case '/':
				if doctorLogStd.MatchString(line) {
					at, _ = time.ParseInLocation("2006/01/02 15:04:05", line[:19], time.Local)
				}
			}
		}
		if at.IsZero() {
			continue
		}
		if now.Sub(at) > time.Hour {
			reachedHourAgo = true
			continue
		}
		if doctorLogError.MatchString(line) {
			count++
			last, lastAt = line, at
		}
	}
	if count == 0 {
		c.Detail = "没有错误行"
		return c
	}
	n := strconv.Itoa(count)
	if !reachedHourAgo {
		n = "至少 " + n // the last doctorLogLines lines are all from this hour
	}
	c.Status = "warn"
	c.Detail = n + " 行错误；最后一条（" + lastAt.Local().Format("15:04:05") + "）：" + model.Clip(model.OneLine(last), 200)
	c.Remedy = "argo logs 查看前后文"
	return c
}
