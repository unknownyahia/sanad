#!/usr/bin/env python3
"""Searches everything that a push would send for the lab's secrets.

    scripts/check_secrets.py && git push origin m1:m1

Looks at every version of every file since the last commit that GitHub has, not only at the
newest one, and at the commit messages. Besides the values in lab/secrets it looks for
things that only look like a secret. Prints places, never values. Exit code 1 stops a push.
"""
import base64
import pathlib
import re
import subprocess
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
LOOKS_LIKE = {
    "a private key": rb"-----BEGIN [A-Z ]*PRIVATE KEY-----",
    "a GitHub token": rb"\b(gh[pousr]_[A-Za-z0-9]{30,}|github_pat_[A-Za-z0-9_]{40,})",
    "a login inside an address": rb"[a-z]+://[^/\s:@'\"{}<>$%]+:[^/\s@'\"{}<>$%*]{8,}@",
    "an authorization header": rb"(?i)authorization['\"]?\s*[:=]\s*['\"]?(basic|bearer|token)\s+[A-Za-z0-9+/=_.-]{16,}",
    "a JSON web token": rb"\beyJ[A-Za-z0-9_-]{20,}\.[A-Za-z0-9_-]{20,}\.",
}


def git(*args):
    return subprocess.run(["git", "-C", str(ROOT), *args], capture_output=True, check=True).stdout


def lab_secrets():
    """value -> file, also in the form that an HTTP login has."""
    found = {}
    for file in (ROOT / "lab" / "secrets").rglob("*"):
        if file.is_file() and file.suffix != ".pub":
            text = file.read_text(errors="replace").strip()
            for value in {text, *(line.split("=", 1)[-1].strip() for line in text.splitlines())}:
                if len(value) >= 8:
                    found[value.encode()] = found[base64.b64encode(value.encode())] = file.relative_to(ROOT)
    return found


branch = git("rev-parse", "--abbrev-ref", "HEAD").decode().strip()
known = git("for-each-ref", "--format=%(refname)", "refs/remotes/origin").decode().split()
new = [branch, "--not", *known]
secrets, problems, files = lab_secrets(), set(), 0
for line in git("rev-list", "--objects", *new).decode().splitlines():
    sha, _, path = line.partition(" ")
    if git("cat-file", "-t", sha).strip() != b"blob":
        continue
    data, files = git("cat-file", "blob", sha), files + 1
    problems |= {f"{path} contains the value of {file}" for value, file in secrets.items() if value in data}
    problems |= {f"{path}:{data[:hit.start()].count(10) + 1} looks like {what}" for what, pattern in LOOKS_LIKE.items()
                 for hit in re.finditer(pattern, data)}
messages = git("log", "--format=%B", *new)
problems |= {f"a commit message contains the value of {file}" for value, file in secrets.items() if value in messages}
print(f"{files} new files on {branch} searched for {len(secrets) // 2} secret values: " + ("nothing found" if not problems else ""))
print("\n".join(sorted(problems)), end="\n" if problems else "")
sys.exit(1 if problems else 0)
