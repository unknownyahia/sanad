#!/usr/bin/env python3
"""Writes reference.json: what the Python reference answers for inputs that Go must repeat.

    lab/venv/bin/python internal/mergerules/testdata/generate.py           # write the file
    lab/venv/bin/python internal/mergerules/testdata/generate.py --check   # fail if it is old
"""
import json
import os
import pathlib
import random
import subprocess
import sys
import tempfile

import yaml

HERE = pathlib.Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parents[2] / "contracts" / "tests"))
import reference as ref                                             # noqa: E402
from test_merge_rules import Tenant, proposal_commit                # noqa: E402

TRICKY = ["", " ", "a", "a b", " a", "a ", "yes", "No", "on", "OFF", "y", "n", "true", "~", "null", "Null", "=", "<<", "!", "&", "*",
          "0", "00", "08", "0x1F", "0b11", "1_000", "-1", "+1", "1.0", "1.", ".5", "1e3", "1.0e+3", "1.0e3", ".inf", "-.INF", ".NaN", "12:30", "12:30:45", "1:2:3.4",
          "2026-12-22", "2026-1-2", "2026-12-22T10:00:00Z", "2026-12-22 10:00:00", "2026-12-22T10:00:00.5+01:00", "2026-12-22x",
          "-", "- a", "-a", "--", "---", "--- a", "...", "....", "?", "? a", "?a", ":", ": a", ":a", "a:", "a: b", "a:b", "a :b", "#", "a#b", "a #b", "a# b",
          "[a]", "{a}", "a[b]", "a,b", ",a", "'", "it's", "'a'", '"a"', 'a"b', "%a", "@a", "`a`", "|", ">", "a|b", "!a", "&a", "*a", "\\", "a\\nb",
          "http://example.test/?q=1&r=2#x", "postgres://u:p@h:5432/d", "k=v", "a=b;c=d", "100m", "256Mi", "/ready", "~a", "0o17", "0x", "1,2", "+", ".", "..", "_1", "1_", "1__0"]


def dump(value):
    return yaml.safe_dump(value, sort_keys=True, default_flow_style=False, width=4096)


def texts():
    chance = random.Random(2026)
    letters = "aZ09 -:#,.'\"[]{}&*!|>%@`?=~_+/\\eExXtT"
    values = TRICKY + ["".join(chance.choice(letters) for _ in range(chance.randint(1, 9))) for _ in range(3000)]
    return [[v, dump({"k": v})] for v in dict.fromkeys(values)]


def documents():
    shapes = [{"a": {}, "b": [], "c": {"d": [1, "1", True, {"x": "y", "w": [2]}, ["n", "m"]]}, "Z": -5, "ON": "NO"},
              {"list": [{"env": "A", "secretName": "s", "key": "k"}, {"env": "B", "secretName": "t", "key": "l"}]}]
    return [[d, dump(d)] for d in shapes + [ref.load(n) for n in ref.names()]]


def commits():
    """Proposals of every kind in one repository, with everything they were built from."""
    out = []
    with tempfile.TemporaryDirectory() as folder:
        t = Tenant(pathlib.Path(folder))
        first = t.main()
        for app, kind, image in (("web", "create", "1"), ("other", "create", "1"), ("web", "update", "2"), ("web", "rollback", "1"),
                                 ("web", "decommission", "1"), ("web", "archive", "1"), ("web", "create", "3")):
            operation = t.request(app, kind, image)
            out.append({"operation": operation, "history": dict(t.history), "main": t.main(),
                        "commit": proposal_commit(t.repo, operation, t.history), "merged": t.merge(operation)})
    return {"first": first, "steps": out}


if __name__ == "__main__":
    os.environ.update(GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_SYSTEM=os.devnull, LC_ALL="C")
    text = json.dumps({"texts": texts(), "documents": documents(), "commits": commits()}, indent=0, sort_keys=True) + "\n"
    file = HERE / "reference.json"
    if sys.argv[1:] == ["--check"]:
        if file.read_text() != text:
            sys.exit("reference.json is old. Run generate.py.")
        print(f"pass  reference.json is what the Python reference answers  ({len(json.loads(text)['texts'])} texts)")
    elif sys.argv[1:]:
        sys.exit(__doc__)
    else:
        file.write_text(text)
        print(f"written, {len(text) // 1024} KB, with {subprocess.run(['git', '--version'], capture_output=True, text=True).stdout.strip()}")
