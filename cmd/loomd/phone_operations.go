package main

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"loom/internal/adbtools"
	"loom/internal/channel"
	"loom/internal/control"
)

func phoneOperation(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("argo phone "+args[0], flag.ContinueOnError)
	serial := f.String("s", os.Getenv("ANDROID_SERIAL"), "device serial")
	platform := f.String("platform", "android", "android or ios (screenshot)")
	out := f.String("o", "", "PNG output path")
	timeout := f.Duration("timeout", 10*time.Minute, "operation timeout")
	var pos []string
	var err error
	if args[0] == "logcat" {
		err = parseCommand(f, args[1:])
		pos = f.Args()
	} else {
		pos, err = parseInterspersed(f, args[1:])
	}
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return macUsageErr(err.Error())
	}
	if *timeout <= 0 {
		return macUsageErr("timeout 必须大于 0")
	}
	socket, err := adbSocket()
	if err != nil {
		return err
	}
	switch args[0] {
	case "install":
		if len(pos) != 1 || *out != "" {
			return macUsageErr("用法：argo phone install [-s SERIAL] [--timeout 10m] APK")
		}
		if _, err := channel.ServerVersion(ctx, socket); err != nil {
			return &control.Error{Msg: "手机通道不可用：" + err.Error(), Code: 3}
		}
		adb := adbtools.Find()
		if adb == "" {
			return macUsageErr("远程没有 adb：先 argo adb install")
		}
		path, err := filepath.Abs(pos[0])
		if err != nil {
			return err
		}
		st, err := os.Stat(path)
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() {
			return macUsageErr("APK 必须是普通文件")
		}
		ctx, cancel := context.WithTimeout(ctx, *timeout)
		defer cancel()
		argv := []string{}
		if *serial != "" {
			argv = append(argv, "-s", *serial)
		}
		argv = append(argv, "install", path)
		cmd := exec.CommandContext(ctx, adb, argv...)
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "ADB_SERVER_SOCKET=") {
				cmd.Env = append(cmd.Env, kv)
			}
		}
		cmd.Env = append(cmd.Env, "ADB_SERVER_SOCKET=localfilesystem:"+socket)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			probe, cancel := context.WithTimeout(context.Background(), time.Second)
			_, networkError := channel.ServerVersion(probe, socket)
			cancel()
			if networkError != nil {
				return &control.Error{Msg: "安装连接已断开，安装结果待检查；未自动重试，请重连后检查安装状态再重试", Code: 3}
			}
			return fmt.Errorf("安装未完成：%w；未自动重试，请重连后检查安装状态再重试", err)
		}
		return nil
	case "screenshot":
		if len(pos) != 0 {
			return macUsageErr("用法：argo phone screenshot [-s SERIAL] [-o FILE]")
		}
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		var result struct {
			Image string `json:"image"`
		}
		if err := control.Call(ctx, "phone.action", map[string]any{"op": "screenshot", "platform": *platform, "serial": *serial, "original": true}, &result); err != nil {
			return err
		}
		data, err := base64.StdEncoding.DecodeString(result.Image)
		if err != nil || len(data) == 0 {
			return fmt.Errorf("手机截图返回数据无效")
		}
		path := *out
		if path == "" {
			path = fmt.Sprintf("phone-%s.png", time.Now().Format("20060102-150405"))
		}
		path, err = filepath.Abs(path)
		if err != nil {
			return err
		}
		tmp, err := os.CreateTemp(filepath.Dir(path), ".argo-screenshot-*.png")
		if err != nil {
			return err
		}
		defer os.Remove(tmp.Name())
		defer tmp.Close()
		if _, err = tmp.Write(data); err != nil {
			return err
		}
		if err = tmp.Close(); err != nil {
			return err
		}
		if err = os.Rename(tmp.Name(), path); err != nil {
			return err
		}
		fmt.Println(path)
		return nil
	case "logcat":
		if *out != "" {
			return macUsageErr("logcat 不接受 -o；请使用重定向")
		}
		// Quote for the device shell; arguments never enter a Mac or dev-host shell.
		service := "shell:logcat"
		for _, a := range pos {
			service += " '" + strings.ReplaceAll(a, "'", "'\\''") + "'"
		}
		c, err := channel.DeviceStream(ctx, socket, *serial, service)
		if err != nil {
			return err
		}
		defer c.Close()
		_, err = io.Copy(os.Stdout, c)
		if ctx.Err() != nil {
			return fmt.Errorf("logcat 已取消：%w", ctx.Err())
		}
		if err != nil {
			return fmt.Errorf("logcat 连接中断（未自动重试）：%w", err)
		}
		return &control.Error{Msg: "logcat 流已结束；如需继续，请检查设备和 Mac 连接后重试", Code: 3}
	}
	return macUsageErr("未知手机操作")
}
