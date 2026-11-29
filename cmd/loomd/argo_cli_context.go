package main

type argoContextDimension struct {
	State  string `json:"state"`
	Detail string `json:"detail"`
}

type argoContextExplanation struct {
	Source     string                          `json:"source"`
	Summary    string                          `json:"summary"`
	Dimensions map[string]argoContextDimension `json:"dimensions"`
	Examples   []string                        `json:"examples"`
}

// explainArgoContext only describes the daemon's response. In particular, a
// task identity or an external object's nested workspace is not a substitute
// for the top-level workspace returned by cli.context.
func explainArgoContext(current map[string]any) argoContextExplanation {
	dimensions := map[string]argoContextDimension{}
	for _, field := range []struct{ name, detail string }{
		{"run", "已识别托管 Agent run。"},
		{"terminal", "已识别 Argo 终端。"},
		{"task", "已识别后台 task；工作区以 daemon 返回的 workspace 绑定为准。"},
		{"workspace", "daemon 已返回 workspace 绑定。"},
	} {
		d := argoContextDimension{State: "missing", Detail: "该响应没有 " + field.name + " 绑定。"}
		switch value := current[field.name].(type) {
		case nil:
		case string:
			if value != "" {
				d = argoContextDimension{State: "present", Detail: field.detail}
			}
		default:
			d = argoContextDimension{State: "unknown", Detail: field.name + " 字段格式未知；保留响应原值。"}
		}
		dimensions[field.name] = d
	}
	external := argoContextDimension{State: "missing", Detail: "该响应没有 external 会话绑定。"}
	switch value := current["external"].(type) {
	case nil:
	case map[string]any:
		// hostedCaller identifies a native session with Engine and Session.
		engine, _ := value["engine"].(string)
		session, _ := value["session"].(string)
		if engine != "" && session != "" {
			external = argoContextDimension{State: "present", Detail: "daemon 已识别外部原生会话并返回 external。"}
		} else {
			external = argoContextDimension{State: "unknown", Detail: "external 缺少非空字符串 engine/session 标识；保留响应原值。"}
		}
	default:
		external = argoContextDimension{State: "unknown", Detail: "external 字段格式未知；保留响应原值。"}
	}
	dimensions["external"] = external
	summary := "当前响应已返回 workspace 绑定。"
	if dimensions["workspace"].State == "missing" {
		summary = "该响应没有 workspace 绑定，缺失原因未知。"
		if dimensions["task"].State == "present" {
			summary = "task 已识别；" + summary
		}
		if dimensions["task"].State == "present" {
			summary += "后台任务执行命令请用原生 shell 工具，验收复用 task 的 --check；不要按同目录猜工作区或新建终端重试。"
			summary += "如需查询工作区元数据，可运行 argo-cli workspace list，明确选择后传 --workspace ID。"
		} else {
			summary += "先运行 argo-cli workspace list，再向需要工作区的命令传 --workspace ID。"
		}
	} else if dimensions["workspace"].State == "unknown" {
		summary = "workspace 字段格式未知；请核对响应原值，或显式选择工作区。"
	}
	return argoContextExplanation{
		Source:     "本次 daemon cli.context 响应；未返回的绑定及其缺失原因不作推断。",
		Summary:    summary,
		Dimensions: dimensions,
		Examples:   []string{"argo-cli workspace list", "argo-cli session sources --workspace ID"},
	}
}
