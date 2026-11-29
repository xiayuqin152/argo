package providers

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"loom/internal/hostenv"
	"loom/internal/testisolate"
)

func TestListLocalesRejectsFailedAndEmptyEnumeration(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name, script string
		want         []string
		utf8         string
	}{
		{"utf8", "printf 'C\\nC.utf8\\nPOSIX\\n'", []string{"C", "C.utf8", "POSIX"}, "C.utf8"},
		{"noUTF8", "printf 'C\\nPOSIX\\n'", []string{"C", "POSIX"}, ""},
		{"empty", "exit 0", nil, ""},
		{"failedWithUTF8Output", "printf 'C.utf8\\n'; exit 1", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			taskTestScript(t, filepath.Join(dir, "locale"), `[ "$1" = -a ] && [ "$LC_ALL" = C ] || exit 2`+"\n"+tc.script)
			t.Setenv("PATH", testisolate.Path(dir))
			got := listLocales()
			if !slices.Equal(got, tc.want) || pickUTF8Locale(got) != tc.utf8 {
				t.Fatalf("locale enumeration=%q UTF8=%q, want %q %q", got, pickUTF8Locale(got), tc.want, tc.utf8)
			}
		})
	}
}

// BG246-02: the fill is a UTF-8 locale `locale -a` lists, C first; a machine
// without one gets nothing (a name it lacks only makes setlocale complain).
func TestPickUTF8Locale(t *testing.T) {
	for _, tc := range []struct {
		listed []string
		want   string
	}{
		{[]string{"C", "C.utf8", "POSIX", "en_US.utf8"}, "C.utf8"},
		{[]string{"C", "C.UTF-8", "zh_CN.UTF-8"}, "C.UTF-8"},
		{[]string{"C", "POSIX", "zh_CN.utf8", "en_US.utf8"}, "en_US.utf8"}, // CentOS 7: no C.UTF-8
		{[]string{"C", "POSIX", "zh_CN.utf8"}, "zh_CN.utf8"},
		{[]string{"C", "POSIX", "en_US", "en_US.iso88591"}, ""},
		{nil, ""}, // no `locale` program
	} {
		if got := pickUTF8Locale(tc.listed); got != tc.want {
			t.Errorf("%q: %q, want %q", tc.listed, got, tc.want)
		}
	}
}

// FT64-05: a launcher with no locale (cron @reboot, launchd) gets that
// locale; any value of LC_ALL, LC_CTYPE or LANG the user has stays as it is.
func TestUTF8Locale(t *testing.T) {
	old := availableUTF8
	t.Cleanup(func() { availableUTF8 = old })
	availableUTF8 = func() string { return "C.utf8" }
	for _, tc := range []struct{ in, want []string }{
		{[]string{"PATH=/bin"}, []string{"PATH=/bin", "LANG=C.utf8"}},
		{[]string{"LANG=", "LC_ALL=", "PATH=/bin", "LC_MESSAGES=zh_CN.UTF-8"}, []string{"PATH=/bin", "LC_MESSAGES=zh_CN.UTF-8", "LANG=C.utf8"}},
		{[]string{"LANG=zh_CN.GB18030"}, []string{"LANG=zh_CN.GB18030"}},
		{[]string{"LC_ALL=C", "LANG="}, []string{"LC_ALL=C", "LANG="}},
		{[]string{"LC_CTYPE=zh_CN.UTF-8"}, []string{"LC_CTYPE=zh_CN.UTF-8"}},
	} {
		if got := UTF8Locale(slices.Clone(tc.in)); !slices.Equal(got, tc.want) {
			t.Errorf("%q = %q, want %q", tc.in, got, tc.want)
		}
	}
	// Every child launch (ptyd's terminals, tasks, probes) goes through it.
	if got := ChildEnvironment([]string{"PATH=/bin", "LOOM_RUN_ID=r"}); !slices.Equal(got, []string{"PATH=/bin", "LANG=C.utf8"}) {
		t.Fatalf("ChildEnvironment = %q", got)
	}
	// No UTF-8 locale on this machine: nothing added (loomd doctor says so).
	availableUTF8 = func() string { return "" }
	if got := UTF8Locale([]string{"LANG=", "PATH=/bin"}); !slices.Equal(got, []string{"LANG=", "PATH=/bin"}) {
		t.Fatalf("without a UTF-8 locale: %q", got)
	}
}

// The real `locale -a` of the test machine (glibc lists C.utf8 since 2.35;
// macOS lists en_US.UTF-8) gives a name, or "" without the program.
func TestAvailableUTF8LocaleOnThisMachine(t *testing.T) {
	name := pickUTF8Locale(listLocales())
	t.Logf("UTF-8 locale here: %q", name)
	if name != "" && !isUTF8Locale(name) {
		t.Fatalf("%q is not a UTF-8 locale", name)
	}
}

// U175: a loomd started by systemd (PATH=/usr/bin:/bin) still gives every
// child — ptyd's terminals, task runners and their CLIs — the user's
// ~/.local/bin.
func TestChildEnvironmentFindsUserTools(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	local := filepath.Join(home, ".local", "bin")
	os.MkdirAll(local, 0700)
	os.WriteFile(filepath.Join(local, "extcli"), []byte("#!/bin/sh\n"), 0700)
	env := ChildEnvironment([]string{"PATH=/usr/bin:/bin"})
	i := slices.IndexFunc(env, func(e string) bool { return strings.HasPrefix(e, "PATH=") })
	if i < 0 || hostenv.LookPath("extcli", strings.TrimPrefix(env[i], "PATH=")) != filepath.Join(local, "extcli") {
		t.Fatalf("PATH %q", env)
	}
}
