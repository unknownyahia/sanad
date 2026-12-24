#!/usr/bin/env python3
"""The proposal commit, the review rule and the merge check: reference behavior and tests.

    python3 contracts/tests/test_merge_rules.py

Needs git 2.38 or newer, Python and pyyaml. It uses plain Git repositories, so it says
nothing about the forge. The M0 checks do that.

The Go Git worker has to match proposal_commit. The Go merge service has to match
review_result, changed_outside, check_before_merge and check_after_merge.
"""
import json
import os
import pathlib
import subprocess
import sys
import tempfile

import yaml

import reference as ref

BOT = "platform-git-worker"


class Repository:
    """A local clone. Trees are built directly, so nothing depends on a working directory."""

    def __init__(self, path, remote=None):
        self.path = pathlib.Path(path)
        if remote:
            subprocess.run(["git", "clone", "-q", "--bare", str(remote), str(path)], check=True, capture_output=True)

    def git(self, *args, stdin=None, check=True, **env):
        out = subprocess.run(["git", "-C", str(self.path), *args], input=stdin, capture_output=True, text=True,
                             env={**os.environ, **env})
        if check and out.returncode:
            raise RuntimeError(out.stderr.strip())
        return out.stdout.strip() if check else out

    def blob(self, commit, path):
        """The blob ID of a file in a commit, or None."""
        line = self.git("ls-tree", commit, "--", path)
        return line.split()[2] if line else None

    def tree_with(self, commit, path, blob):
        """The tree of a commit with one file replaced, or without it when blob is None."""
        with tempfile.TemporaryDirectory() as folder:
            index = {"GIT_INDEX_FILE": str(pathlib.Path(folder) / "index")}
            self.git("read-tree", commit, **index)
            if blob:
                self.git("update-index", "--add", "--cacheinfo", f"100644,{blob},{path}", **index)
            else:
                self.git("rm", "-q", "--cached", "--ignore-unmatch", "--", path, **index)
            return self.git("write-tree", **index)

    def commit(self, tree, parents, message, name, seconds):
        who = {f"GIT_{role}_{part}": value for role in ("AUTHOR", "COMMITTER")
               for part, value in (("NAME", name), ("EMAIL", f"{name}@platform.invalid"), ("DATE", f"@{seconds} +0000"))}
        parents = [word for p in parents for word in ("-p", p)]
        return self.git("commit-tree", tree, *parents, stdin=message, **who)


def path_of(app):
    return f"apps/{app}.yaml"


def base_commit(repo, operation, history):
    """The commit a proposal starts from. It never depends on where main is now.

    history maps a release ID to its merge commit. A create starts from the first commit
    of the repository, which holds only apps/README.md.
    """
    if operation["base_release"]:
        return history[operation["base_release"]]
    return repo.git("rev-list", "--max-parents=0", "main")


def proposal_commit(repo, operation, history):
    """Builds the proposal from recorded inputs only, so every retry gives the same commit ID."""
    parent, path = base_commit(repo, operation, history), path_of(operation["app"])
    blob = None
    if operation["type"] != "archive":
        text = yaml.safe_dump(operation["resource"], sort_keys=True, default_flow_style=False, width=4096)
        blob = repo.git("hash-object", "-w", "--stdin", stdin=text)
    message = f"{operation['type']} {operation['app']}: rel-{operation['id']}\n\nOperation: {operation['id']}\n"
    return repo.commit(repo.tree_with(parent, path, blob), [parent], message, BOT, operation["created_at"])


def review_result(reviews, head, requester, principal_of, maintainers):
    """("approved", reviewer), ("rejected", reviewer), or (reason code, None).

    reviews: the forge's list, oldest first, each {account, state, commit, dismissed}.
    principal_of maps a forge account to a platform principal. Several accounts can map
    to one person, so a second account cannot approve its owner's request.

    Nothing is approved while the requester's own approval stands. The forge refuses a merge
    if the only approval is withdrawn after this function has looked, but it cannot tell who
    made the request. It would take the requester's approval for the missing one.
    """
    latest, own = {}, {}
    for review in reviews:
        person = principal_of.get(review["account"])
        if review["state"] not in ("APPROVED", "REQUEST_CHANGES"):
            continue                                                 # comments change nothing
        if person == requester:
            own[review["account"]] = review                          # the forge counts each account, not each person
        elif person in maintainers:
            latest[person] = review
    standing = {p: r for p, r in latest.items() if not r["dismissed"] and r["commit"] == head}
    for person, review in standing.items():
        if review["state"] == "REQUEST_CHANGES":
            return "rejected", person
    if any(r["state"] == "APPROVED" and not r["dismissed"] for r in own.values()):     # whatever head it was given for
        return "approval_not_independent", None
    for person, review in standing.items():
        if review["state"] == "APPROVED":
            return "approved", person
    return "awaiting_review", None


def changed_outside(repo, main, last_merge):
    """True if main no longer holds what the last recorded merge left there. Then merge
    nothing in this repository and call the operator. Putting the content back is enough
    to continue. Before the first merge, last_merge is the repository's first commit."""
    return repo.git("rev-parse", f"{main}^{{tree}}") != repo.git("rev-parse", f"{last_merge}^{{tree}}")


def check_before_merge(repo, operation, head, main, history):
    """("ok", expected tree) or (what is wrong, None). Run it while holding the merge claim."""
    if head != proposal_commit(repo, operation, history):
        return "proposal_changed", None              # covers content, path, parent, author and message at once
    path, base = path_of(operation["app"]), base_commit(repo, operation, history)
    if repo.blob(main, path) != repo.blob(base, path):
        return "base_changed", None                  # close as Conflict
    return "ok", repo.tree_with(main, path, repo.blob(head, path))


def check_after_merge(repo, merged, head, main, expected_tree):
    """The commit that the forge created has to be exactly the merge that was validated."""
    parents = repo.git("rev-parse", f"{merged}^@").split()
    return parents == [main, head] and repo.git("rev-parse", f"{merged}^{{tree}}") == expected_tree


# --- tests -----------------------------------------------------------------
CHECKS, results = [], []


def check(name):
    def wrap(fn):
        CHECKS.append((name, fn))
        return fn
    return wrap


class Tenant:
    """A tenant repository and the small part of the journal that these rules read."""

    def __init__(self, folder):
        self.repo = Repository(folder / "tenant.git")
        subprocess.run(["git", "init", "-q", "--bare", "-b", "main", str(self.repo.path)], check=True)
        readme = self.repo.git("hash-object", "-w", "--stdin", stdin="One file per app.\n")
        empty = self.repo.git("mktree", stdin="")
        first = self.repo.commit(self.repo.tree_with(empty, "apps/README.md", readme), [], "Start\n", "platform-operator", 1)
        self.repo.git("update-ref", "refs/heads/main", first)
        self.history, self.release, self.count = {}, {}, 0

    def main(self):
        return self.repo.git("rev-parse", "main")

    def request(self, app, kind="update", image="1"):
        self.count += 1
        number = f"00000000-0000-4000-8000-{self.count:012d}"
        resource = ref.load("a-first")
        resource["metadata"]["name"] = app
        resource["spec"]["image"] = resource["spec"]["image"][:-64] + image * 64
        resource["spec"]["release"]["id"] = "rel-" + number
        return {"id": number, "type": kind, "app": app, "resource": resource, "created_at": 1_800_000_000 + self.count,
                "base_release": self.release.get(app) if kind != "create" else None}

    def outside(self, path, text):
        """A change that bypassed the platform."""
        tree = self.repo.tree_with("main", path, self.repo.git("hash-object", "-w", "--stdin", stdin=text))
        self.repo.git("update-ref", "refs/heads/main", self.repo.commit(tree, [self.main()], "Emergency change\n", "on-call", 5))

    def merge(self, operation):
        """What the forge does: a merge commit with main first and the reviewed head second."""
        main, head = self.main(), proposal_commit(self.repo, operation, self.history)
        verdict, tree = check_before_merge(self.repo, operation, head, main, self.history)
        assert verdict == "ok", verdict
        tree_by_git = self.repo.git("merge-tree", "--write-tree", main, head)
        assert tree_by_git == tree, "Git's own merge gives another tree"
        merged = self.repo.commit(tree_by_git, [main, head], "Merge\n", "forge", 1_900_000_000 + self.count)
        self.repo.git("update-ref", "refs/heads/main", merged, main)
        assert check_after_merge(self.repo, merged, head, main, tree)
        release = "rel-" + operation["id"]
        self.history[release], self.release[operation["app"]] = merged, release
        return merged


@check("a retry builds the same commit, on another clone, after main has moved")
def _(folder):
    t = Tenant(folder)
    t.merge(t.request("web", "create"))
    operation = t.request("web", image="2")
    first = proposal_commit(t.repo, operation, t.history)
    t.merge(t.request("other", "create"))
    assert proposal_commit(Repository(folder / "second.git", t.repo.path), operation, t.history) == first
    assert t.merge(operation)


@check("the merge check refuses every proposal that is not the recorded one")
def _(folder):
    t = Tenant(folder)
    t.merge(t.request("web", "create"))
    t.merge(t.request("other", "create"))
    operation, main = t.request("web", image="2"), t.main()
    good = proposal_commit(t.repo, operation, t.history)
    parent = t.repo.git("rev-parse", good + "^")
    blob = t.repo.git("hash-object", "-w", "--stdin", stdin="kind: Secret\n")

    def forged(tree, parents=(parent,)):
        return t.repo.commit(tree, list(parents), t.repo.git("log", "-1", "--format=%B", good) + "\n", BOT, operation["created_at"])
    cases = {
        "another app's file as well": forged(t.repo.tree_with(good, "apps/other.yaml", blob)),
        "a file outside apps": forged(t.repo.tree_with(good, "bootstrap.yaml", blob)),
        "other content": forged(t.repo.tree_with(good, "apps/web.yaml", blob)),
        "a second commit on top": forged(t.repo.git("rev-parse", good + "^{tree}"), [good]),
        "the same change rebased onto main": forged(t.repo.tree_with(main, "apps/web.yaml", t.repo.blob(good, "apps/web.yaml")), [main]),
    }
    for what, head in cases.items():
        assert check_before_merge(t.repo, operation, head, main, t.history)[0] == "proposal_changed", what
    assert check_before_merge(t.repo, operation, good, main, t.history)[0] == "ok"
    return f"{len(cases)} refused"


@check("a base that changed is a conflict, and another app's merge is not")
def _(folder):
    t = Tenant(folder)
    t.merge(t.request("web", "create"))
    waiting = t.request("web", image="2")
    head = proposal_commit(t.repo, waiting, t.history)
    t.merge(t.request("other", "create"))
    assert check_before_merge(t.repo, waiting, head, t.main(), t.history)[0] == "ok"
    t.outside("apps/web.yaml", "changed: outside\n")
    assert check_before_merge(t.repo, waiting, head, t.main(), t.history)[0] == "base_changed"


@check("a change made outside the platform is noticed, and putting the content back clears it")
def _(folder):
    t = Tenant(folder)
    first = t.main()
    assert not changed_outside(t.repo, t.main(), first)
    last = t.merge(t.request("web", "create"))
    before = t.repo.git("show", "main:apps/web.yaml") + "\n"
    assert not changed_outside(t.repo, t.main(), last)
    t.outside("apps/web.yaml", "changed: outside\n")
    assert changed_outside(t.repo, t.main(), last)
    t.outside("apps/web.yaml", before)
    assert t.main() != last and not changed_outside(t.repo, t.main(), last)


@check("a merge commit that differs from the validated one is noticed")
def _(folder):
    t = Tenant(folder)
    t.merge(t.request("web", "create"))
    operation, main = t.request("web", image="2"), t.main()
    head = proposal_commit(t.repo, operation, t.history)
    _verdict, tree = check_before_merge(t.repo, operation, head, main, t.history)
    blob = t.repo.git("hash-object", "-w", "--stdin", stdin="kind: Secret\n")
    extra = t.repo.commit(t.repo.tree_with(tree, "apps/extra.yaml", blob), [main, head], "Merge\n", "forge", 9)
    squashed = t.repo.commit(tree, [main], "Merge\n", "forge", 9)
    late = t.repo.commit(tree, [t.repo.commit(tree, [main], "x\n", "x", 9), head], "Merge\n", "forge", 9)
    good = t.repo.commit(tree, [main, head], "Merge\n", "forge", 9)
    assert [check_after_merge(t.repo, m, head, main, tree) for m in (extra, squashed, late, good)] == [False, False, False, True]


@check("archive removes one file, the directory stays, and the name can be created again")
def _(folder):
    t = Tenant(folder)
    t.merge(t.request("web", "create"))
    t.merge(t.request("web", image="2"))
    t.merge(t.request("web", "archive"))
    assert t.repo.git("ls-tree", "-r", "--name-only", "main") == "apps/README.md"
    t.merge(t.request("web", "create", image="3"))
    assert t.repo.git("ls-tree", "-r", "--name-only", "main").split() == ["apps/README.md", "apps/web.yaml"]


@check("an archive that merged and did not come to its end can be requested again")
def _(folder):
    t = Tenant(folder)
    t.merge(t.request("web", "create"))
    late = t.request("web", "archive")
    t.merge(t.request("web", "archive"))
    t.merge(t.request("other", "create"))                 # to Git, this looks as if web had been renamed
    assert check_before_merge(t.repo, late, proposal_commit(t.repo, late, t.history), t.main(), t.history)[0] == "base_changed"
    before, again = t.repo.git("rev-parse", "main^{tree}"), t.request("web", "archive")
    assert again["base_release"] in t.history and t.repo.blob(t.history[again["base_release"]], "apps/web.yaml") is None
    t.merge(again)
    assert t.repo.git("rev-parse", "main^{tree}") == before


@check("only the newest review of an independent maintainer at the exact head counts")
def _(folder):
    people = {"dev-1": "dana", "dev-2": "dana", "mona-1": "mona", "omar-1": "omar", "guest-1": "guest"}
    maintainers = {"dana", "mona", "omar"}         # dana requests, and is a maintainer too

    def review(account, state="APPROVED", commit="h1", dismissed=False):
        return {"account": account, "state": state, "commit": commit, "dismissed": dismissed}

    def result(*reviews):
        return review_result(reviews, "h1", "dana", people, maintainers)
    assert result() == ("awaiting_review", None)
    assert result(review("mona-1")) == ("approved", "mona")
    assert result(review("dev-1")) == ("approval_not_independent", None)
    assert result(review("dev-2")) == ("approval_not_independent", None)                     # her second account
    assert result(review("guest-1")) == result(review("unknown")) == ("awaiting_review", None)
    assert result(review("mona-1", commit="h0")) == ("awaiting_review", None)                # an earlier head
    assert result(review("mona-1", dismissed=True)) == ("awaiting_review", None)
    assert result(review("mona-1"), review("mona-1", "COMMENT")) == ("approved", "mona")
    assert result(review("mona-1"), review("mona-1", "REQUEST_CHANGES")) == ("rejected", "mona")
    assert result(review("mona-1", "REQUEST_CHANGES"), review("mona-1")) == ("approved", "mona")
    assert result(review("mona-1"), review("omar-1", "REQUEST_CHANGES")) == ("rejected", "omar")
    assert result(review("mona-1"), review("dev-1", "REQUEST_CHANGES")) == ("approved", "mona")  # she withdraws instead


@check("nothing is approved while the requester's own approval stands")
def _(folder):
    people = {"dev-1": "dana", "dev-2": "dana", "mona-1": "mona"}

    def review(account, state="APPROVED", commit="h1", dismissed=False):
        return {"account": account, "state": state, "commit": commit, "dismissed": dismissed}

    def result(*reviews, maintainers=("dana", "mona")):
        return review_result(reviews, "h1", "dana", people, maintainers)
    blocked, approved = ("approval_not_independent", None), ("approved", "mona")
    assert result(review("mona-1"), review("dev-1")) == result(review("dev-1"), review("mona-1")) == blocked
    assert result(review("mona-1"), review("dev-2")) == blocked                                # her second account
    assert result(review("mona-1"), review("dev-1", commit="h0")) == blocked                   # the forge can count it all the same
    assert result(review("mona-1"), review("dev-1"), maintainers=("mona",)) == blocked         # she is only a developer
    assert result(review("mona-1", "REQUEST_CHANGES"), review("dev-1")) == ("rejected", "mona")
    # She takes it back: somebody dismisses it, she deletes it, or the same account asks for changes.
    assert result(review("mona-1"), review("dev-1", dismissed=True)) == approved
    assert result(review("mona-1"), review("dev-1"), review("dev-1", "REQUEST_CHANGES")) == approved
    assert result(review("mona-1"), review("dev-1"), review("dev-2", "REQUEST_CHANGES")) == blocked  # the forge counts each account
    assert result(review("mona-1"), review("dev-1"), review("dev-1", "COMMENT")) == blocked


@check("the fallback merge: a push of the validated commit is refused if main has moved")
def _(folder):
    t = Tenant(folder)
    t.merge(t.request("web", "create"))
    service = Repository(folder / "service.git", t.repo.path)
    operation, main = t.request("web", image="2"), t.main()
    head = proposal_commit(service, operation, t.history)
    _verdict, tree = check_before_merge(service, operation, head, main, t.history)
    merged = service.commit(tree, [main, head], "Merge\n", "merge-service", 9)
    t.merge(t.request("other", "create"))
    push = ["push", "origin", f"--force-with-lease=main:{main}", f"{merged}:refs/heads/main"]
    assert service.git(*push, check=False).returncode, "it overwrote a newer main"
    t.repo.git("update-ref", "refs/heads/main", main)
    assert service.git(*push, check=False).returncode == 0 and t.main() == merged


if __name__ == "__main__":
    os.environ.update(GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_SYSTEM=os.devnull, GIT_TERMINAL_PROMPT="0", LC_ALL="C")
    for name, fn in CHECKS:
        with tempfile.TemporaryDirectory(ignore_cleanup_errors=True) as folder:
            try:
                detail = fn(pathlib.Path(folder))
                results.append(True)
                print(f"pass  {name}" + (f"  ({detail})" if detail else ""))
            except Exception as exc:
                results.append(False)
                print(f"FAIL  {name}: {type(exc).__name__}: {exc}")
    version = subprocess.run(["git", "--version"], capture_output=True, text=True).stdout.strip()
    print(f"{sum(results)} of {len(results)} checks passed with {version}")
    sys.exit(0 if all(results) else 1)
