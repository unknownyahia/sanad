#!/usr/bin/env python3
"""M0-04: main changes only for a current approval by another maintainer at the exact head.

Every case has its own repository and one proposal, so the cases run side by side. The Go
merge service looks at the repository, and then the case checks main, the operation and
the proposal. When something has to happen "just before the merge", the service stands
still at an exact place: after it has claimed the operation, or between its last look and
the call that merges.
"""
import concurrent.futures

import forge
from forge import RUN, Tenant, api, must
from journal import MergeService, database
from lib import ROOT, check, main, until

# guest may write to the repository but is no maintainer. Without a list of maintainers in
# its rule, the forge counts the approval of everybody who may write.
MEMBERS = {"dana": "write", "dana-2": "write", "mona": "write", "omar": "write", "guest": "write", "rita": "admin",
           "git-worker": "read", "merge-service": "write"}
MAINTAINERS = ("dana", "dana-2", "mona", "omar")
LAB, CASES = {}, {}


@check("setup: people, accounts, journal, and the Go merge service")
def _():
    MergeService.build()
    ids = forge.accounts(*MEMBERS)
    j = LAB["journal"] = database("m004")
    # dana makes most requests, has two accounts, and is a maintainer as well.
    LAB["people"] = {name: j.person(name, *(ids[a] for a in accounts)) for name, accounts in
                     {"dana": ["dana", "dana-2"], "mona": ["mona"], "omar": ["omar"], "rita": ["rita"], "guest": ["guest"]}.items()}
    pool = concurrent.futures.ThreadPoolExecutor(5)
    LAB["results"] = {fn: pool.submit(lambda fn=fn, who=who: fn(Case(fn.__name__.replace("_", "-"), who))) for fn, who in CASES.items()}
    return f"{len(CASES)} cases, journal {j.name}"


def case(name, requester="dana"):
    def wrap(fn):
        CASES[fn] = requester
        check(name)(lambda: LAB["results"][fn].result())
        return fn
    return wrap


class Case:
    """One request for a new app, with its proposal, in its own repository."""

    def __init__(self, app, requester):
        who = LAB["people"]
        self.j, self.app, self.t = LAB["journal"], app, Tenant(f"m004-{RUN}-{app}", MEMBERS, MAINTAINERS)
        tenant = self.j.tenant(self.t, developer=[who["dana"], who["guest"]], maintainer=[who["dana"], who["mona"], who["omar"]])
        self.operation = self.j.accept(tenant, app, who[requester])
        self.number, self.head = self.j.prepare(self.t, self.operation)
        self.before = self.t.main()
        assert self.before == self.t.first
        self.service = MergeService(self.j, ROOT / "lab" / "m0" / "merge-service" / f"{RUN}-{app}", tenants=self.t.name)

    def review(self, who, event="APPROVED"):
        return must(self.t.review(who, self.number, event)).json

    def dismiss(self, review):
        must(api("rita", "POST", f"/repos/{self.t.repo}/pulls/{self.number}/reviews/{review['id']}/dismissals", {"message": "wait"}))

    def delete(self, review, who="mona"):
        must(api(who, "DELETE", f"/repos/{self.t.repo}/pulls/{self.number}/reviews/{review['id']}"))

    def look(self, pause=None, act=None):
        return self.service.once(**({"pause": pause, "act": act} if pause else {}))

    def not_merged(self, log, why, state="AwaitingApproval", proposal="open"):
        """main, the operation and the proposal are as expected, and the service gave this reason."""
        now, shown = self.j.state(self.operation), self.t.proposal(self.number)
        said = [str(e.get("reason") or e.get("message") or e["msg"]) for e in log if e.get("operation") == str(self.operation)]
        assert self.t.main() == self.before and not shown["merged"], f"main changed: {log}"
        assert now["state"] == state and now["merge_commit"] is None, (now, log)
        assert shown["state"] == proposal, f"the proposal is {shown['state']}: {log}"      # a closed proposal could never merge
        assert any(why in s for s in said), (why, log)
        return f"{now['state']}: {'; '.join(said)}"

    def merged(self, log):
        merged, now = self.t.fetch(), self.j.state(self.operation)
        assert self.t.local.git("rev-parse", f"{merged}^@").split() == [self.before, self.head], log
        assert self.j.result(self.operation) == "merged" and now["merge_commit"] == merged, (now, log)
        return next(e for e in log if e["msg"] == "merged")

    def same_diff(self):
        return self.t.same_change(self.head)

    def push_head(self, commit):
        """The worker's account pushes another commit to the same proposal."""
        out = self.t.propose(commit, f"op-{self.operation}", "git-worker", "-o", "force-push=true")
        assert out.returncode == 0, out.stderr
        until(lambda: self.t.proposal(self.number)["head"]["sha"] == commit, "the new head", 20, 0.05)

    def reviews(self):
        return must(api("omar", "GET", f"/repos/{self.t.repo}/pulls/{self.number}/reviews")).json

    def replace_head(self, commit):
        self.push_head(commit)
        given = [(r["user"]["login"], r["commit_id"]) for r in self.reviews()]
        assert ("mona", self.head) in given and commit != self.head, f"the forge does not say which commit was reviewed: {given}"


@case("nobody has reviewed")
def no_review(c):
    return c.not_merged(c.look(), "awaiting_review")


@case("the requester approves the proposal that the Git worker opened")
def own_approval(c):
    c.review("dana")
    return c.not_merged(c.look(), "approval_not_independent")


@case("the requester approves from both accounts")
def second_account(c):
    c.review("dana")
    c.review("dana-2")
    return c.not_merged(c.look(), "approval_not_independent")


@case("somebody approves who may write to the repository but is no maintainer")
def guest_approval(c):
    c.review("guest")
    return c.not_merged(c.look(), "awaiting_review")


@case("an approval is withdrawn before the service looks")
def deleted_before(c):
    c.delete(c.review("mona"))
    return c.not_merged(c.look(), "awaiting_review")


@case("an approval is dismissed before the service looks")
def dismissed_before(c):
    c.dismiss(c.review("mona"))
    return c.not_merged(c.look(), "awaiting_review")


@case("the requester approves as well: nothing merges until that approval is gone, and then the maintainer's is enough")
def own_beside_another(c):
    own = c.review("dana")
    c.review("mona")
    blocked = c.not_merged(c.look(), "approval_not_independent")
    c.delete(own, "dana")
    c.merged(c.look())
    return blocked + ", then merged"


@case("the requester approves as well, while the service holds the claim")
def own_after_claim(c):
    c.review("mona")
    return c.not_merged(c.look("after-claim", lambda: c.review("dana")), "approval_not_independent")


@case("an approval is withdrawn while the service holds the claim")
def deleted_after_claim(c):
    review = c.review("mona")
    return c.not_merged(c.look("after-claim", lambda: c.delete(review)), "awaiting_review")


@case("an approval is dismissed while the service holds the claim")
def dismissed_after_claim(c):
    review = c.review("mona")
    return c.not_merged(c.look("after-claim", lambda: c.dismiss(review)), "awaiting_review")


@case("an approval becomes a rejection while the service holds the claim")
def rejected_after_claim(c):
    c.review("mona")
    first = c.not_merged(c.look("after-claim", lambda: c.review("mona", "REQUEST_CHANGES")), "awaiting_review")
    return first + ", and with the next look " + c.not_merged(c.look(), "rejected", "Rejected")


# After the last look only the forge's own rule can still stop a merge.
@case("an approval is withdrawn between the last look and the merge call")
def deleted_last_moment(c):
    review = c.review("mona")
    return c.not_merged(c.look("before-merge", lambda: c.delete(review)), "approvals")


@case("an approval is dismissed between the last look and the merge call")
def dismissed_last_moment(c):
    review = c.review("mona")
    return c.not_merged(c.look("before-merge", lambda: c.dismiss(review)), "approvals")


@case("an approval becomes a rejection between the last look and the merge call")
def rejected_last_moment(c):
    c.review("mona")
    return c.not_merged(c.look("before-merge", lambda: c.review("mona", "REQUEST_CHANGES")), "approvals")


# An approval that does not count must not stand in for the one that disappears.
@case("the same, and the requester has approved as well")
def last_moment_own(c):
    c.review("dana")
    review = c.review("mona")
    log = c.look()                                             # it never comes to the last moment
    first = c.not_merged(log, "approval_not_independent")
    assert not any("start_merge" in e or e.get("after_claim") for e in log), log
    c.dismiss(review)
    return first + ", and without the maintainer's approval " + c.not_merged(c.look(), "approval_not_independent")


@case("the same, and a guest has approved as well")
def last_moment_guest(c):
    c.review("guest")
    review = c.review("mona")
    return c.not_merged(c.look("before-merge", lambda: c.dismiss(review)), "approvals")


@case("the same, and the requester, who is a developer, approves in that moment", requester="guest")
def last_moment_developer(c):
    review = c.review("mona")

    def act():
        c.review("guest")
        c.dismiss(review)
    return c.not_merged(c.look("before-merge", act), "approvals")


@case("the same, and another maintainer has approved an earlier head")
def last_moment_stale(c):
    c.push_head(c.t.new_commit(c.app))
    c.review("omar")
    c.push_head(c.head)
    until(lambda: c.t.proposal(c.number)["mergeable"], "the forge to call it mergeable", 30, 0.05)
    review = c.review("mona")
    shown = {r["user"]["login"]: (r["official"], r["stale"]) for r in c.reviews()}
    assert shown == {"omar": (True, True), "mona": (True, False)}, shown
    return c.not_merged(c.look("before-merge", lambda: c.dismiss(review)), "approvals")


@case("the head changes after the approval, with a different diff")
def head_other_diff(c):
    c.review("mona")
    c.replace_head(c.t.new_commit(c.app))
    return c.not_merged(c.look(), "proposal_changed", proposal="closed")


@case("the head changes after the approval, with the same diff")
def head_same_diff(c):
    c.review("mona")
    c.replace_head(c.same_diff())
    return c.not_merged(c.look(), "proposal_changed", proposal="closed")


@case("the head changes while the service holds the claim, with the same diff")
def head_after_claim(c):
    c.review("mona")
    return c.not_merged(c.look("after-claim", lambda: c.replace_head(c.same_diff())), "proposal_changed")


@case("the head changes between the last look and the merge call, and the new head is approved as well")
def head_last_moment(c):
    c.review("mona")

    def act():
        c.replace_head(c.same_diff())
        c.review("omar")
        # Until the forge has tested the new head for conflicts, it refuses every merge.
        until(lambda: c.t.proposal(c.number)["mergeable"], "the forge to call the new head mergeable", 30, 0.05)
    return c.not_merged(c.look("before-merge", act), "head out of date")


@case("a maintainer requests changes")
def changes_requested(c):
    c.review("mona", "REQUEST_CHANGES")
    return c.not_merged(c.look(), "rejected", "Rejected")


@case("a maintainer requests changes, although another one approves")
def one_of_each(c):
    c.review("omar", "REQUEST_CHANGES")
    c.review("mona")
    first = c.not_merged(c.look(), "rejected", "Rejected")
    c.look()
    assert c.t.proposal(c.number)["state"] == "closed", "the next look left the proposal open"
    return first + ", and the next look closes the proposal"


@case("other accounts post a passing status")
def passing_status(c):
    for who in ("guest", "omar", "git-worker"):
        answer = api(who, "POST", f"/repos/{c.t.repo}/statuses/{c.head}", {"state": "success", "context": "platform/merge-check"})
        assert answer.ok or who == "git-worker", answer
    return c.not_merged(c.look(), "awaiting_review")


@case("another maintainer approves the exact head: this one merges")
def good(c):
    c.review("guest")
    c.review("mona")
    entry = c.merged(c.look())
    files = c.t.local.git("ls-tree", "-r", "--name-only", "main").split()
    assert files == ["apps/README.md", "apps/good.yaml"], files
    return f"{entry['last_look_to_answer_ms']} ms from the start of the last look to the forge's answer"


@case("the known limit: in the moment of the merge the maintainer withdraws, and the requester, a maintainer too, approves")
def known_limit(c):
    review = c.review("mona")

    def act():
        c.delete(review)
        c.review("dana")
    entry = c.merged(c.look("before-merge", act))
    return f"this one merges, because the forge cannot tell who made the request. Both have to act within one merge call, here {entry['call_ms']} ms"


if __name__ == "__main__":
    main()
