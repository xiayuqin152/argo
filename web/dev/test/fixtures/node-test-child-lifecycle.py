"""Real --test workers, private subreaper, socket readiness and bounded pidfd Wait.

The legacy negative control is deliberately rescued; fixed cases must need no
supervisor signal. Run only inside the repository's private C1 PID namespace.
"""
import ctypes
import json
import os
from pathlib import Path
import select
import signal
import socket
import subprocess
import sys
import tempfile
import time

assert os.getuid() != 0 and b'namespace-wait.py' in Path('/proc/1/cmdline').read_bytes(), 'C1 PID namespace required'
assert ctypes.CDLL(None, use_errno=True).prctl(36, 1, 0, 0, 0) == 0
helper = Path(sys.argv[1]).resolve(strict=True).as_uri()
wake_read, wake_write = os.pipe2(os.O_NONBLOCK | os.O_CLOEXEC)
signal.set_wakeup_fd(wake_write)
signal.signal(signal.SIGCHLD, lambda *_: None)


def identity(pid):
    root = Path('/proc') / str(pid)
    try:
        fields = (root / 'stat').read_text().rsplit(')', 1)[1].split()
        return dict(pid=pid, ppid=int(fields[1]), state=fields[0], start=fields[19], uid=root.stat().st_uid,
                    cmd=(root / 'cmdline').read_bytes().replace(b'\0', b' ').decode(),
                    cwd=os.readlink(root / 'cwd') if fields[0] != 'Z' else '', cgroup=(root / 'cgroup').read_text())
    except (FileNotFoundError, ProcessLookupError):
        return None


def descendants():
    found, pending = {}, [os.getpid()]
    while pending:
        parent = pending.pop()
        try:
            children = (Path('/proc') / str(parent) / 'task' / str(parent) / 'children').read_text().split()
        except FileNotFoundError:
            continue
        for pid in map(int, children):
            row = identity(pid)
            if row and pid not in found:
                found[pid] = row
                pending.append(pid)
    return list(found.values())


def send(row, sig, record, purpose):
    try:
        fd = os.pidfd_open(row['pid'])
    except ProcessLookupError:
        return
    try:
        current = identity(row['pid'])
        if current and current['start'] == row['start'] and current['uid'] == row['uid'] == os.getuid() and current['state'] != 'Z':
            signal.pidfd_send_signal(fd, sig)
            record.append(dict(pid=row['pid'], start=row['start'], signal=int(sig), purpose=purpose))
    finally:
        os.close(fd)


def await_tree(seconds, waited):
    deadline = time.monotonic() + seconds
    while descendants():
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            return descendants()
        fds = []
        try:
            for row in descendants():
                try:
                    # Adopted direct children are ours to Wait, including zombies.
                    pid, status = os.waitpid(row['pid'], os.WNOHANG)
                    if pid:
                        waited.append(dict(pid=pid, status=status))
                        continue
                except ChildProcessError:
                    pass
                try:
                    fd = os.pidfd_open(row['pid'])
                except ProcessLookupError:
                    continue
                if row['state'] != 'Z':
                    fds.append(fd)
                else:
                    os.close(fd)  # its still-live parent owns this Wait
            ready, _, _ = select.select([wake_read, *fds], [], [], max(0, deadline - time.monotonic()))
            if wake_read in ready:
                os.read(wake_read, 65536)
        finally:
            for fd in fds:
                os.close(fd)
    return []


rows = []
with tempfile.TemporaryDirectory(prefix='node-child-lifecycle-') as temporary:
    root = Path(temporary)
    driver, legacy, leaf = [root / name for name in ['driver.mjs', 'legacy.mjs', 'leaf.mjs']]
    driver.write_text('import {runNodeTests} from ' + json.dumps(helper) + ';\n'
        'await runNodeTests(["--test", "--test-concurrency=1", process.argv[2]], '
        '{timeout:Number(process.argv[3]),expectedNames:["real hanging leaf"]});\n')
    legacy.write_text('import {spawnSync} from "node:child_process";\n'
        'const {NODE_TEST_CONTEXT,...env}=process.env;\n'
        'const child=spawnSync(process.execPath,["--test","--test-concurrency=1",process.argv[2]],'
        '{env,timeout:Number(process.argv[3]),encoding:"utf8"});\n'
        'if(child.error)throw child.error;process.exitCode=child.status??1;\n')
    leaf.write_text('import test from "node:test";import net from "node:net";import fs from "node:fs";\n'
        'test("real hanging leaf",async()=>{\n'
        ' if(process.env.PROBE_STUBBORN)process.on("SIGTERM",()=>fs.appendFileSync(process.env.PROBE_TERM,"TERM\\n"));\n'
        ' const socket=net.connect(process.env.PROBE_SOCKET);\n'
        ' await new Promise((resolve,reject)=>{socket.once("connect",resolve);socket.once("error",reject)});\n'
        ' socket.end(JSON.stringify({worker:process.pid,runner:process.ppid})+"\\n");\n'
        ' setInterval(()=>{},60000);await new Promise(()=>{});\n'
        '});\n')
    for case in ['legacy-parent-TERM', 'owned-parent-TERM', 'owned-parent-KILL',
                 'owned-timeout', 'owned-timeout-stubborn', 'owned-parent-TERM-stubborn']:
        row = dict(case=case, injection=[], rescue=[], waited=[])
        endpoint, term = root / 'ready.sock', root / 'term.log'
        endpoint.unlink(missing_ok=True)
        term.unlink(missing_ok=True)
        proc = None
        with socket.socket(socket.AF_UNIX) as server, (root / 'output.log').open('w+') as output:
            server.bind(str(endpoint)); server.listen(1); server.settimeout(8)
            try:
                # Parallel test files create and remove their own owner directories.
                # Only this fixture's children belong in the cleanup assertion.
                env = dict(os.environ, TMPDIR=str(root), NODE_TEST_CONTEXT='child-v8',
                           PROBE_SOCKET=str(endpoint), PROBE_TERM=str(term))
                if 'stubborn' in case:
                    env['PROBE_STUBBORN'] = '1'
                proc = subprocess.Popen(['/usr/bin/node', str(legacy if case.startswith('legacy') else driver),
                                         str(leaf), '1500' if 'timeout' in case else '15000'],
                                        env=env, stdout=output, stderr=subprocess.STDOUT)
                row['host'] = identity(proc.pid)
                conn, _ = server.accept()
                with conn:
                    conn.settimeout(3)
                    with conn.makefile('r') as reader:
                        ready = json.loads(reader.readline())
                row['ready'] = {name: identity(pid) for name, pid in ready.items()}
                assert all(row['ready'].values()), row
                if 'parent' in case:
                    send(row['host'], signal.SIGKILL if 'KILL' in case else signal.SIGTERM, row['injection'], 'host exit')
                row['exit'] = proc.wait(timeout=10)
                if case.startswith('legacy'):
                    row['live_after_host_wait'] = [r for r in descendants() if r['state'] != 'Z']
                    assert len(row['live_after_host_wait']) >= 2, row
                    for owned in descendants():
                        send(owned, signal.SIGTERM, row['rescue'], 'expected legacy rescue')
                    assert not await_tree(3, row['waited']), row
                else:
                    assert not await_tree(8, row['waited']), row
                    assert not row['rescue'], row
                    if 'timeout' in case:
                        assert row['exit'] == 1, row
                        output.seek(0)
                        assert 'ETIMEDOUT' in output.read(), row
                    else:
                        assert row['exit'] == (-signal.SIGKILL if 'KILL' in case else -signal.SIGTERM), row
                    if 'stubborn' in case:
                        row['worker_term_notifications'] = term.read_text().splitlines()
                        assert row['worker_term_notifications'] and all(value == 'TERM' for value in row['worker_term_notifications']), row
                        assert any(w['pid'] == ready['worker'] and os.WIFSIGNALED(w['status'])
                                   and os.WTERMSIG(w['status']) == signal.SIGKILL for w in row['waited']), row
            finally:
                for owned in descendants():
                    send(owned, signal.SIGTERM, row['rescue'], 'unexpected supervisor rescue')
                if proc and proc.poll() is None:
                    try:
                        proc.wait(timeout=2)
                    except subprocess.TimeoutExpired:
                        send(row['host'], signal.SIGKILL, row['rescue'], 'supervisor escalation')
                        proc.wait(timeout=2)
                remaining = await_tree(3, row['waited'])
                for owned in remaining:
                    send(owned, signal.SIGKILL, row['rescue'], 'supervisor escalation')
                row['residuals'] = await_tree(3, row['waited'])
                row['direct_wait'] = proc.returncode if proc else None
                output.seek(0); row['output'] = output.read()
                print(json.dumps(row), flush=True)
                rows.append(row)
            assert not row['residuals'], row
            assert case.startswith('legacy') or not row['rescue'], row
            assert not list(root.glob('node-test-child-owner-*'))
os.close(wake_read)
signal.set_wakeup_fd(-1)
os.close(wake_write)
print('real-worker lifecycle controls passed: legacy leak confirmed, fixed cases require no rescue')
