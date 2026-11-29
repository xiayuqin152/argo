#!/usr/bin/python3
"""Native helper integration controls in the existing private C1 namespace.

Only synthetic compilers/binaries run. Socket readiness, pidfds and the same
subreaper/Wait pattern as node-test-child-lifecycle.py keep failure cleanup bounded.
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


def identity(pid):
    try:
        root = Path('/proc') / str(pid)
        fields = (root / 'stat').read_text().rsplit(')', 1)[1].split()
        return dict(pid=pid, start=fields[19], uid=root.stat().st_uid,
                    ppid=int(fields[1]), state=fields[0])
    except (FileNotFoundError, ProcessLookupError):
        return None


def native_actor(root, phase):
    parent, child = socket.socketpair()
    pid = os.fork()
    if pid == 0:
        parent.close()
        for fd in (0, 1, 2):
            os.close(fd)

        def term(*_):
            with open(os.environ['NATIVE_EVENTS'], 'a') as output:
                output.write(json.dumps(dict(pid=os.getpid(), phase=phase, root_exists=root.is_dir())) + '\n')
            if os.environ['NATIVE_CASE'] != 'parent-KILL':
                os._exit(0)

        signal.signal(signal.SIGTERM, term)
        child.sendall(b'ready'); child.close()
        select.select([], [], [], 20 if os.environ['NATIVE_CASE'] == 'compile-timeout' else 4)
        os._exit(99)  # a natural lifetime expiry is never accepted as cleanup
    child.close(); parent.settimeout(2)
    assert parent.recv(5) == b'ready'
    parent.close()
    with socket.socket(socket.AF_UNIX) as endpoint:
        endpoint.connect(os.environ['NATIVE_SOCKET'])
        endpoint.sendall(json.dumps(dict(actor=identity(pid), root=str(root), phase=phase)).encode() + b'\n')


if __name__ == 'native_binary':
    root = Path(os.environ['NATIVE_BUILD_DIR'])
    native_actor(root, 'binary')
    if os.environ['NATIVE_CASE'] == 'binary-fail':
        print('injected native binary failure (exit 9)', file=sys.stderr, flush=True)
        os._exit(9)
    if os.environ['NATIVE_CASE'] == 'binary-timeout':
        select.select([], [], [], 20)
    for name in ['pre-cancelled', 'cancelled', 'removed', 'replaced', 'revoked', 'expired', 'completed', 'not-crashed']:
        print(json.dumps(dict(case=name, ok=True)), flush=True)
    os._exit(0)

if Path(sys.argv[0]).name == 'fake-swiftc':
    binary = Path(sys.argv[sys.argv.index('-o') + 1])
    mode = os.environ['NATIVE_CASE']
    if mode in ['compile-fail', 'compile-timeout', 'parent-TERM', 'parent-KILL']:
        native_actor(binary.parent, 'compiler')
        if mode == 'compile-fail':
            print('injected native compiler failure (exit 7)', file=sys.stderr, flush=True)
            os._exit(7)
        select.select([], [], [], 20)
        os._exit(99)
    binary.write_text('#!/usr/bin/python3\nimport os, runpy\n'
                      'os.environ["NATIVE_BUILD_DIR"] = ' + repr(str(binary.parent)) + '\n'
                      'runpy.run_path(' + repr(str(Path(__file__).resolve())) + ', run_name="native_binary")\n')
    binary.chmod(0o700)
    os._exit(0)

assert os.getuid() != 0 and b'namespace-wait.py' in Path('/proc/1/cmdline').read_bytes(), 'C1 PID namespace required'
assert ctypes.CDLL(None, use_errno=True).prctl(36, 1, 0, 0, 0) == 0
target = Path(sys.argv[1]).resolve(strict=True)
owner = target.parent.parent / 'test-resources.mjs'
wake_read, wake_write = os.pipe2(os.O_NONBLOCK | os.O_CLOEXEC)
signal.set_wakeup_fd(wake_write)
signal.signal(signal.SIGCHLD, lambda *_: None)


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
                found[pid] = row; pending.append(pid)
    return list(found.values())


def send(row, sig, record):
    try:
        fd = os.pidfd_open(row['pid'])
    except ProcessLookupError:
        return
    try:
        current = identity(row['pid'])
        if current and current['start'] == row['start'] and current['uid'] == row['uid'] == os.getuid() and current['state'] != 'Z':
            signal.pidfd_send_signal(fd, sig)
            record.append(dict(pid=row['pid'], start=row['start'], signal=int(sig)))
    finally:
        os.close(fd)


def await_tree(seconds, waited):
    deadline = time.monotonic() + seconds
    while descendants():
        fds = []
        try:
            for row in descendants():
                try:
                    pid, status = os.waitpid(row['pid'], os.WNOHANG)
                    if pid:
                        waited.append(dict(pid=pid, status=status)); continue
                except ChildProcessError:
                    pass
                try:
                    fd = os.pidfd_open(row['pid'])
                except ProcessLookupError:
                    continue
                if row['state'] != 'Z':
                    fds.append(fd)
                else:
                    os.close(fd)
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                return descendants()
            ready, _, _ = select.select([wake_read, *fds], [], [], remaining)
            if wake_read in ready:
                os.read(wake_read, 65536)
        finally:
            for fd in fds:
                os.close(fd)
    return []


with tempfile.TemporaryDirectory(prefix='native-helper-lifecycle-') as temporary:
    root = Path(temporary)
    fake = root / 'fake-swiftc'
    fake.symlink_to(Path(__file__).resolve())
    for case in sys.argv[2:] or ['success', 'compile-fail', 'binary-fail', 'compile-timeout', 'binary-timeout', 'parent-TERM', 'parent-KILL']:
        row = dict(case=case, injection=[], rescue=[], waited=[])
        endpoint, events = root / 'ready.sock', root / 'events.jsonl'
        endpoint.unlink(missing_ok=True); events.unlink(missing_ok=True)
        proc = None
        owners_before = set(Path(tempfile.gettempdir()).glob('*test*owner-*'))
        with socket.socket(socket.AF_UNIX) as server, (root / 'output.log').open('w+') as output:
            server.bind(str(endpoint)); server.listen(1); server.settimeout(8)
            try:
                # Match runNodeTests: a new owner must not inherit a suite's
                # marker/registry and collect a sibling's processes or HOME.
                env = {key: value for key, value in os.environ.items()
                       if key != 'NODE_TEST_CONTEXT' and not key.startswith('ARGO_E2E_')}
                env.update(LOOM_TEST_SWIFTC=str(fake), NATIVE_CASE=case,
                           NATIVE_SOCKET=str(endpoint), NATIVE_EVENTS=str(events))
                # Own the outer Node controller too. Killing node --test alone
                # need not kill its file worker, which still owns the inner
                # helper's lifeline. This is the existing C1 runner boundary.
                runtime = root / case
                runtime.mkdir(mode=0o700)
                for key, name in {'HOME': 'home', 'XDG_STATE_HOME': 'state', 'XDG_CONFIG_HOME': 'config',
                                  'XDG_CACHE_HOME': 'cache', 'XDG_DATA_HOME': 'data', 'XDG_RUNTIME_DIR': 'run'}.items():
                    private = runtime / name
                    private.mkdir(mode=0o700)
                    env[key] = str(private)
                proc = subprocess.Popen(['/usr/bin/node', str(owner), '--run-child', '45',
                                         '/usr/bin/node', '--test', '--test-concurrency=1',
                                         '--test-name-pattern=^browser crash recovery stops', str(target)],
                                        env=env, stdin=subprocess.PIPE, stdout=output, stderr=subprocess.STDOUT)
                conn, _ = server.accept()
                with conn, conn.makefile('r') as reader:
                    row['ready'] = json.loads(reader.readline())
                if case.startswith('parent-'):
                    hosts = [item for item in descendants() if item['ppid'] == proc.pid
                             and '--test' in (Path('/proc') / str(item['pid']) / 'cmdline').read_bytes().decode().split('\0')]
                    assert len(hosts) == 1, hosts
                    host = hosts[0]
                    send(host, signal.SIGKILL if case.endswith('KILL') else signal.SIGTERM, row['injection'])
                    assert row['injection'], row
                row['exit'] = proc.wait(timeout=23)
                assert not await_tree(8, row['waited']), row
                output.seek(0); text = output.read()
                print('control ' + case + ': raw exit=' + str(row['exit']) + '\n' + text, flush=True)
                if case == 'success':
                    assert row['exit'] == 0, row
                elif case == 'parent-KILL':
                    result = [line for line in text.splitlines() if line.startswith('# child-runner-result ')][-1]
                    row['controller_exit'] = json.loads(result.removeprefix('# child-runner-result '))['exit']
                    assert row['exit'] == 1 and row['controller_exit'] == dict(code=None, signal='SIGKILL'), row
                elif case == 'parent-TERM':
                    # node --test forwards TERM to its worker and reports the
                    # unsuccessful run as exit 1, rather than dying by TERM.
                    assert row['exit'] == 1, row
                    assert any(os.WIFSIGNALED(item['status']) and os.WTERMSIG(item['status']) == signal.SIGTERM
                               for item in row['waited']), row
                else:
                    assert row['exit'] == 1, row
                    assert ('ETIMEDOUT' if case.endswith('timeout') else 'exit 7' if case == 'compile-fail' else 'exit 9') in text, row
                row['term_observations'] = [json.loads(line) for line in events.read_text().splitlines()]
                assert row['term_observations'] and all(event['root_exists'] for event in row['term_observations']), row
                assert not Path(row['ready']['root']).exists(), row
                actor_wait = [item for item in row['waited'] if item['pid'] == row['ready']['actor']['pid']]
                assert len(actor_wait) == 1, row
                expected = signal.SIGKILL if case == 'parent-KILL' else 0
                assert actor_wait[0]['status'] == expected, row
                assert set(Path(tempfile.gettempdir()).glob('*test*owner-*')) == owners_before, row
            finally:
                if proc and proc.stdin:
                    proc.stdin.close()
                for owned in descendants():
                    send(owned, signal.SIGKILL, row['rescue'])
                if proc and proc.poll() is None:
                    proc.wait(timeout=3)
                row['residuals'] = await_tree(5, row['waited'])
                print(json.dumps(row), flush=True)
                assert not row['rescue'] and not row['residuals'], row
signal.set_wakeup_fd(-1)
os.close(wake_read); os.close(wake_write)
print('native helper lifecycle controls passed')
