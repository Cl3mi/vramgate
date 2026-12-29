#!/usr/bin/env python3
"""Records the README's demo: a real vramgate session as an asciinema cast.

It starts `vramgate serve` in host mode with the dev catalog (a state file,
an admin socket and a unique --instance of its own, on free loopback ports),
runs demo.sh in a pseudo-terminal and writes everything the terminal shows,
with real timestamps, as an asciicast v2 file. Waits (model loads) stay in
the cast; the header's idle_time_limit, and agg when it renders the GIF,
shorten them. Nothing is typed or edited: each command is printed, then run.

demo.sh stops at its first failed step, and the session has DEADLINE
seconds: then the recorder ends the session's process group (the one
pty.fork started, nothing else). Either way it exits non-zero and leaves
--out alone; the partial cast stays in the demo directory.

Afterwards it deactivates every model through the admin socket, stops the
gateway it started, and removes the runtime containers of its own instance.

    usage: record.py --store DIR --out FILE.cast   (from the repository root;
    make demo runs it and renders the GIF)

Python standard library only.
"""

import argparse
import codecs
import json
import os
import pty
import select
import shutil
import signal
import socket
import struct
import subprocess
import sys
import tempfile
import time

COLS, ROWS = 110, 32
IDLE_TIME_LIMIT = 2.5
DEADLINE = 600  # seconds for the whole session; it takes about 4 minutes


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def record(argv, cwd, env, out, cols, rows, timeout):
    """Runs argv in a pseudo-terminal of cols x rows and writes the output
    as an asciicast v2 file. Returns the exit status, 124 if argv is still
    running after timeout seconds (its process group is then ended)."""
    pid, fd = pty.fork()
    if pid == 0:  # the child: its terminal is the pty, its session its own
        try:
            import fcntl
            import termios

            fcntl.ioctl(0, termios.TIOCSWINSZ, struct.pack("HHHH", rows, cols, 0, 0))
            os.chdir(cwd)
            os.execvpe(argv[0], argv, env)
        except BaseException as e:
            os.write(2, f"record.py: {argv[0]}: {e}\n".encode())
        finally:
            os._exit(127)  # never return into the caller's cleanup
    start = time.time()
    deadline = start + timeout
    decoder = codecs.getincrementaldecoder("utf-8")(errors="replace")
    events = []
    timed_out = False
    while True:
        left = deadline - time.time()
        if left <= 0:
            timed_out = True
            break
        try:
            ready, _, _ = select.select([fd], [], [], min(1.0, left))
            if not ready:
                continue
            data = os.read(fd, 65536)
        except OSError:  # EIO: the child closed the terminal
            break
        if not data:
            break
        text = decoder.decode(data)
        if text:
            events.append([round(time.time() - start, 6), "o", text])
    if timed_out:
        print(f"record.py: {argv[-1]} still runs after {timeout} s; ending it", file=sys.stderr)
        status = end_group(pid)
    else:
        _, status = os.waitpid(pid, 0)
    os.close(fd)
    header = {
        "version": 2,
        "width": cols,
        "height": rows,
        "timestamp": int(start),
        "idle_time_limit": IDLE_TIME_LIMIT,
        "title": "vramgate demo (make demo)",
        "env": {"TERM": env["TERM"], "SHELL": "/bin/bash"},
    }
    with open(out, "w", encoding="utf-8") as f:
        f.write(json.dumps(header) + "\n")
        for e in events:
            f.write(json.dumps(e, ensure_ascii=False) + "\n")
    return 124 if timed_out else os.waitstatus_to_exitcode(status)


def end_group(pid):
    """Ends the process group of pid, the session leader pty.fork started
    (its group id is its pid; bash without job control keeps its commands
    in it): SIGTERM, then SIGKILL after 5 s. Signals it while pid is not yet
    reaped, so the group id cannot have been reused. Returns pid's wait
    status."""
    os.killpg(pid, signal.SIGTERM)
    for _ in range(50):
        done, status = os.waitpid(pid, os.WNOHANG)
        if done:
            return status
        time.sleep(0.1)
    os.killpg(pid, signal.SIGKILL)
    return os.waitpid(pid, 0)[1]


def wait_for(cond, what, timeout):
    deadline = time.time() + timeout
    while time.time() < deadline:
        if cond():
            return
        time.sleep(0.2)
    sys.exit(f"record.py: {what} within {timeout} s")


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--store", required=True, help="model store with the dev catalog's chat models pulled")
    ap.add_argument("--out", required=True, help="asciicast file to write")
    args = ap.parse_args()

    repo = os.getcwd()
    binary = os.path.join(repo, "bin", "vramgate")
    if not os.access(binary, os.X_OK):
        sys.exit("record.py: run make build first (bin/vramgate)")
    store = os.path.realpath(args.store)  # a Docker bind-mount source
    instance = f"demo-{os.getpid()}"
    port, health = free_port(), free_port()

    # The recorded session runs in a directory of its own, so the paths it
    # shows are short and relative: bin/, catalog/ and .data/models link to
    # the repository's.
    demo = tempfile.mkdtemp(prefix="vramgate-demo.")
    os.makedirs(os.path.join(demo, "bin"))
    os.makedirs(os.path.join(demo, ".data"))
    os.symlink(binary, os.path.join(demo, "bin", "vramgate"))
    os.symlink(os.path.join(repo, "catalog"), os.path.join(demo, "catalog"))
    os.symlink(store, os.path.join(demo, ".data", "models"))
    sock = os.path.join(demo, ".data", "admin.sock")
    vg = os.path.join(demo, "bin", "vramgate")

    log = open(os.path.join(demo, "serve.log"), "w")
    serve = subprocess.Popen(
        [vg, "serve", "--catalog", "catalog/dev.yaml", "--store", store,
         "--state", ".data/state.json", "--admin-socket", sock,
         "--listen", f"127.0.0.1:{port}", "--health-listen", f"127.0.0.1:{health}",
         "--instance", instance],
        cwd=demo, stdout=log, stderr=subprocess.STDOUT)
    status = 1
    try:
        def answers():
            if serve.poll() is not None:
                sys.exit(f"record.py: serve exited with {serve.returncode}; see {demo}/serve.log")
            return subprocess.run([vg, "models", "status", "--admin-socket", sock],
                                  capture_output=True).returncode == 0
        wait_for(answers, "the gateway did not answer", 60)
        env = {
            "PATH": os.environ["PATH"], "TERM": "xterm-256color", "LANG": "C.UTF-8",
            "HOME": demo, "VG_PORT": str(port), "VG_SOCKET": ".data/admin.sock",
        }
        cast = os.path.join(demo, "demo.cast")
        status = record(["bash", "--noprofile", "--norc", os.path.join(repo, "docs", "assets", "demo", "demo.sh")],
                        demo, env, cast, COLS, ROWS, DEADLINE)
        if status == 0:
            shutil.copyfile(cast, args.out)
    finally:
        subprocess.run([vg, "models", "deactivate", "--all", "--timeout", "3m", "--admin-socket", sock],
                       cwd=demo, capture_output=True)
        serve.send_signal(signal.SIGINT)  # the gateway this script started
        try:
            serve.wait(timeout=60)
        except subprocess.TimeoutExpired:
            serve.terminate()
            serve.wait()
        log.close()
        ids = subprocess.run(["docker", "ps", "-aq", "--filter", f"label=vramgate.instance={instance}"],
                             capture_output=True, text=True).stdout.split()
        if ids:
            subprocess.run(["docker", "rm", "-f", *ids], capture_output=True)
        if status == 0:
            shutil.rmtree(demo)
        else:
            print(f"record.py: demo.sh exited with {status}; kept {demo} (demo.cast, serve.log); {args.out} is unchanged",
                  file=sys.stderr)
    sys.exit(status)


if __name__ == "__main__":
    main()
