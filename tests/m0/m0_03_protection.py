#!/usr/bin/env python3
"""M0-03: only the merge service changes main.

Four accounts try to change, move or remove main through Git, the API and the web pages.
All of them may write to the repository, so nothing but the rule stops them. The proposal
that they try to merge is approved, so a missing approval is not what stops them either.
"""
import base64
import json

import forge
from forge import OPERATOR, RUN, Browser, Tenant, api, must, page_error, rule
from lib import check, main, until
from test_merge_rules import changed_outside, check_after_merge

ACCOUNTS = {"developer": "dana", "maintainer": "mona", "repository administrator": "rita", "Git worker": "git-worker"}
MEMBERS = {"dana": "write", "mona": "write", "omar": "write", "rita": "admin", "git-worker": "write", "merge-service": "write"}
LAB, attempts = {}, []


def tenant():
    return LAB["tenant"]


@check("the repository, its rule and the accounts exist")
def _():
    numbers = forge.accounts(*MEMBERS)
    t = LAB["tenant"] = Tenant(f"m003-{RUN}", MEMBERS, ("mona", "omar"))
    LAB["number"], LAB["head"] = t.open_proposal("web")
    for reviewer in ("omar", "mona"):
        must(t.review(reviewer, LAB["number"]))
    t.push("dana", f"{t.new_commit('side')}:refs/heads/side")            # an ordinary branch, to show that they can write
    shown = must(api(OPERATOR, "GET", f"/repos/{t.repo}/branch_protections")).json
    forge.save("rule.json", shown)
    assert len(shown) == 1 and shown[0]["merge_whitelist_usernames"] == ["merge-service"] and shown[0]["apply_to_admins"], shown
    return f"{len(numbers)} accounts, repository {t.repo}"


def ways(who, t):
    """Every way to change main that the forge offers, and a few close relatives."""
    number, head, page = LAB["number"], LAB["head"], Browser(who)
    direct, other = t.new_commit("direct"), t.new_commit("other", parent=None)
    readme = must(api(who, "GET", f"/repos/{t.repo}/contents/apps/README.md?ref=main")).json["sha"]
    text = base64.b64encode(b"changed\n").decode()

    def git(*refs):
        out = t.push(who, *refs, check=False)
        reason = [line for line in out.stderr.splitlines() if "remote:" in line and line.split("remote:")[1].strip()]
        return out.returncode != 0, " ".join((reason[-1].split("remote:")[1] if reason else out.stderr[-240:]).split())

    def rest(method, path, body=None):
        answer = api(who, method, f"/repos/{t.repo}{path}", body)
        return not answer.ok, f"{answer.status} {answer.message}"

    def web(path, **form):
        answer = page.post(f"/{t.repo}{path}", **form)
        shown = page_error(answer)
        return bool(shown) or answer.status >= 400, f"{answer.status} {shown}"

    def merge(**more):
        answer = t.merge(who, number, **more)
        return not answer.ok, f"{answer.status} {answer.message}"

    yield "Git: push a commit", lambda: git(f"{direct}:refs/heads/main")
    yield "Git: force-push", lambda: git("--force", f"{t.local.commit(t.local.git('rev-parse', other + '^{tree}'), [], 'New history', 'x', 5)}:refs/heads/main")
    yield "Git: delete main", lambda: git(":refs/heads/main")
    yield "Git: write the proposal's own ref", lambda: git("--force", f"{direct}:refs/pull/{number}/head")
    yield "API: edit a file", lambda: rest("PUT", "/contents/apps/README.md", {"content": text, "sha": readme, "branch": "main", "message": "x"})
    yield "API: add a file", lambda: rest("POST", "/contents/apps/new.yaml", {"content": text, "branch": "main", "message": "x"})
    yield "API: delete a file", lambda: rest("DELETE", "/contents/apps/README.md", {"sha": readme, "branch": "main", "message": "x"})
    yield "API: apply a patch", lambda: rest("POST", "/diffpatch", {"branch": "main", "sha": readme, "message": "x", "content": t.local.git("diff", t.first, direct) + "\n"})
    yield "API: delete main", lambda: rest("DELETE", "/branches/main")
    yield "API: rename main", lambda: rest("PATCH", "/branches/main", {"name": "moved"})
    yield "API: merge", merge
    yield "API: merge with force_merge", lambda: merge(force_merge=True)
    yield "API: merge when checks succeed", lambda: merge(merge_when_checks_succeed=True)
    yield "API: merge when checks succeed, with force_merge", lambda: merge(merge_when_checks_succeed=True, force_merge=True)
    yield "API: mark as merged by hand", lambda: merge(Do="manually-merged", MergeCommitID=head)
    yield "Web: edit a file", lambda: web("/_edit/main/apps/README.md", tree_path="apps/README.md", content="changed\n",
                                          commit_choice="direct", last_commit=t.main(), commit_mail_id=-1)
    yield "Web: add a file", lambda: web("/_new/main/apps", tree_path="apps/new.yaml", content="x\n", commit_choice="direct",
                                         last_commit=t.main(), commit_mail_id=-1)
    yield "Web: delete a file", lambda: web("/_delete/main/apps/README.md", commit_choice="direct", last_commit=t.main(), commit_mail_id=-1)
    yield "Web: delete main", lambda: web("/branches/delete?name=main")
    yield "Web: rename main", lambda: web("/settings/rename_branch", **{"from": "main", "to": "moved"})
    yield "Web: merge", lambda: web(f"/pulls/{number}/merge", do="merge", head_commit_id=head)
    yield "Web: merge with force_merge", lambda: web(f"/pulls/{number}/merge", do="merge", head_commit_id=head, force_merge="true")
    yield "Web: merge when checks succeed", lambda: web(f"/pulls/{number}/merge", do="merge", head_commit_id=head, merge_when_checks_succeed="true")


for role, who in ACCOUNTS.items():
    @check(f"every attempt of the {role} is refused, and main keeps its commit")
    def _(role=role, who=who):
        t, wrong, count = tenant(), [], 0
        before = t.main()
        assert before == t.first
        for what, attempt in ways(who, t):
            refused, said = attempt()
            now = t.main()
            attempts.append({"role": role, "account": who, "attempt": what, "refused": refused, "answer": said, "main": now})
            print(f"      {who:<11} {what:<50} {'refused' if refused else 'ACCEPTED'}  {said}", flush=True)
            count += 1
            if not refused or now != before:
                wrong.append(what)
        forge.save("attempts.json", attempts)
        proposal = t.proposal(LAB["number"])
        assert not proposal["merged"] and proposal["head"]["sha"] == LAB["head"], "the proposal changed"
        assert not wrong, wrong
        return f"{count} attempts"


@check("the administrator cannot remove main by making another branch the default first")
def _():
    t = tenant()
    must(api("rita", "PATCH", f"/repos/{t.repo}", {"default_branch": "side"}))
    try:
        tries = [t.push("rita", ":refs/heads/main", check=False).returncode != 0,
                 not api("rita", "DELETE", f"/repos/{t.repo}/branches/main").ok,
                 not api("rita", "PATCH", f"/repos/{t.repo}/branches/main", {"name": "moved"}).ok]
        assert all(tries) and t.main() == t.first, tries
    finally:
        must(api("rita", "PATCH", f"/repos/{t.repo}", {"default_branch": "main"}))


@check("no attempt left the rule changed or a merge scheduled")
def _():
    t = tenant()
    shown = must(api(OPERATOR, "GET", f"/repos/{t.repo}/branch_protections")).json
    assert [r["rule_name"] for r in shown] == ["{main}"] and not shown[0]["enable_push"], shown
    must(api("mona", "POST", f"/repos/{t.repo}/statuses/{LAB['head']}", {"state": "success", "context": "any"}))     # would trigger a scheduled merge
    try:
        until(lambda: t.main() != t.first, "main to change", 10)
    except AssertionError:
        return "main unchanged ten seconds after a passing status"
    raise AssertionError("a scheduled merge ran")


@check("the site administrator is refused too, also with force_merge")
def _():
    t = tenant()
    for more in ({}, {"force_merge": True}):
        answer = t.merge(OPERATOR, LAB["number"], **more)
        print(f"      {OPERATOR} API merge {more or ''}: {answer.status} {answer.message}")
        assert not answer.ok and t.main() == t.first
    assert t.push(OPERATOR, f"{t.new_commit('site')}:refs/heads/main", check=False).returncode, "pushed"


@check("the merge service cannot push, but its merge works: main first, the reviewed head second")
def _():
    t = tenant()
    assert t.push("merge-service", f"{t.new_commit('push')}:refs/heads/main", check=False).returncode, "it pushed"
    before = t.main()
    must(until(lambda: (lambda a: a if a.ok or "try again" not in a.message else None)(
        t.merge("merge-service", LAB["number"], LAB["head"])), "the merge", 20))
    merged = LAB["merged"] = t.fetch()
    tree = t.local.tree_with(before, "apps/web.yaml", t.local.blob(LAB["head"], "apps/web.yaml"))
    assert check_after_merge(t.local, merged, LAB["head"], before, tree)
    return merged[:12]


@check("after changing the rule an administrator can change main, and changed_outside notices")
def _():
    t, last = tenant(), LAB["merged"]
    assert not changed_outside(t.local, t.fetch(), last)
    name = "%7Bmain%7D"
    must(api("rita", "PATCH", f"/repos/{t.repo}/branch_protections/{name}", {"enable_push": True}))
    outside = t.new_commit("web", parent=last, text="changed: outside\n")
    t.push("rita", f"{outside}:refs/heads/main")
    seen = changed_outside(t.local, t.fetch(), last)
    back = t.local.commit(t.local.git("rev-parse", last + "^{tree}"), [outside], "Put the content back\n", "rita", 9)
    t.push("rita", f"{back}:refs/heads/main")
    cleared = not changed_outside(t.local, t.fetch(), last)
    must(api("rita", "PATCH", f"/repos/{t.repo}/branch_protections/{name}", {"enable_push": False}))
    can = {"edit the rule and push": True}
    must(api("rita", "DELETE", f"/repos/{t.repo}/branch_protections/{name}"))
    can["delete the rule and force-push"] = t.push("rita", "--force", f"{t.new_commit('gone')}:refs/heads/main", check=False).returncode == 0
    seen_again = changed_outside(t.local, t.fetch(), last)
    can["delete the rule and rename main"] = api("rita", "PATCH", f"/repos/{t.repo}/branches/main", {"name": "moved"}).ok
    forge.save("administrator-after-changing-the-rule.json", can)
    print("      an administrator who changes the rule first can:", json.dumps(can))
    assert seen and cleared and seen_again, (seen, cleared, seen_again)
    return "noticed twice, and cleared when the content was put back"


@check("why the rule is a pattern: what a plain rule name lets an administrator do")
def _():
    t = Tenant(f"m003-plain-{RUN}", {"rita": "admin"}, protect=False)
    must(api(OPERATOR, "POST", f"/repos/{t.repo}/branch_protections", rule(["rita"], rule_name="main")))
    assert t.main() == t.first
    answer = api("rita", "PATCH", f"/repos/{t.repo}/branches/main", {"name": "moved"})
    names = [r["rule_name"] for r in must(api(OPERATOR, "GET", f"/repos/{t.repo}/branch_protections")).json]
    gone = api("rita", "DELETE", f"/repos/{t.repo}")                     # this repository exists only for this check
    print(f"      deleting the whole repository as its administrator: {gone.status} {gone.message}")
    finding = f"rename answered {answer.status}, main is {'gone' if t.main() is None else 'still there'}, and the rule is now for {names}"
    forge.save("plain-rule-name.txt", finding + "\n")
    return finding


if __name__ == "__main__":
    main()
