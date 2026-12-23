#!/usr/bin/env python3
"""Checks the capture key file without printing its contents.

check-key.py file <key file>              the file is private and has one usable line
check-key.py absent <key file> <export>   the export does not contain the key
"""

import os
import re
import stat
import sys


def read_key(path):
    with open(path, "rb") as file:
        info = os.fstat(file.fileno())
        if not stat.S_ISREG(info.st_mode) or stat.S_IMODE(info.st_mode) & 0o077:
            sys.exit(f"key file must be a regular file with mode 600: {path}")
        # Docker passes the line on as it is, so quotes or "export" would
        # become part of the variable.
        match = re.fullmatch(rb"ANTHROPIC_API_KEY=([A-Za-z0-9_-]{20,})\n?", file.read(4096))
    if not match:
        sys.exit(f"key file must hold one line, ANTHROPIC_API_KEY=<key>, without quotes or spaces: {path}")
    return match[1]


def main():
    key = read_key(sys.argv[2])
    if sys.argv[1] == "absent":
        with open(sys.argv[3], "rb") as export:
            if key in export.read():
                sys.exit("the export contains the provider key and was not published; revoke the key")


if __name__ == "__main__":
    main()
