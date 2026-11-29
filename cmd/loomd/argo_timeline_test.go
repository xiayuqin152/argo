package main

import (
	"bytes"
	"strings"
	"testing"
)

// feat/activity-timeline: argo-cli timeline 的参数校验全部发生在发起
// argoRequest 之前，所以坏参数在没有 daemon 的离线环境里也必须被拒绝，
// 不会发出请求。
func TestArgoTimelineRejectsBadFlagsOffline(t *testing.T) {
	cases := [][]string{
		{"timeline", "--limit", "0"},
		{"timeline", "--limit", "501"},
		{"timeline", "--limit", "x"},
		{"timeline", "--today", "--from", "2026-11-10T00:00:00Z"},
		{"timeline", "--from", "not-a-time"},
		{"timeline", "--to", "also-bad"},
		{"timeline", "positional-arg"},
	}
	for _, args := range cases {
		err := argoTimeline(args[1:], &bytes.Buffer{}, &bytes.Buffer{})
		if err == nil {
			t.Fatalf("%v 应被拒绝，但成功了", args)
		}
	}
}

// 顶层帮助必须列出 timeline 入口，命令面板/技能文档据此发现它。
func TestArgoHelpListsTimeline(t *testing.T) {
	if !strings.Contains(argoHelp, "timeline") {
		t.Fatal("argoHelp 没有列出 timeline 命令")
	}
}

// agent-context 的 schema 表必须带 timeline，Agent 才能机器可读地发现它。
func TestArgoTimelineInCustomSchema(t *testing.T) {
	found := false
	for _, spec := range argoCustomSchema {
		if spec.command == "timeline" {
			found = true
			if !strings.Contains(spec.flags, "limit:n") || !strings.Contains(spec.flags, "today:b") {
				t.Fatalf("timeline schema 缺少分页/时间窗标志：%+v", spec)
			}
		}
	}
	if !found {
		t.Fatal("argoCustomSchema 没有登记 timeline")
	}
}
