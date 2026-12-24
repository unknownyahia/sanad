#!/usr/bin/env python3
"""The recovery ledger: reference behavior and tests. Needs only git and Python.

    python3 contracts/tests/test_ledger.py

The ledger is a small Git repository on storage that survives the lab host. Git
already gives it what recovery needs: a push is a compare-and-set on the branch, a
fast-forward-only branch is append-only, and ancestry shows which of two copies is
older. The Go merge service has to match the Ledger class below.

    environment.json                     which environment this ledger belongs to
    epoch.json                           the active recovery epoch
    lifecycles/<tenant>/<lifecycle>.json app name and active, retired or archived
    images/<digest>.json                 approved, with the verified signer, or revoked
    merges/<tenant>/<operation>.json     one evidence record per merge
"""
import json
import os
import pathlib
import secrets
import shutil
import subprocess
import sys
import tempfile
import threading

STATES = ["active", "retired", "archived"]
# Together with the spec in Git, this is enough to rebuild the journal row (restore_operation).
MERGE_FIELDS = {"operation", "type", "app", "lifecycle", "base_release", "requester", "reviewer", "recovery_epoch",
                "idempotency_key", "intent_hash", "spec_fingerprint", "reviewed_head", "merge_commit", "merge_tree",
                "policy_version", "image_digests", "accepted_at", "merged_at"}


class LedgerError(Exception):
    """Stop writes and call the recovery approver."""


def git(where, *args, check=True):
    who = ["-c", "user.name=merge-service", "-c", "user.email=merge-service@platform.invalid", "-c", "commit.gpgsign=false"]
    out = subprocess.run(["git", *who, "-C", str(where), *args], capture_output=True, text=True)
    if check and out.returncode:
        raise LedgerError(out.stderr.strip())
    return out.stdout.strip() if check else out


class Ledger:
    def __init__(self, clone, remote, environment):
        self.path = pathlib.Path(clone)
        if not (self.path / ".git").exists():
            subprocess.run(["git", "clone", "-q", str(remote), str(clone)], check=True, capture_output=True)
        found = self.read("environment.json")
        if found and found["environment"] != environment:
            raise LedgerError(f"this ledger belongs to {found['environment']}, not {environment}")

    @classmethod
    def create(cls, remote, environment, clone):
        """Creates the remote. On a hosted forge, protect the branch and refuse force pushes instead."""
        subprocess.run(["git", "init", "-q", "--bare", "-b", "main", str(remote)], check=True)
        git(remote, "config", "receive.denyNonFastForwards", "true")
        git(remote, "config", "receive.denyDeletes", "true")
        # Only main can be pushed. With a replacement beside it (refs/replace), Git takes a forged commit for a
        # successor of main. And a disk that ignores upper and lower case takes refs/heads/MAIN for main.
        git(remote, "config", "--replace-all", "receive.hideRefs", "refs")
        git(remote, "config", "--add", "receive.hideRefs", "!refs/heads/main")
        ledger = cls(clone, remote, environment)
        ledger.commit("environment.json", {"environment": environment}, "Create the ledger")
        ledger.commit("epoch.json", {"epoch": "1-" + secrets.token_hex(16)}, "First epoch")
        git(clone, "push", "-q", "origin", "HEAD:main")
        return ledger

    def head(self):
        return git(self.path, "rev-parse", "HEAD")

    def read(self, name):
        file = self.path / name
        return json.loads(file.read_text()) if file.exists() else None

    def refresh(self):
        git(self.path, "fetch", "-q", "origin", "main")
        git(self.path, "reset", "-q", "--hard", "origin/main")

    def commit(self, name, record, message):
        file = self.path / name
        file.parent.mkdir(parents=True, exist_ok=True)
        file.write_text(json.dumps(record, indent=1, sort_keys=True) + "\n")
        git(self.path, "add", name)
        git(self.path, "commit", "-q", "-m", message)

    def append(self, name, record, message, allowed=lambda old, new: old is None):
        """Writes one record. It counts only once the remote has accepted the push."""
        for _ in range(20):
            self.refresh()                               # also drops a commit that a crash left unpushed
            old = self.read(name)
            if old == record:
                return self.head()                       # the remote already has it: a retry after a lost answer
            if not allowed(old, record):
                raise LedgerError(f"{name} cannot change from {old} to {record}")
            self.commit(name, record, message)
            if git(self.path, "push", "-q", "origin", "HEAD:main", check=False).returncode == 0:
                return self.head()
            # Another writer appended first, or the remote is away. The next refresh tells which.
        raise LedgerError("the ledger is too busy")

    def record_lifecycle(self, tenant, lifecycle, app, state, operation):
        def forward(old, new):
            return old is None if new["state"] == "active" else (
                old is not None and old["app"] == new["app"] and STATES.index(new["state"]) == STATES.index(old["state"]) + 1)
        return self.append(f"lifecycles/{tenant}/{lifecycle}.json", {"app": app, "state": state, "operation": operation},
                           f"{app}: {lifecycle} is {state}", forward)

    def record_image(self, digest, state, **details):
        """Approval follows a successful signature check. Revocation is final."""
        def forward(old, new):
            return old is None or (old["state"], new["state"]) == ("approved", "revoked")
        return self.append(f"images/{digest}.json", {"state": state, **details}, f"Image {digest[:12]} is {state}", forward)

    def record_merge(self, tenant, record):
        if set(record) != MERGE_FIELDS:
            raise LedgerError(f"a merge record needs exactly {sorted(MERGE_FIELDS)}")
        return self.append(f"merges/{tenant}/{record['operation']}.json", record, f"Merge {record['operation']}")

    def register(self, tenant):
        """The app-lifecycles ConfigMap for one tenant, rebuilt from the ledger."""
        out = {}
        for file in sorted((self.path / "lifecycles" / tenant).glob("*.json")):
            entry = json.loads(file.read_text())
            out[file.stem] = f"{entry['app']}:{entry['state']}"
        return out

    def image_decisions(self):
        """The image-decisions ConfigMap, rebuilt from the ledger."""
        return {file.stem: json.loads(file.read_text())["state"] for file in sorted((self.path / "images").glob("*.json"))}

    def advance_epoch(self, reason):
        """Run once per recovery, before writes open. The random part is never reissued."""
        old = self.read("epoch.json")["epoch"]
        new = f"{int(old.split('-')[0]) + 1}-{secrets.token_hex(16)}"
        self.append("epoch.json", {"epoch": new, "previous": old, "reason": reason}, f"Epoch {new}",
                    lambda current, record: current["epoch"] == record["previous"])
        return new

    def require(self, seen):
        """Refuses a ledger that is behind something the platform has already relied on."""
        if git(self.path, "merge-base", "--is-ancestor", seen, "HEAD", check=False).returncode:
            raise LedgerError("the ledger is behind the last position this platform relied on")


def newest(copies):
    """Of all surviving copies, the one that contains the others. Diverged copies stop recovery."""
    for candidate in copies:
        for other in copies:
            git(candidate, "fetch", "-q", str(other), "HEAD")
            if git(candidate, "merge-base", "--is-ancestor", "FETCH_HEAD", "HEAD", check=False).returncode:
                break
        else:
            return candidate
    raise LedgerError("the surviving ledger copies have diverged")


def recovery_point(cutoff, journal_until, merges, mirrored, recorded, artifacts):
    """The latest time through which every store can be rebuilt together.

    merges: (time, merge commit, image digests) for every merge up to the cutoff. A merge
    counts only if the mirror has the commit, the ledger has the record and the recovery
    copy has every digest.
    """
    broken = [t for t, commit, digests in merges
              if t <= cutoff and not (commit in mirrored and commit in recorded and set(digests) <= set(artifacts))]
    return min([cutoff, journal_until] + broken)


# --- tests -----------------------------------------------------------------
CHECKS, results = [], []


def check(name):
    def wrap(fn):
        CHECKS.append((name, fn))
        return fn
    return wrap


def refused(fn, words):
    try:
        fn()
    except LedgerError as exc:
        assert words in str(exc), f"refused for another reason: {exc}"
        return
    raise AssertionError("it was accepted")


def fresh(tmp, name="lab"):
    remote = tmp / "remote.git"
    return remote, Ledger.create(remote, name, tmp / "writer")


def merge_record(n):
    return {**dict.fromkeys(MERGE_FIELDS, "x"), "operation": f"op-{n}", "merge_commit": f"m{n}"}


@check("two writers at once: every record survives and none is written twice")
def _(tmp):
    remote, _first = fresh(tmp)
    errors = []

    def work(w):
        try:
            ledger = Ledger(tmp / f"w{w}", remote, "lab")
            for n in range(8):
                ledger.record_merge("alpha", merge_record(f"{w}-{n}"))
                ledger.record_merge("alpha", merge_record(f"{w}-{n}"))       # a retry after a lost answer
        except Exception as exc:
            errors.append(exc)
    threads = [threading.Thread(target=work, args=(w,)) for w in range(2)]
    [t.start() for t in threads]
    [t.join() for t in threads]
    assert not errors, errors[0]
    reader = Ledger(tmp / "reader", remote, "lab")
    assert len(list((reader.path / "merges/alpha").glob("*.json"))) == 16
    assert int(git(reader.path, "rev-list", "--count", "HEAD")) == 2 + 16


@check("a record that never reached the remote does not count, and the retry delivers it")
def _(tmp):
    remote, ledger = fresh(tmp)
    away = tmp / "away.git"
    hook = remote / "hooks" / "pre-receive"
    hook.write_text("#!/bin/sh\nexit 1\n")                 # the remote fails after the local commit
    hook.chmod(0o755)
    ledger.commit("merges/alpha/op-1.json", merge_record(1), "Merge op-1")
    assert git(ledger.path, "push", "origin", "HEAD:main", check=False).returncode
    hook.unlink()
    remote.rename(away)
    refused(lambda: ledger.record_merge("alpha", merge_record(1)), "")
    away.rename(remote)
    ledger.record_merge("alpha", merge_record(1))
    assert Ledger(tmp / "reader", remote, "lab").read("merges/alpha/op-1.json") == merge_record(1)


@check("an old copy cannot lower the epoch, even by force")
def _(tmp):
    remote, ledger = fresh(tmp)
    shutil.copytree(ledger.path, tmp / "old")
    current = ledger.advance_epoch("restore")
    old = Ledger(tmp / "old", remote, "lab")
    (old.path / "note").write_text("x")
    git(old.path, "add", "note")
    git(old.path, "commit", "-q", "-m", "stale")
    for args in (["push", "origin", "HEAD:main"], ["push", "--force", "origin", "HEAD:main"], ["push", "origin", ":main"]):
        assert git(old.path, *args, check=False).returncode, f"git {' '.join(args)} was accepted"
    ledger.refresh()
    assert ledger.read("epoch.json")["epoch"] == current
    old.refresh()
    assert old.advance_epoch("second restore").startswith("3-")


@check("nothing but main can be pushed, so its history cannot be rewritten on a detour")
def _(tmp):
    remote, ledger = fresh(tmp)
    first = git(ledger.path, "rev-list", "--max-parents=0", "HEAD")
    current = ledger.advance_epoch("restore")
    forged = git(ledger.path, "commit-tree", "-m", "forged", first + "^{tree}")
    successor = git(ledger.path, "commit-tree", "-m", "forged", "-p", ledger.head(), first + "^{tree}")
    for what, ref in ((successor, f"refs/replace/{forged}"), (forged, "refs/heads/main"), (forged, "refs/heads/MAIN"),
                      (successor, "refs/heads/other"), (successor, "refs/tags/v1")):
        assert git(ledger.path, "push", "--force", "origin", f"{what}:{ref}", check=False).returncode, f"{ref} was accepted"
    assert Ledger(tmp / "reader", remote, "lab").read("epoch.json")["epoch"] == current


@check("an authority restored from an old copy is recognized, and a lost epoch is never reissued")
def _(tmp):
    remote, ledger = fresh(tmp)
    shutil.copytree(remote, tmp / "remote-backup.git")
    lost, relied_on = ledger.advance_epoch("first restore"), ledger.head()
    restored = Ledger(tmp / "after", tmp / "remote-backup.git", "lab")
    refused(lambda: restored.require(relied_on), "behind the last position")
    assert newest([restored.path, ledger.path]) == ledger.path
    again = restored.advance_epoch("second restore")
    assert again.split("-")[0] == lost.split("-")[0] and again != lost
    refused(lambda: newest([restored.path, ledger.path]), "diverged")


@check("two recoveries at once: one advances the epoch and the other has to look again")
def _(tmp):
    remote, first = fresh(tmp)
    second = Ledger(tmp / "second", remote, "lab")
    first.advance_epoch("mine")
    refused(lambda: second.advance_epoch("also mine"), "cannot change")


@check("a ledger from another environment is refused")
def _(tmp):
    remote, _ledger = fresh(tmp)
    refused(lambda: Ledger(tmp / "wrong", remote, "production"), "belongs to lab")


@check("lifecycles only move forward, and the register can be rebuilt from the ledger alone")
def _(tmp):
    remote, ledger = fresh(tmp)
    ledger.record_lifecycle("alpha", "lc-1", "web", "active", "op-1")
    refused(lambda: ledger.record_lifecycle("alpha", "lc-1", "web", "archived", "op-9"), "cannot change")
    ledger.record_lifecycle("alpha", "lc-1", "web", "retired", "op-2")
    ledger.record_lifecycle("alpha", "lc-1", "web", "archived", "op-3")
    refused(lambda: ledger.record_lifecycle("alpha", "lc-1", "web", "active", "op-4"), "cannot change")
    ledger.record_lifecycle("alpha", "lc-2", "web", "active", "op-5")
    assert Ledger(tmp / "rebuilt", remote, "lab").register("alpha") == {"lc-1": "web:archived", "lc-2": "web:active"}


@check("a revoked image stays revoked after a restore, and nobody can approve it again")
def _(tmp):
    remote, ledger = fresh(tmp)
    good, bad, unseen = "1" * 64, "2" * 64, "3" * 64
    ledger.record_image(good, "approved", signer="release-key")
    ledger.record_image(bad, "approved", signer="release-key")
    ledger.record_image(bad, "revoked", reason="CVE")
    ledger.record_image(unseen, "revoked", reason="known bad build")
    for digest in (bad, unseen):
        refused(lambda: ledger.record_image(digest, "approved", signer="release-key"), "cannot change")
    assert Ledger(tmp / "rebuilt", remote, "lab").image_decisions() == {good: "approved", bad: "revoked", unseen: "revoked"}


@check("a merge record with a missing field is refused")
def _(tmp):
    _remote, ledger = fresh(tmp)
    record = merge_record(1)
    del record["reviewer"]
    refused(lambda: ledger.record_merge("alpha", record), "needs exactly")


@check("the recovery point is the first gap in any store")
def _(tmp):
    merges = [(100, "m1", ["d1"]), (200, "m2", ["d2"]), (300, "m3", ["d1"])]
    everything = dict(mirrored={"m1", "m2", "m3"}, recorded={"m1", "m2", "m3"}, artifacts={"d1", "d2"})
    assert recovery_point(1000, 940, merges, **everything) == 940                               # only the journal lags
    assert recovery_point(1000, 940, merges, **{**everything, "recorded": {"m1", "m2"}}) == 300  # review evidence missing
    assert recovery_point(1000, 940, merges, **{**everything, "artifacts": {"d1"}}) == 200       # image missing
    assert recovery_point(1000, 940, merges, **{**everything, "mirrored": {"m2", "m3"}}) == 100  # commit missing


if __name__ == "__main__":
    os.environ.update(GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_SYSTEM=os.devnull, GIT_TERMINAL_PROMPT="0")
    for name, fn in CHECKS:
        with tempfile.TemporaryDirectory(ignore_cleanup_errors=True) as folder:
            try:
                fn(pathlib.Path(folder))
                results.append(True)
                print(f"pass  {name}")
            except Exception as exc:
                results.append(False)
                print(f"FAIL  {name}: {type(exc).__name__}: {exc}")
    print(f"{sum(results)} of {len(results)} checks passed with {subprocess.run(['git', '--version'], capture_output=True, text=True).stdout.strip()}")
    sys.exit(0 if all(results) else 1)
