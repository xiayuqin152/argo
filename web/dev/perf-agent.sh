#!/bin/sh
# A Claude stand-in for web/dev/perf-probe.mjs: hook events and transcript
# records like the real CLI (soak.mjs agentScript), while perf-tui.py redraws
# the terminal at TUI rates. No model, no network.
#   PERF_LOOMD=<loomd binary>  PERF_TUI=<perf-tui.py>
if [ "$1" = --version ]; then echo 'perf fixture (Claude Code)'; exit 0; fi
if [ "$1" = agents ]; then printf '[]\n'; exit 0; fi
sid=""
while [ $# -gt 0 ]; do case "$1" in --session-id) sid="$2"; shift;; esac; shift; done
P="$HOME/.claude/projects/$(printf %s "$PWD" | sed 's/[^A-Za-z0-9]/-/g')"
mkdir -p "$P"
T="$P/$sid.jsonl"
seq=0
now() { date -u +%Y-%m-%dT%H:%M:%S.000Z; }
hook() { printf '{"hook_event_name":"%s","session_id":"%s","transcript_path":"%s","cwd":"%s"%s}' "$1" "$sid" "$T" "$PWD" "$2" | "$PERF_LOOMD" hook; }
rec() { seq=$((seq+1)); printf '{"type":"%s","sessionId":"%s","cwd":"%s","timestamp":"%s","uuid":"%s-%s","message":%s}\n' "$1" "$sid" "$PWD" "$(now)" "$sid" "$seq" "$2" >> "$T"; }
hook SessionStart ',"source":"startup"'
# PERF_QUIET=1: an Agent that is waiting for the user (no redraws, no events)
if [ -n "${PERF_QUIET:-}" ]; then printf 'idle agent waiting for input\n'; exec sleep 100000; fi
python3 "$PERF_TUI" &
i=0
while :; do
  i=$((i+1))
  rec user '{"role":"user","content":"turn '$i' please run the checks"}'
  hook UserPromptSubmit ',"prompt":"turn '$i'"'
  hook PreToolUse ',"tool_name":"Bash","tool_use_id":"tu'$i'","tool_input":{"command":"echo '$i'"}'
  rec assistant '{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"tu'$i'","name":"Bash","input":{"command":"echo '$i'"}}]}'
  sleep 0.5
  hook PostToolUse ',"tool_name":"Bash","tool_use_id":"tu'$i'","tool_response":{"stdout":"'$i'"}'
  rec assistant '{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"turn '$i' done"}]}'
  hook Stop ''
  sleep 0.5
done
