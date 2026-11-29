#!/usr/bin/python3
"""Own only the Darwin native-recovery fixture; Linux uses test-resources.

kqueue observes exit without reaping the runner. Keeping that direct child
unreaped pins its private PGID until compiler/binary descendants have exited.
The stdin lifeline also closes when the calling Node worker is SIGKILLed.
"""
import ctypes
from contextlib import closing
import errno
import json
import os
from pathlib import Path
import select
import shutil
import signal
import subprocess
import sys
import tempfile
import time

assert sys.platform == 'darwin', 'Darwin native fixture owner required'
libproc = ctypes.CDLL('/usr/lib/libproc.dylib', use_errno=True)
libproc.proc_listpgrppids.argtypes = [ctypes.c_uint32, ctypes.c_void_p, ctypes.c_int]


def members(pgid):
    pids = (ctypes.c_int * 1024)()
    count = libproc.proc_listpgrppids(pgid, pids, ctypes.sizeof(pids))
    if count < 0:
        raise OSError(ctypes.get_errno(), 'cannot read native fixture group')
    if count >= len(pids):
        raise RuntimeError('native fixture group exceeded its bounded capacity')
    return set(pids[:count]) - {0}


def signal_group(child, number):
    # No poll()/wait() before this call: the unreaped leader reserves its PID.
    assert child.returncode is None
    try:
        os.killpg(child.pid, number)
    except ProcessLookupError:
        pass
    except PermissionError:
        # Darwin returns EPERM for a group containing only zombies. Confirm
        # kernel exit events for every remaining member; live-process EPERM
        # remains an error. The leader is still unreaped throughout.
        with closing(select.kqueue()) as queue:
            for pid in members(child.pid):
                try:
                    events = queue.control([select.kevent(pid, filter=select.KQ_FILTER_PROC,
                        flags=select.KQ_EV_ADD | select.KQ_EV_ONESHOT, fflags=select.KQ_NOTE_EXIT)], 1, 0)
                except ProcessLookupError:
                    continue
                if not any(event.ident == pid and event.filter == select.KQ_FILTER_PROC
                           and (event.data == errno.ESRCH if event.flags & select.KQ_EV_ERROR
                                else event.fflags & select.KQ_NOTE_EXIT) for event in events):
                    raise


def stop(child):
    signal_group(child, signal.SIGTERM)
    select.select([], [], [], 0.3)
    signal_group(child, signal.SIGKILL)
    deadline = time.monotonic() + 5
    while members(child.pid) - {child.pid}:
        if time.monotonic() >= deadline:
            raise TimeoutError('native fixture descendants did not exit; directory retained')
        select.select([], [], [], 0.1)
        signal_group(child, signal.SIGKILL)
    return child.wait(timeout=1)


pending_signals = []


def cancelled(number, _):
    # Never raise across mkdtemp/Popen/child registration or cleanup.
    pending_signals.append(number)


for number in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP):
    signal.signal(number, cancelled)

root = None
child = None
receipt = dict(owner=os.getpid(), root=None, reason='exit', errors=[], residuals=[], removed=False)
try:
    root = Path(tempfile.mkdtemp(prefix='native-recovery-darwin-'))
    receipt['root'] = str(root)
    env = {key: value for key, value in os.environ.items()
           if key != 'NODE_TEST_CONTEXT' and not key.startswith('ARGO_E2E_')}
    for key, name in {'HOME': 'home', 'XDG_STATE_HOME': 'state', 'XDG_CONFIG_HOME': 'config',
                      'XDG_CACHE_HOME': 'cache', 'XDG_DATA_HOME': 'data', 'XDG_RUNTIME_DIR': 'run',
                      'TMPDIR': 'tmp', 'NATIVE_RECOVERY_ROOT': 'build'}.items():
        private = root / name
        private.mkdir(mode=0o700)
        env[key] = str(private)
    if pending_signals:
        raise InterruptedError('native fixture owner received signal ' + str(pending_signals[0]))
    child = subprocess.Popen([sys.argv[1], '--test', '--test-reporter=tap', '--test-concurrency=1', sys.argv[2]],
                             env=env, start_new_session=True, stdin=subprocess.DEVNULL)
    receipt['leader'] = child.pid
    with closing(select.kqueue()) as queue:
        queue.control([
            select.kevent(child.pid, filter=select.KQ_FILTER_PROC,
                          flags=select.KQ_EV_ADD, fflags=select.KQ_NOTE_EXIT),
            select.kevent(0, filter=select.KQ_FILTER_READ, flags=select.KQ_EV_ADD),
            *[select.kevent(number, filter=select.KQ_FILTER_SIGNAL, flags=select.KQ_EV_ADD)
              for number in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP)],
        ], 0)
        deadline = time.monotonic() + 65
        while True:
            if pending_signals:
                raise InterruptedError('native fixture owner received signal ' + str(pending_signals[0]))
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise TimeoutError('native recovery child runner timed out after 65s')
            events = queue.control(None, 5, remaining)
            for event in events:
                if event.flags & select.KQ_EV_ERROR:
                    if event.ident != child.pid or event.filter != select.KQ_FILTER_PROC or event.data != errno.ESRCH:
                        raise OSError(event.data, 'native recovery kernel watch failed')
            if pending_signals:
                raise InterruptedError('native fixture owner received signal ' + str(pending_signals[0]))
            if any(event.filter == select.KQ_FILTER_PROC for event in events):
                break
            if any(event.filter == select.KQ_FILTER_READ for event in events) and not os.read(0, 4096):
                receipt['reason'] = 'parent-eof'
                break
except BaseException as error:
    receipt['errors'].append(str(error))
finally:
    # Further owner signals cannot interrupt cleanup. Only our child's pinned
    # group is signalled; launchd reaps its orphaned descendants on Darwin.
    for number in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP):
        signal.signal(number, signal.SIG_IGN)
    cleaned = True
    if child is not None:
        try:
            receipt['exit'] = stop(child)
        except BaseException as error:
            cleaned = False
            receipt['errors'].append(str(error))
            if child.returncode is None:
                try:
                    signal_group(child, signal.SIGKILL)
                except OSError as failure:
                    receipt['errors'].append(str(failure))
                try:
                    receipt['exit'] = child.wait(timeout=1)
                except subprocess.TimeoutExpired as failure:
                    receipt['errors'].append(str(failure))
        try:
            receipt['residuals'] = sorted(members(child.pid))
        except OSError as error:
            cleaned = False
            receipt['errors'].append(str(error))
    if cleaned and not receipt['residuals']:
        if root is not None:
            shutil.rmtree(root)
        receipt['removed'] = True
    elif receipt['residuals']:
        receipt['errors'].append('native fixture group still exists; directory retained')
    print('# native-recovery-owner ' + json.dumps(receipt), flush=True)

status = receipt.get('exit', 1)
sys.exit(1 if receipt['errors'] else status if status >= 0 else 128 - status)
