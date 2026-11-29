#!/usr/bin/env python3
# PID 1 of the sandbox: runs the command, forwards signals to it and reaps
# every orphan reparented to it (a plain exec'd command would leave zombies,
# which "process is gone" checks see as alive). When the command exits, this
# exits with its status and the kernel kills whatever is left in the namespace.
import os, signal, sys
child = os.fork()
if child == 0:
    os.setpgid(0, 0)
    os.execvp(sys.argv[1], sys.argv[1:])
for s in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP, signal.SIGQUIT):
    signal.signal(s, lambda n, _f: os.kill(child, n))
while True:
    try:
        pid, status = os.wait()
    except ChildProcessError:
        sys.exit(1)
    except InterruptedError:
        continue
    if pid == child:
        sys.exit(os.waitstatus_to_exitcode(status) if os.WIFEXITED(status) else 128 + os.WTERMSIG(status))
