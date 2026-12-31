#!/usr/bin/env python3
"""Offline Codex TUI fixture. Print menus and record only the expected PTY input."""

import datetime
import json
import os
from pathlib import Path
import sys
import time
import tty

if not os.isatty(0) or any(arg in sys.argv for arg in ("--version", "--help", "queue")):
    print("codex-cli 0.177.3")
    sys.exit(0)

home = Path.home()
session = "019a0000-0000-7000-8000-00000000c0de"
stamp = datetime.datetime.now(datetime.timezone.utc)
root = Path(os.environ["CODEX_HOME"]) / "sessions" / stamp.strftime("%Y/%m/%d")
root.mkdir(parents=True, exist_ok=True)
# Keep the native transcript open so Argo can resolve it through the real process.
transcript = (root / f"rollout-{stamp:%Y-%m-%dT%H-%M-%S}-{session}.jsonl").open("a")
call = "call_async"
questions = [
    dict(title="现在切换吗？", options=["立即  切换", "继续等待"]),
    dict(title="请选择颜色？", options=["红色", "蓝色"]),
    dict(title="需要补充什么？"),
]


def put(kind, **payload):
    event = dict(type=kind, payload=payload, timestamp=datetime.datetime.now(datetime.timezone.utc).isoformat())
    print(json.dumps(event, ensure_ascii=False), file=transcript, flush=True)


def render(*rows):
    print("\033[2J\033[H" + "\r\n".join(rows), end="", flush=True)


def take(expected):
    data = b""
    while len(data) < len(expected):
        part = os.read(0, len(expected) - len(data))
        if not part:
            sys.exit(1)
        data += part
    if data != expected:
        (home / "unexpected").write_text(f"expected {expected!r}, got {data!r}")
        sys.exit(1)


def reply(index, answer):
    item = json.dumps(["request_user_input_async", call, index])
    payload = [dict(answer=answer, question=questions[index]["title"], questionItemId=item)]
    text = "<send_user_message_question_reply>\n" + json.dumps(payload, ensure_ascii=False) + "\n</send_user_message_question_reply>"
    put("response_item", type="message", role="user", content=[dict(type="input_text", text=text)])


def panel(index, draft=""):
    rows = ["• Queued follow-up inputs"]
    choices = questions[index].get("options")
    if choices:
        rows.append(f"  1 of {len(questions) - index}")
    rows.append(questions[index]["title"])
    if choices:
        rows.extend(["› 1. " + choices[0], "  2. " + choices[1], "  3. Other"])
    else:
        rows.append(draft or "Type your answer")
    rows.extend(["  enter submit", "  ^] skip", "  shift+→ main prompt"])
    if choices:
        rows.append("  shift+← next question")
    render(*rows)


tty.setraw(0)
put("session_meta", id=session, cwd=os.getcwd(), originator="codex-tui")
put("event_msg", type="task_started", turn_id="t1")
put("response_item", type="function_call", name="request_user_input_async", call_id=call,
    arguments=json.dumps(dict(questions=questions), ensure_ascii=False))
put("response_item", type="function_call_output", call_id=call, output='{"accepted":true}')
render("• Queued follow-up inputs", "  ? 3 questions", "    shift+← to answer",
       "─" * 30, "› Ask Codex to do anything", "─" * 30, "  ? for shortcuts")
take(b"\x1b[1;2D")
panel(0)
take(b"2")
reply(0, "继续等待")
panel(1)
while not (home / "replay").exists():
    time.sleep(0.05)
reply(0, "继续等待")
(home / "replayed").touch()
take(b"1")
reply(1, "红色")
panel(2)
take(b"\033[200~" + "保留草稿".encode() + b"\033[201~")
panel(2, "保留草稿")
take(b"\r")
reply(2, "保留草稿")
render("• Received")
(home / "done").touch()
# Stay alive until cleanup as an idle CLI would.
time.sleep(60)
