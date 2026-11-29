package providers

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoginShellCommandExpandsAliasFromPrivateRC(t *testing.T) {
	if isolate(t) {
		return
	}
	if _, err := os.Stat("/bin/bash"); err != nil {
		t.Skipf("bash unavailable: %v", err)
	}
	home := t.TempDir()
	bin := filepath.Join(home, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(home, "args.log")
	marker := filepath.Join(home, "injected")
	writeAliasFixture(t, filepath.Join(bin, "fixture-cli"), "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$ALIAS_TEST_LOG\"\n", 0755)
	writeAliasFixture(t, filepath.Join(home, ".bashrc"), "alias fixture-ld="+filepath.Join(bin, "fixture-cli")+"\n", 0600)
	writeAliasFixture(t, filepath.Join(home, ".bash_profile"), ". \"$HOME/.bashrc\"\n", 0600)
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/bash")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("ALIAS_TEST_LOG", log)

	args := []string{"two words", "quote'$(touch " + marker + ")"}
	out, err := runAliasLoginShell(t, LoginShellCommand(append([]string{"fixture-ld"}, args...)))
	if err != nil {
		t.Fatalf("login shell did not expand alias: %v\n%s", err, out)
	}
	got, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Join(args, "\n") + "\n"; string(got) != want {
		t.Fatalf("alias arguments = %q, want %q", got, want)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("alias argument was evaluated as shell syntax: %v", err)
	}
}

func TestLoginShellCommandDoesNotEvaluateUnsafeCommandNames(t *testing.T) {
	if isolate(t) {
		return
	}
	if _, err := os.Stat("/bin/bash"); err != nil {
		t.Skipf("bash unavailable: %v", err)
	}
	home := t.TempDir()
	writeAliasFixture(t, filepath.Join(home, ".bash_profile"), "", 0600)
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/bash")
	marker := filepath.Join(home, "injected")
	commands := []string{
		"fixture-ld; touch " + marker,
		"$(touch " + marker + ")",
		"fixture-ld' ; touch " + marker + " ; #",
		"fixture-ld\ntouch " + marker,
	}
	for _, command := range commands {
		out, err := runAliasLoginShell(t, LoginShellCommand([]string{command}))
		if err == nil {
			t.Fatalf("unsafe command name %q succeeded unexpectedly: %s", command, out)
		}
		if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
			t.Fatalf("unsafe command name %q executed shell syntax: %v", command, statErr)
		}
	}
}

func runAliasLoginShell(t *testing.T, argv []string) ([]byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("login shell did not finish before its deadline: %v\n%s", ctx.Err(), out)
	}
	return out, err
}

func writeAliasFixture(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}
