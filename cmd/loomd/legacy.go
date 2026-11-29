package main

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"loom/internal/binname"
	"loom/internal/install"
	"loom/internal/paths"
	"loom/internal/preflight"
)

// Argo 1.0.9 and older installed this program as loomd. Moving a machine to
// the argo name happens in three places:
//
//   - `argo install` / `argo setup` on the machine: install under the argo
//     name, then take the old link and autostart entries away (finishInstall);
//   - the Mac pushes the new version to a machine whose daemon still runs
//     under a supervisor of 1.0.9. That supervisor knows one link, loomd: it
//     is passed to serve as --link, an upgrade switches it, and a rollback
//     points it back at the previous binary. So while such a supervisor
//     runs, loomd stays the link that upgrades switch (serveLayout) and argo
//     and argo-cli are only aliases of it (settleLinks): whatever the
//     supervisor does to the loomd link, all three names follow, a rollback
//     to a 1.0.9 binary included;
//   - the daemon restarts under a new supervisor (a reboot, `argo stop` and
//     `argo serve --daemon`, a handover). Then nothing rolls back to the old
//     name any more: argo becomes a link of its own and sweepLegacy takes the
//     loomd link and the loomd autostart away.
//
// Terminals and Agents are never touched: they live in ptyd, which a serve
// replacement leaves alone. An older ptyd keeps its loomd process name until
// its last terminal ends.

// canonicalLink maps the loomd link that a 1.0.9 supervisor passes on its
// command line (--link) to the argo link next to it; it is only a rollback
// target, and the old one is going away.
func canonicalLink(link string) string {
	if link != "" && filepath.Base(link) == binname.Legacy {
		return filepath.Join(filepath.Dir(link), binname.Name)
	}
	return link
}

// legacyLinkInUse reports whether a live terminal was started with the loomd
// link in its command line or, for Claude, in the hooks file its plugin
// directory holds. Those paths are fixed in a running Agent (its hooks, MCP
// servers and status line call back through the link) and cannot be
// rewritten, so the link must keep resolving until such a terminal ends. A
// ptyd list that cannot be read counts as in use: nothing is removed on a
// guess.
func legacyLinkInUse(link string) bool {
	dir, err := paths.StateDir()
	if err != nil {
		return true
	}
	commands, err := preflight.LiveCommands(dir)
	if err != nil {
		return true
	}
	for _, argv := range commands {
		if commandUsesPath(argv, link) {
			return true
		}
	}
	return false
}

func commandUsesPath(argv []string, path string) bool {
	for i, arg := range argv {
		if strings.Contains(arg, path) {
			return true
		}
		if arg == "--plugin-dir" && i+1 < len(argv) {
			if b, err := os.ReadFile(filepath.Join(argv[i+1], "hooks", "hooks.json")); err == nil && bytes.Contains(b, []byte(path)) {
				return true
			}
		}
	}
	return false
}

// legacyAutostartPresent is whether the machine still has an autostart entry
// under the old name.
func legacyAutostartPresent() bool {
	if path, err := unitFile(legacyUnitName); err == nil {
		if _, err := os.Stat(path); err == nil {
			return true
		}
	}
	tab, err := readCrontabIfAny()
	return err == nil && strings.Contains(tab, legacyCronMarker)
}

// finishInstall completes an install under the argo name: the loomd link of
// an older Argo goes (or stays, pointing at the new binary, while a running
// Agent still calls through it) and autostart entries of the old name are
// replaced. The new install is already in place, so problems here are
// reported and never fail the install.
func finishInstall(l install.Layout, w io.Writer) {
	legacy := l.LegacyLink()
	switch res, err := l.RetireLegacy(func() bool { return legacyLinkInUse(legacy) }); {
	case err != nil:
		fmt.Fprintf(w, "旧的 %s 链接没有处理：%v\n", legacy, err)
	case res == install.LegacyRemoved:
		fmt.Fprintf(w, "已移除旧的 %s 链接；命令现在是 %s\n", legacy, filepath.Base(l.Link))
	case res == install.LegacyKept:
		fmt.Fprintf(w, "旧的 %s 链接暂时保留（已指向新版）：升级前启动的 Agent 的钩子还通过它回调，它们结束后会自动清理\n", legacy)
	case res == install.LegacyForeign:
		fmt.Fprintf(w, "%s 不是 Argo 安装的链接，已保留；命令现在是 %s\n", legacy, filepath.Base(l.Link))
	}
	// Autostart belongs to the machine's default install; a custom --link
	// (the Mac app's private runtime) never has any.
	if def, err := install.DefaultLayout(); err != nil || def.Link != l.Link || !legacyAutostartPresent() {
		return
	}
	if err := autostartEnable(w); err != nil {
		fmt.Fprintf(w, "自启动没有迁移到 argo：%v\n", err)
	}
}

// legacySupervised is whether the supervisor that started this serve is the
// one of 1.0.9: it passes its loomd link as --link, a new one the argo link.
func legacySupervised(link string) bool {
	return link != "" && filepath.Base(link) == binname.Legacy
}

// serveLayout is the layout upgrades install through. Under a 1.0.9
// supervisor its link is the one that supervisor rolls back (see the list
// above); otherwise the default one.
func serveLayout(link string) (install.Layout, error) {
	l, err := install.DefaultLayout()
	if err != nil {
		return l, err
	}
	if legacySupervised(link) {
		l.Link = link
	}
	return l, nil
}

// settleLinks runs at serve's start. Under a 1.0.9 supervisor it makes argo
// and argo-cli follow the loomd link; under a new supervisor it turns what the
// old one left (argo as an alias of loomd, or no argo yet beside a loomd named
// binary) into the real argo link. A link that already names a version is
// never moved: it is the user's install, not this serve's. Nothing is taken
// away here; sweepLegacy does that.
func settleLinks(exe, link string) {
	l, err := serveLayout(link)
	if err != nil || !l.Manages(exe) {
		return
	}
	if legacySupervised(link) {
		if err := l.EnsureCLI(); err != nil {
			log.Printf("migrate to argo: %v", err)
		}
		return
	}
	if info, err := os.Lstat(l.Link); err == nil {
		if target, err := os.Readlink(l.Link); err != nil || info.Mode()&os.ModeSymlink == 0 || target != binname.Legacy {
			return
		}
	}
	if err := l.Adopt(exe); err != nil {
		log.Printf("migrate to argo: %v", err)
	}
}

// legacyLeftovers is whether the link or autostart of the old name is there.
func legacyLeftovers(l install.Layout) bool {
	if legacy := l.LegacyLink(); legacy != "" {
		if _, err := os.Lstat(legacy); err == nil {
			return true
		}
	}
	return legacyAutostartPresent()
}

// sweepLegacy takes the old names away from a machine whose serve runs under
// a new supervisor: at once, then every legacySweepEvery for what had to stay
// (a link that live Agents still call through, a step that failed). It ends
// when nothing of the old names is left, and with the serve.
func sweepLegacy(stop <-chan struct{}) {
	l, err := install.DefaultLayout()
	if err != nil || l.LegacyLink() == "" {
		return
	}
	for {
		if !legacyLeftovers(l) {
			return
		}
		finishInstall(l, log.Writer())
		if !legacyLeftovers(l) {
			return
		}
		select {
		case <-stop:
			return
		case <-time.After(legacySweepEvery):
		}
	}
}

// legacySweepEvery is how often a link or step that had to stay is tried again.
var legacySweepEvery = 10 * time.Minute
