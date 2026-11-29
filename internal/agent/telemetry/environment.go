// Package telemetry receives session-scoped OTLP/HTTP JSON logs. Claude Code's
// documented api_request/api_error events contain all the accounting we need:
// https://code.claude.com/docs/en/monitoring-usage#api-request-event
// No metrics or beta traces are needed, and no user configuration is written.
package telemetry

import (
	"path/filepath"
	"strings"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/auth"
)

const sessionMarker = "LOOM_OTEL_RUN"

// Environment returns overrides for this launch only. The per-signal settings
// also override inherited destinations/protocols/credentials, so our token can
// never be merged with a user's headers and sent to their collector.
func (r *Receiver) Environment(m model.Manifest) ([]string, error) {
	dir, err := store.Dir(m.ID)
	if err != nil {
		return nil, err
	}
	token, err := auth.LoadToken(filepath.Join(dir, "otel-token"))
	if err != nil {
		return nil, err
	}
	endpoint := "http://" + r.listener.Addr().String()
	headers := "X-Loom-OTel=" + m.ID + "." + m.LaunchID + "." + token
	env := []string{
		sessionMarker + "=" + m.ID,
		"OTEL_SDK_DISABLED=false",
		"OTEL_EXPORTER_OTLP_PROTOCOL=http/json",
		"OTEL_EXPORTER_OTLP_ENDPOINT=" + endpoint,
		"OTEL_EXPORTER_OTLP_HEADERS=" + headers,
		"OTEL_EXPORTER_OTLP_LOGS_PROTOCOL=http/json",
		"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT=" + endpoint + "/v1/logs",
		"OTEL_EXPORTER_OTLP_LOGS_HEADERS=" + headers,
		"OTEL_EXPORTER_OTLP_COMPRESSION=none",
		"OTEL_EXPORTER_OTLP_LOGS_COMPRESSION=none",
		"OTEL_LOGS_EXPORTER=otlp",
		"OTEL_METRICS_EXPORTER=none",
		"OTEL_TRACES_EXPORTER=none",
		"OTEL_LOG_USER_PROMPTS=0",
		"OTEL_LOG_ASSISTANT_RESPONSES=0",
		"OTEL_LOG_TOOL_DETAILS=0",
		"OTEL_LOG_RAW_API_BODIES=",
		"CLAUDE_CODE_ENHANCED_TELEMETRY_BETA=0",
		"ENABLE_ENHANCED_TELEMETRY_BETA=0",
		"BETA_TRACING_ENDPOINT=",
	}
	if m.Profile.Engine == "claude" {
		env = append(env, "CLAUDE_CODE_ENABLE_TELEMETRY=1")
	}
	return env, nil
}

// ChildEnvironment prevents an unrelated terminal/task from exporting into its
// launching Loom run. User OTel settings outside a Loom-managed session survive.
func ChildEnvironment(env []string) []string {
	managed := false
	for _, entry := range env {
		if strings.HasPrefix(entry, sessionMarker+"=") && entry != sessionMarker+"=" {
			managed = true
			break
		}
	}
	if !managed {
		return env
	}
	clean := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case sessionMarker, "CLAUDE_CODE_ENABLE_TELEMETRY", "CLAUDE_CODE_ENHANCED_TELEMETRY_BETA", "ENABLE_ENHANCED_TELEMETRY_BETA", "BETA_TRACING_ENDPOINT":
		default:
			if !strings.HasPrefix(key, "OTEL_") {
				clean = append(clean, entry)
			}
		}
	}
	return clean
}
