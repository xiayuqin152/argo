package install

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// legacyInstall makes what Argo 1.0.9 left: <Base>/<version>-<sha8>/loomd and
// the link ~/.local/bin/loomd pointing at it. It returns the version directory.
func legacyInstall(t *testing.T, l Layout, version string) string {
	t.Helper()
	body := []byte("#!/bin/sh\nexit 0\n")
	sum := sha256.Sum256(body)
	dir, err := DirName(version, hex.EncodeToString(sum[:]))
	if err != nil {
		t.Fatal(err)
	}
	v := filepath.Join(l.Base, dir)
	if err := os.MkdirAll(v, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v, "loomd"), body, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(l.LegacyLink()), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(v, "loomd"), l.LegacyLink()); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestLegacyLinkIsNextToTheLinkAndOnlyForTheDefaultName(t *testing.T) {
	l := layout(t)
	if want := filepath.Join(filepath.Dir(l.Link), "loomd"); l.LegacyLink() != want {
		t.Fatalf("LegacyLink = %q, want %q", l.LegacyLink(), want)
	}
	custom := Layout{Base: l.Base, Link: filepath.Join(t.TempDir(), "Argo")}
	if custom.LegacyLink() != "" {
		t.Fatalf("a custom link has no old name: %q", custom.LegacyLink())
	}
	if res, err := custom.RetireLegacy(nil); err != nil || res != LegacyNone {
		t.Fatalf("custom link: %v %v", res, err)
	}
}

func TestRetireLegacyRemovesTheLinkOfAnOlderInstall(t *testing.T) {
	l := layout(t)
	old := legacyInstall(t, l, "1.0.9")
	if _, err := l.Install(binary(t, "#!/bin/sh\nexit 0\n"), "2.0.0"); err != nil {
		t.Fatal(err)
	}
	res, err := l.RetireLegacy(func() bool { return false })
	if err != nil || res != LegacyRemoved {
		t.Fatalf("RetireLegacy = %v %v", res, err)
	}
	if _, err := os.Lstat(l.LegacyLink()); !os.IsNotExist(err) {
		t.Fatalf("loomd link still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(old, "loomd")); err != nil {
		t.Fatalf("the old version directory is pruning's business, not the link's: %v", err)
	}
	if res, err := l.RetireLegacy(nil); err != nil || res != LegacyNone {
		t.Fatalf("second call: %v %v", res, err)
	}
}

// The link is the user's when Argo did not make it: a copied binary, or a
// link into somebody else's tree.
func TestRetireLegacyLeavesWhatTheUserOwns(t *testing.T) {
	l := layout(t)
	if _, err := l.Install(binary(t, "#!/bin/sh\nexit 0\n"), "2.0.0"); err != nil {
		t.Fatal(err)
	}
	for name, make := range map[string]func(link string){
		"plain file": func(link string) { os.WriteFile(link, []byte("#!/bin/sh\n"), 0755) },
		"foreign link": func(link string) {
			other := filepath.Join(t.TempDir(), "loomd")
			os.WriteFile(other, []byte("x"), 0755)
			os.Symlink(other, link)
		},
		"link to something that is no daemon": func(link string) {
			os.MkdirAll(filepath.Join(l.Base, "x-aaaaaaaa"), 0755)
			os.WriteFile(filepath.Join(l.Base, "x-aaaaaaaa", "notes.txt"), nil, 0644)
			os.Symlink(filepath.Join(l.Base, "x-aaaaaaaa", "notes.txt"), link)
		},
	} {
		os.Remove(l.LegacyLink())
		make(l.LegacyLink())
		before, _ := os.Readlink(l.LegacyLink())
		res, err := l.RetireLegacy(func() bool { return false })
		if err != nil || res != LegacyForeign {
			t.Fatalf("%s: RetireLegacy = %v %v", name, res, err)
		}
		if after, _ := os.Readlink(l.LegacyLink()); after != before {
			t.Fatalf("%s: the link was touched: %q -> %q", name, before, after)
		}
		if _, err := os.Lstat(l.LegacyLink()); err != nil {
			t.Fatalf("%s: removed: %v", name, err)
		}
	}
}

// A running Agent has the path in its hooks; the link stays and keeps
// resolving, to the new binary, until nothing needs it.
func TestRetireLegacyKeepsALinkThatIsStillInUseAndRepointsIt(t *testing.T) {
	l := layout(t)
	old := legacyInstall(t, l, "1.0.9")
	v2, err := l.Install(binary(t, "#!/bin/sh\nexit 0\n"), "2.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(old, filepath.Join(filepath.Dir(l.Link), "step")); err != nil {
		t.Fatal(err)
	}
	if err := symlinkAtomic("step/../"+filepath.Base(v2)+"/argo", l.Link); err != nil {
		t.Fatal(err)
	}
	res, err := l.RetireLegacy(func() bool { return true })
	if err != nil || res != LegacyKept {
		t.Fatalf("RetireLegacy = %v %v", res, err)
	}
	got, err := os.Readlink(l.LegacyLink())
	if err != nil || got != filepath.Join(v2, "argo") {
		t.Fatalf("kept link points at %q (%v), want the new binary %q", got, err, filepath.Join(v2, "argo"))
	}
	// Still ours: once nothing needs it, it goes.
	if res, err := l.RetireLegacy(func() bool { return false }); err != nil || res != LegacyRemoved {
		t.Fatalf("second call = %v %v", res, err)
	}
	if _, err := os.Lstat(l.LegacyLink()); !os.IsNotExist(err) {
		t.Fatalf("link still there: %v", err)
	}
}

func TestRetireLegacyMovesALinkWhoseVersionWasPruned(t *testing.T) {
	l := layout(t)
	old := legacyInstall(t, l, "1.0.9")
	if _, err := l.Install(binary(t, "#!/bin/sh\nexit 0\n"), "2.0.0"); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(old); err != nil {
		t.Fatal(err)
	}
	// Dangling, but it is textually a link into the store: ours.
	if res, err := l.RetireLegacy(func() bool { return false }); err != nil || res != LegacyRemoved {
		t.Fatalf("RetireLegacy = %v %v", res, err)
	}
}

// Cold updates switch argo without retiring loomd. Old callbacks can still
// run through that link until RetireLegacy explicitly removes it.
func TestInstallOverALoomdInstallKeepsAndLaterPrunesTheOldVersion(t *testing.T) {
	l := layout(t)
	old := legacyInstall(t, l, "1.0.9")
	cli := filepath.Join(filepath.Dir(l.Link), "argo-cli")
	for _, link := range []string{l.Link, cli} {
		if err := os.Symlink("loomd", link); err != nil {
			t.Fatal(err)
		}
	}
	for _, version := range []string{"2.0.0", "3.0.0"} {
		dir := installVersion(t, l, version)
		if got := target(t, l); got != filepath.Join(dir, "argo") {
			t.Fatalf("argo after %s: %s", version, got)
		}
		if got, err := os.ReadFile(cli); err != nil || string(got) != version {
			t.Fatalf("argo-cli after %s: %q, %v", version, got, err)
		}
		if err := exec.Command(l.LegacyLink()).Run(); err != nil {
			t.Fatalf("loomd after %s: %v", version, err)
		}
	}
	if res, err := l.RetireLegacy(nil); err != nil || res != LegacyRemoved {
		t.Fatalf("retire loomd: %v, %v", res, err)
	}
	installVersion(t, l, "4.0.0")
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("the loomd version directory is never pruned: %v", err)
	}
}

// The new serve of a Mac push runs from <version>/loomd and has to add the
// argo file, link and alias beside it, without taking the old link away.
func TestAdoptGivesALoomdVersionTheArgoName(t *testing.T) {
	l := layout(t)
	v := legacyInstall(t, l, "1.0.9")
	exe := filepath.Join(v, "loomd")
	step := filepath.Join(t.TempDir(), "step")
	if err := os.Symlink(v, step); err != nil {
		t.Fatal(err)
	}
	if err := l.Adopt(step + "/../" + filepath.Base(v) + "/loomd"); err != nil {
		t.Fatal(err)
	}
	want, _ := os.ReadFile(exe)
	got, err := os.ReadFile(filepath.Join(v, "argo"))
	if err != nil || string(got) != string(want) {
		t.Fatalf("argo file: %q %v", got, err)
	}
	if info, _ := os.Stat(filepath.Join(v, "argo")); info.Mode().Perm()&0111 == 0 {
		t.Fatalf("argo file is not executable: %v", info.Mode())
	}
	if target(t, l) != filepath.Join(v, "argo") {
		t.Fatalf("argo link -> %q", target(t, l))
	}
	if alias, err := os.Readlink(filepath.Join(filepath.Dir(l.Link), "argo-cli")); err != nil || alias != "argo" {
		t.Fatalf("argo-cli -> %q (%v)", alias, err)
	}
	if got, _ := os.Readlink(l.LegacyLink()); got != exe {
		t.Fatalf("Adopt must leave the old link to the supervisor's rollback: %q", got)
	}
	if err := l.Adopt(exe); err != nil {
		t.Fatalf("second Adopt: %v", err)
	}
	if err := l.Adopt(binary(t, "x")); err == nil {
		t.Fatal("Adopt took a file outside the store")
	}
}

func TestEnsureCLIMovesTheAliasOfAnOlderInstallAndKeepsAForeignOne(t *testing.T) {
	l := layout(t)
	if err := os.MkdirAll(filepath.Dir(l.Link), 0755); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(filepath.Dir(l.Link), "argo-cli")
	for _, old := range []string{"loomd", l.LegacyLink()} {
		os.Remove(alias)
		if err := os.Symlink(old, alias); err != nil {
			t.Fatal(err)
		}
		if err := l.EnsureCLI(); err != nil {
			t.Fatalf("alias -> %s: %v", old, err)
		}
		if got, _ := os.Readlink(alias); got != "argo" {
			t.Fatalf("alias -> %q, want argo (was %s)", got, old)
		}
	}
	os.Remove(alias)
	os.Symlink("/usr/bin/true", alias)
	if err := l.EnsureCLI(); err == nil {
		t.Fatal("a foreign argo-cli was replaced")
	}
	if got, _ := os.Readlink(alias); got != "/usr/bin/true" {
		t.Fatalf("foreign alias changed: %q", got)
	}
}

// Saved records (a queued task's executable, an Agent's hook command) hold
// the old link or a loomd-named version binary.
func TestStablePathKnowsTheOldNames(t *testing.T) {
	l := layout(t)
	v := legacyInstall(t, l, "1.0.9")
	exe := filepath.Join(v, "loomd")
	if got := StablePath(l.LegacyLink()); got != l.LegacyLink() {
		t.Fatalf("without an argo link the old one stays: %q", got)
	}
	if err := l.Adopt(exe); err != nil {
		t.Fatal(err)
	}
	if got := StablePath(l.LegacyLink()); got != l.Link {
		t.Fatalf("StablePath(old link) = %q, want %q", got, l.Link)
	}
	if got := StablePath(exe); got != l.Link {
		t.Fatalf("StablePath(<version>/loomd) = %q, want %q", got, l.Link)
	}
	if !l.Manages(exe) {
		t.Fatal("a loomd-named version binary is managed")
	}
}

// Either name executing keeps the version directory.
func TestProtectVersionSeesARunningLoomdNamedBinary(t *testing.T) {
	l := layout(t)
	v := legacyInstall(t, l, "1.0.9")
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(sleep)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(v, "loomd")
	os.Remove(bin)
	if err := os.WriteFile(bin, data, 0755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "300")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	if release, inUse, err := protectVersion(v); err != nil || !inUse || release != nil {
		if release != nil {
			release()
		}
		t.Fatalf("a running loomd binary was not protected: inUse=%v err=%v", inUse, err)
	}
}

// While a supervisor of 1.0.9 runs the daemon its loomd link is the Link of
// the layout that installs, and argo and argo-cli are aliases of it.
func TestEnsureCLIMakesArgoAndArgoCLIFollowTheLoomdLink(t *testing.T) {
	l := layout(t)
	legacy := Layout{Base: l.Base, Link: l.LegacyLink()}
	if !legacy.FollowsLegacy() || l.FollowsLegacy() {
		t.Fatalf("FollowsLegacy: loomd %v, argo %v", legacy.FollowsLegacy(), l.FollowsLegacy())
	}
	if err := os.MkdirAll(filepath.Dir(l.Link), 0755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Dir(l.Link)
	if err := legacy.EnsureCLI(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"argo", "argo-cli"} {
		if got, err := os.Readlink(filepath.Join(bin, name)); err != nil || got != "loomd" {
			t.Fatalf("%s -> %q (%v), want loomd", name, got, err)
		}
	}
	if err := legacy.EnsureCLI(); err != nil {
		t.Fatalf("second call: %v", err)
	}

	// What an install under the argo name left: both names are Argo's own.
	v := legacyInstall(t, l, "1.0.9")
	for name, target := range map[string]string{"argo": filepath.Join(v, "loomd"), "argo-cli": "argo"} {
		os.Remove(filepath.Join(bin, name))
		if err := os.Symlink(target, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := legacy.EnsureCLI(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"argo", "argo-cli"} {
		if got, _ := os.Readlink(filepath.Join(bin, name)); got != "loomd" {
			t.Fatalf("%s -> %q, want it moved to follow loomd", name, got)
		}
	}

	// The user's own argo is never replaced.
	os.Remove(filepath.Join(bin, "argo"))
	if err := os.Symlink("/usr/bin/true", filepath.Join(bin, "argo")); err != nil {
		t.Fatal(err)
	}
	if err := legacy.EnsureCLI(); err == nil {
		t.Fatal("a foreign argo was replaced")
	}
	if got, _ := os.Readlink(filepath.Join(bin, "argo")); got != "/usr/bin/true" {
		t.Fatalf("foreign argo changed: %q", got)
	}
}

// Taking loomd away would take an argo that still follows it along.
func TestRetireLegacyRefusesWhileArgoIsAnAliasOfTheLink(t *testing.T) {
	l := layout(t)
	legacyInstall(t, l, "1.0.9")
	if err := os.Symlink("loomd", l.Link); err != nil {
		t.Fatal(err)
	}
	res, err := l.RetireLegacy(func() bool { return false })
	if err == nil || res != LegacyKept {
		t.Fatalf("RetireLegacy = %v %v", res, err)
	}
	if _, err := os.Lstat(l.LegacyLink()); err != nil {
		t.Fatalf("the link went: %v", err)
	}
}
