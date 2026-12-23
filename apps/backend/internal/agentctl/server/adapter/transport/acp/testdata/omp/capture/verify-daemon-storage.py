#!/usr/bin/env python3
"""Fail closed unless the pinned Engine uses the documented local storage layout."""

import json
import os
from pathlib import Path
import socket
import stat
import struct
import subprocess
import sys
import tomllib


LABEL = "com.kandev.omp-capture=isolated-overlay2-v1"


def require(condition, detail):
    if not condition:
        raise ValueError(detail)


def verify_tree(root):
    root_dev = root.stat().st_dev
    mounts = json.loads(subprocess.check_output(["findmnt", "--list", "--json", "--output", "TARGET,FSTYPE"]))
    namespaces = set()
    for mount in mounts["filesystems"]:
        target = Path(mount["target"])
        if mount.get("fstype") == "nsfs" and root / "exec/netns" in target.parents:
            # A network namespace handle, which stores nothing.
            namespaces.add(target)
            continue
        require(root not in target.parents, f"nested mount under capture root: {target}")

    def fail(error):
        raise error

    for storage in (root / "data", root / "exec", root / "tmp"):
        for directory, dirs, files in os.walk(storage, onerror=fail):
            relative = Path(directory).relative_to(storage).parts
            if storage.name == "data" and len(relative) == 3 and relative[0] == "overlay2" and relative[2] == "diff":
                # This is image content. Its symlinks are interpreted inside
                # the container; the diff directory itself was already checked.
                dirs.clear()
                continue
            for name in dirs + files:
                path = Path(directory) / name
                if path in namespaces:
                    continue
                entry = path.lstat()
                require(entry.st_dev == root_dev, f"storage is on another filesystem: {path}")
                if stat.S_ISLNK(entry.st_mode):
                    # overlay2's short layer links are relative paths inside data.
                    target = path.resolve(strict=True)
                    require(storage in target.parents, f"storage link escapes the capture storage: {path}")


def socket_peer(path):
    require(stat.S_ISSOCK(path.lstat().st_mode), f"not a local Unix socket: {path}")
    with socket.socket(socket.AF_UNIX) as conn:
        conn.settimeout(3)
        conn.connect(str(path))
        pid, _, _ = struct.unpack("3i", conn.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
    require(pid > 0, f"socket peer is not visible: {path}")
    proc = Path(f"/proc/{pid}")
    require(os.path.samefile(proc / "ns/mnt", "/proc/self/ns/mnt") and os.path.samefile(proc / "root", "/"),
            f"cannot verify the storage namespace of {path}")
    return proc


def process_args(proc, program):
    require(Path(os.readlink(proc / "exe")).name == program, f"socket peer is not {program}")
    return (proc / "cmdline").read_bytes().rstrip(b"\0").decode().split("\0")[1:]


def verify_peer(root):
    dockerd = socket_peer(root / "docker.sock")
    require(process_args(dockerd, "dockerd") == [
        "--config-file", "/dev/null", "--host", f"unix://{root}/docker.sock",
        "--pidfile", f"{root}/docker.pid", "--data-root", f"{root}/data",
        "--exec-root", f"{root}/exec", "--storage-driver", "overlay2", "--label", LABEL,
    ], "daemon arguments do not match the capture storage configuration")
    null = os.stat("/dev/null")
    require(stat.S_ISCHR(null.st_mode) and null.st_rdev == os.makedev(1, 3), "unverified empty config device")
    env = dict(item.split("=", 1) for item in (dockerd / "environ").read_bytes().rstrip(b"\0").decode().split("\0"))
    paths = {"HOME": str(root), "TMPDIR": str(root / "tmp"), "DOCKER_TMPDIR": str(root / "tmp")}
    require(set(env) == set(paths) | {"PATH"} and all(env.get(key) == value for key, value in paths.items()),
            "daemon environment does not isolate temporary storage")

    state = root / "exec/containerd"
    containerd = socket_peer(state / "containerd.sock")
    status = (containerd / "status").read_text().splitlines()
    require(f"PPid:\t{dockerd.name}" in status, "containerd is not managed by the pinned daemon")
    require(process_args(containerd, "containerd") == ["--config", str(state / "containerd.toml")],
            "containerd was not started with the daemon's managed configuration")
    config = tomllib.loads((state / "containerd.toml").read_text())
    require(not config.get("imports") and config.get("root") == str(root / "data/containerd/daemon") and
            config.get("state") == str(state / "daemon") and config.get("grpc", {}).get("address") == str(state / "containerd.sock"),
            "managed containerd storage is not isolated")


def main():
    root = Path(sys.argv[2])
    try:
        if sys.argv[1] == "tree":
            verify_tree(root)
        else:
            verify_peer(root)
    except (OSError, RuntimeError, ValueError, KeyError, subprocess.SubprocessError) as error:
        sys.exit(f"capture Docker: cannot verify daemon storage: {error}")


if __name__ == "__main__":
    main()
