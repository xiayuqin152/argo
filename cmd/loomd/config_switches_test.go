package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/uimcp"
)

// 「导出配置…」 carries every Agent switch loomd owns (FT28-01), each written
// through its owner: the UI tools switch (FT169-01) lands where uimcp reads it.
func TestConfigSwitchesCarryEveryAgentSwitch(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var ids []string
	byID := map[string]int{}
	sw := (&features{}).configSwitches()
	for i, s := range sw {
		ids = append(ids, s.ID)
		byID[s.ID] = i
	}
	want := []string{"checkpointAuto", "browserAgentTools", "phoneAgentTools", "uiAgentTools", "autoManageCLI"}
	if !slices.Equal(ids, want) {
		t.Fatalf("switches %v, want %v", ids, want)
	}
	ui := sw[byID["uiAgentTools"]]
	if err := ui.Set(false); err != nil {
		t.Fatal(err)
	}
	if on, err := uimcp.AgentTools(); err != nil || on {
		t.Fatalf("uimcp reads %v, %v after Set(false)", on, err)
	}
	if on, err := ui.Get(); err != nil || on {
		t.Fatalf("Get = %v, %v", on, err)
	}
	if _, err := os.Stat(ui.File); err != nil || filepath.Base(ui.File) != "settings.json" {
		t.Fatalf("backup file %q: %v", ui.File, err)
	}
	am := sw[byID["autoManageCLI"]]
	if on, err := am.Get(); err != nil || !on {
		t.Fatalf("autoManageCLI default Get = %v, %v, want true", on, err)
	}
	if err := am.Set(false); err != nil {
		t.Fatal(err)
	}
	if on, err := providers.AutoManageEnabled(); err != nil || on {
		t.Fatalf("providers.AutoManageEnabled = %v, %v after Set(false)", on, err)
	}
}
