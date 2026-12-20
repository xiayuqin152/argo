package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"loom/internal/control"
	"loom/internal/gateway"
	"loom/internal/tailtransport"
)

func (f *features) startTailcat(g *gateway.Gateway) error {
	dir, err := gateway.Dir()
	if err != nil {
		return err
	}
	addr := g.Addr().(*net.TCPAddr)
	f.tailcat = tailtransport.New(dir, addr)
	f.tailcat.Register(f.control)
	f.control.Handle("gateway.tailcat.info", func(ctx context.Context, r control.Request) (any, error) {
		return tailtransport.Code{Host: "127.0.0.1", Port: addr.Port, Fingerprint: g.Fingerprint()}, nil
	})
	go f.tailcat.StartSaved()
	return nil
}
func tailcatCall(ctx context.Context, call controlCall, action string, out any) error {
	return call(ctx, "gateway.tailcat", map[string]string{"action": action}, out)
}
func tailcatCode(ctx context.Context, call controlCall, info gateway.PairInfo) (string, error) {
	var a struct {
		Address string `json:"address"`
	}
	if err := tailcatCall(ctx, call, "address", &a); err != nil {
		return "", err
	}
	c := tailtransport.Code{Address: a.Address, Host: info.Host, Port: info.Port, Fingerprint: info.Fingerprint, Pair: info.Code}
	return c.Encode(), nil
}

const tailcatUsage = "argo tailcat enable|disable|status|code"

func tailcatCommand(args []string) error {
	if serviceHelpRequested(args, "enable", "disable", "status", "code") {
		return printServiceHelp(os.Stdout, tailcatUsage, "Manage the Tailcat relay. The code action enables the relay and prints a connection code for an existing remote.")
	}
	if len(args) != 1 || (args[0] != "enable" && args[0] != "disable" && args[0] != "status" && args[0] != "code") {
		return usageError(errors.New("usage: " + tailcatUsage))
	}
	action := args[0]
	if action != "status" {
		if err := requireOperatorCLI("argo tailcat "+action, false, "管理本地 Tailcat 中继或导出连接私钥凭据属于高权限安全操作，仅允许用户交互终端直接执行"); err != nil {
			return err
		}
	}
	if action == "enable" || action == "code" {
		if err := ensureServe(); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	defer cancel()
	if action == "code" {
		var info tailtransport.Code
		if err := control.Call(ctx, "gateway.tailcat.info", nil, &info); err != nil {
			return err
		}
		if err := tailcatCall(ctx, control.Call, "enable", nil); err != nil {
			return err
		}
		c, err := tailcatCode(ctx, control.Call, gateway.PairInfo{Host: info.Host, Port: info.Port, Fingerprint: info.Fingerprint})
		if err != nil {
			return err
		}
		fmt.Printf("Tailcat 连接码（含私钥凭据；仅粘贴到已有远程的「编辑 → 连接方式」，请勿转发）：\n%s\n", c)
		return nil
	}
	var s tailtransport.Status
	if err := tailcatCall(ctx, control.Call, action, &s); err != nil {
		return err
	}
	fmt.Printf("Tailcat enabled=%t running=%t\n", s.Enabled, s.Running)
	if s.Error != "" {
		fmt.Println(s.Error)
	}
	return nil
}
