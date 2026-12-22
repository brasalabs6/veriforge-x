#!/usr/bin/env python3
"""Guard against reintroducing the previous project name or upstream branding.

Scans tracked text files for the retired brand token and upstream author/repository
handles. Exits non-zero when a match is found outside the allowlisted third-party
license notice.
"""
import os
import re
import subprocess
import sys

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
ALLOW = {
    os.path.join("third_party", "norma", "LICENSE"),
    os.path.join("scripts", "check-brand.py"),
}
PATTERN = re.compile(
    r"artex|autumn-27|jiwoochris|jiwoo|autopentest|artex-global|artex-ko",
    re.IGNORECASE,
)
SKIP_DIRS = {".git", "node_modules", ".next", "out", "dist"}


def tracked_files():
    out = subprocess.check_output(["git", "-C", ROOT, "ls-files", "-z"])
    for raw in out.split(b"\0"):
        if raw:
            yield raw.decode("utf-8", "surrogateescape")


def main() -> int:
    hits = []
    for rel in tracked_files():
        if rel in ALLOW:
            continue
        path = os.path.join(ROOT, rel)
        try:
            with open(path, "rb") as fh:
                data = fh.read()
        except OSError:
            continue
        if b"\0" in data:
            continue
        try:
            text = data.decode("utf-8")
        except UnicodeDecodeError:
            continue
        for lineno, line in enumerate(text.splitlines(), 1):
            if PATTERN.search(line):
                hits.append(f"{rel}:{lineno}: {line.strip()[:160]}")
    if hits:
        print("Retired brand references found:")
        for hit in hits:
            print("  " + hit)
        return 1
    print("Brand guard OK: no retired brand references in tracked files.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
