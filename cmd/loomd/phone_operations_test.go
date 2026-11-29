package main

import (
	"bufio"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"loom/internal/paths"
)

func TestPhoneInstallUsesSelectedSerialPrivateSocketAndNeverRetries(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(base, "data"))
	bin := filepath.Join(base, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(base, "record")
	t.Setenv("INSTALL_RECORD", record)
	t.Setenv("ANDROID_SERIAL", "two-phones-b")
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	script := "#!/bin/sh\nprintf '%s\\n' \"$ADB_SERVER_SOCKET\" \"$@\" >> \"$INSTALL_RECORD\"\nexit 7\n"
	if err := os.WriteFile(filepath.Join(bin, "adb"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	socket, err := adbSocket()
	if err != nil {
		t.Fatal(err)
	}
	if err = paths.PrivateSocketDir(filepath.Dir(socket)); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	defer func() { ln.Close(); wg.Wait() }()
	go func() {
		defer wg.Done()
		for {
			c, e := ln.Accept()
			if e != nil {
				return
			}
			fakeADBServer(bufio.NewReader(c), c)
			c.Close()
		}
	}()
	apk := filepath.Join(base, "app space.apk")
	if err = os.WriteFile(apk, []byte("APK fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	err = phoneOperation(context.Background(), []string{"install", apk})
	if err == nil || !strings.Contains(err.Error(), "未自动重试") {
		t.Fatalf("failure semantics: %v", err)
	}
	b, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	want := "localfilesystem:" + socket + "\n-s\ntwo-phones-b\ninstall\n" + apk + "\n"
	if string(b) != want {
		t.Fatalf("args/env or retry mismatch: got %q want %q", b, want)
	}
}
