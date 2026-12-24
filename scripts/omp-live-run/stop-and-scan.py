#!/usr/bin/env python3
"""Stops the instance and searches what the run wrote for OMP's access token.

The token is read from the environment of the running OMP, so the search uses
the value that OMP really had. It is only ever held in memory. The output names
files and processes, never the token.

Usage: stop-and-scan.py RUN_DIRECTORY CONTROL_DIRECTORY STOP_COMMAND...
"""
import os
import re
import subprocess
import sys

run, control, command = sys.argv[1], sys.argv[2], sys.argv[3:]
VARIABLE = b"ANTHROPIC_OAUTH_TOKEN="
ANY_TOKEN = re.compile(rb"sk-ant-[a-z]+\d*-[A-Za-z0-9_-]{16,}")


def read(path):
    try:
        with open(path, "rb") as file:
            return file.read()
    except OSError:
        return b""


def processes():
    """Yields (pid, runs in OMP's sandbox, environment, command line)."""
    for pid in filter(str.isdigit, os.listdir("/proc")):
        root = f"/proc/{pid}"
        inside = b" /opt/omp/omp " in read(f"{root}/mountinfo")
        yield pid, inside, read(f"{root}/environ"), read(f"{root}/cmdline")


def pieces(token):
    """Overlapping pieces of the token's secret part: any 24 characters hold one."""
    secret = token.split(b"-", 3)[-1]
    return [token] + [secret[i : i + 20] for i in range(0, len(secret) - 19, 5)]


def scan(tokens):
    found = searched = 0
    needles = [piece for token in tokens for piece in pieces(token)]
    for root in [os.path.join(run, name) for name in ("instance", "box", "results", "tmp")] + [control]:
        for folder, _, names in os.walk(root):
            for name in names:
                path = os.path.join(folder, name)
                if os.path.islink(path) or not os.path.isfile(path):
                    continue
                data = read(path)
                searched += 1
                if any(needle in data for needle in needles) or ANY_TOKEN.search(data):
                    found += 1
                    print("holds a token:", path)
    print(f"token scan: {found} of {searched} files hold a token")
    return found


tokens, holders, bad = set(), 0, 0
for pid, inside, environment, _ in processes():
    for entry in environment.split(b"\0"):
        if inside and entry.startswith(VARIABLE):
            tokens.add(entry[len(VARIABLE) :])
            holders += 1
print(f"OMP's sandbox: {holders} processes hold {len(tokens)} token values")
for pid, inside, environment, line in processes():
    if any(token in line for token in tokens) or (not inside and any(token in environment for token in tokens)):
        bad += 1
        print("a command line, or a process outside the sandbox, holds the token: pid", pid)
if not tokens:
    print("no running OMP: searching only for text that looks like a token")

bad += scan(tokens)
status = subprocess.run(command).returncode
bad += scan(tokens)  # Again, for what was written while the instance stopped.
left = sum(any(token in environment or token in line for token in tokens) for _, _, environment, line in processes())
print(f"after the stop: {left} processes hold the token")
sys.exit(status or (1 if bad or left else 0))
