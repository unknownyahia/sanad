#!/usr/bin/env python3
"""Explores every ordering of the merge, withdrawal, late-worker and crash steps.

    python3 contracts/tests/check_merge_protocol.py [--explain]

Runs one scenario under two designs and checks four properties. Needs only the
Python standard library.

  The first design   A maintainer merges in the forge. The passing status of the
                     checks is stored on the proposal. Nothing checks again at the
                     moment of the merge.
  This design        Only the merge service merges, and merge and withdrawal have to
                     claim the same journal row.

The scenario: a requester who is also a maintainer asks for a change. Workers send
the create call and retry it, and a call can arrive late or never. Both the requester
and an independent maintainer can approve and take the approval back. A second app in
the same repository merges at some point. The requester can withdraw. A merge that has
started lands some time later.

The model assumes what the tests in tests/m0 show on the real forge: in this design no other
identity can merge, a merge that was started ends within a known time, and the forge
refuses a merge that no maintainer approves at the moment when it lands.

One gap stays open, because the forge cannot tell who made the request. While a merge
is running, the independent maintainer can take the approval back and the requester can
approve. It takes both of them, and a merge call usually takes less than four seconds.
"""
import sys
from collections import deque
from typing import NamedTuple


class S(NamedTuple):
    op: str = "PreparingChange"     # journal state of the operation
    sent: bool = False              # a worker has sent the create call at least once
    calls_flying: int = 0           # create calls that may still arrive
    recorded: str = "none"          # the recorded proposal: none, open or closed
    strays: int = 0                 # open proposals the journal did not record
    independent: bool = False       # current approval by an independent maintainer
    own: bool = False               # current approval by the requester
    green: int = -1                 # 2.1: main version the passing status was computed on
    checked: int = -1               # 2.2: main version the merge service validated
    flying: int = -1                # a started merge: the main version that was validated for it
    changed: frozenset = frozenset()   # who has changed an approval since that merge started
    main: int = 0                   # version of main, raised by every merge
    landed: tuple = ()              # how our change reached main: (independent approval then, same main as validated)
    other: bool = False             # the second app has merged
    withdrawn: bool = False
    note: str = ""                  # what 2.1 has read back from the forge


CLOSED = {"Cancelled"}
DONE = {"Cancelled", "Approved"}


def shared_steps(s):
    """Workers, reviewers and the forge behave the same under both revisions."""
    if s.op == "PreparingChange" and s.calls_flying < 2 and not s.withdrawn:
        yield "a worker sends the create call", s._replace(sent=True, calls_flying=s.calls_flying + 1)
    if s.calls_flying:
        yield "a create call is lost", s._replace(calls_flying=s.calls_flying - 1)
        if s.op == "PreparingChange" and s.recorded == "none":
            yield "a create call arrives and the proposal is recorded", s._replace(
                calls_flying=s.calls_flying - 1, recorded="open", op="AwaitingApproval")
        elif s.recorded != "open" and s.strays < 2:
            yield "a create call arrives late and opens another proposal", s._replace(
                calls_flying=s.calls_flying - 1, strays=s.strays + 1)
        else:
            yield "a create call arrives late and the forge refuses the duplicate", s._replace(
                calls_flying=s.calls_flying - 1)
    if s.recorded == "open" and not s.landed:
        def reviewed(who, **approval):
            return s._replace(**approval, changed=s.changed | {who} if s.flying >= 0 else s.changed)
        yield ("the independent approval is taken back" if s.independent else "the independent maintainer approves",
               reviewed("maintainer", independent=not s.independent))
        yield ("the requester takes their own approval back" if s.own else "the requester approves their own change",
               reviewed("requester", own=not s.own))


def start(s, base):
    return s._replace(flying=base, changed=frozenset())


def finish(s):
    """The forge checks its own rule as it merges: one approval by a maintainer, whoever made the request."""
    if s.independent or s.own:
        yield "the merge lands on main", s._replace(flying=-1, main=s.main + 1, landed=(s.independent, s.flying == s.main), recorded="merged")
    yield "the forge refuses the merge", s._replace(flying=-1)


def rules_2_1(s):
    """The maintainer merges in the forge. A passing status is stored and does not expire."""
    yield from shared_steps(s)
    if not s.other:
        yield "the other app merges", s._replace(other=True, main=s.main + 1)
    if s.op == "AwaitingApproval" and s.recorded == "open" and s.independent and s.green != s.main:
        yield "the validator posts a passing status", s._replace(green=s.main)
    if s.recorded == "open" and s.green >= 0 and (s.independent or s.own) and s.flying < 0:
        yield "a maintainer presses merge and the forge's checks pass", start(s, s.green)
    if s.flying >= 0:
        yield from finish(s)
    if s.op in ("PreparingChange", "AwaitingApproval") and not s.withdrawn:
        yield "the requester withdraws", s._replace(withdrawn=True)
    if s.withdrawn and s.op == "AwaitingApproval" and not s.note:
        yield "the platform closes the proposal", s._replace(
            note="closed", recorded="closed" if s.recorded == "open" else s.recorded)
    if s.note == "closed" and s.op == "AwaitingApproval":
        yield "the platform reads main and records the result", s._replace(
            op="Approved" if s.landed else "Cancelled", note="read")
    # L73 and L80: without proof that no create can still arrive, the operation stays open.
    if s.withdrawn and s.op == "PreparingChange" and not s.sent:
        yield "the platform cancels before any forge call", s._replace(op="Cancelled")
    if s.op == "AwaitingApproval" and s.landed and not s.withdrawn:
        yield "the platform sees the merge", s._replace(op="Approved")


def rules_2_2(s):
    """Only the merge service merges. Merge and withdrawal claim the same journal row."""
    yield from shared_steps(s)
    claimed = s.op in ("Merging", "ReconciliationRequired")
    if not s.other and not claimed:
        yield "the other app merges", s._replace(other=True, main=s.main + 1)
    if s.op in ("PreparingChange", "AwaitingApproval"):
        yield "the requester withdraws and the journal closes the operation", s._replace(op="Cancelled", withdrawn=True)
    if s.op == "AwaitingApproval" and s.recorded == "open" and s.independent and not s.own:
        yield "the merge service claims the operation and the repository", s._replace(op="Merging", checked=-1)
    if s.op == "Merging" and s.checked < 0 and s.flying < 0 and not s.landed:
        if s.independent and not s.own and s.recorded == "open":
            yield "it validates and calls the forge", start(s, s.main)._replace(checked=s.main)
        else:
            yield "validation fails and the claim is returned", s._replace(op="AwaitingApproval")
    if s.flying >= 0:
        yield from finish(s)
    if s.op == "Merging" and s.checked >= 0:
        yield "the merge response is lost", s._replace(op="ReconciliationRequired")
        if s.flying < 0:
            yield "the response arrives", s._replace(op="Approved" if s.landed else "AwaitingApproval", checked=-1)
    if s.op == "ReconciliationRequired" and s.flying < 0:   # the merge timeout has passed
        yield "main is read after the timeout", s._replace(op="Approved" if s.landed else "AwaitingApproval", checked=-1)
    if s.strays and s.op in DONE:
        yield "the merge service closes a stray proposal", s._replace(strays=s.strays - 1)


PROPERTIES = {
    "a withdrawn change never reaches main": lambda s: not (s.op in CLOSED and s.landed),
    "a merge without an independent approval needs both people to act while it runs":
        lambda s: not s.landed or s.landed[0] or len(s.changed) == 2,
    "every merge used the version of main that was validated": lambda s: not s.landed or s.landed[1],
}


def explore(rules):
    start, seen, queue, broken = S(), {S(): None}, deque([S()]), {}
    edges = {}
    while queue:
        s = queue.popleft()
        for name, holds in PROPERTIES.items():
            if name not in broken and not holds(s):
                broken[name] = s
        edges[s] = []
        for label, nxt in rules(s):
            edges[s].append(nxt)
            if nxt not in seen:
                seen[nxt] = (s, label)
                queue.append(nxt)
    # Which states can still reach a finished operation?
    back = {s: [] for s in seen}
    for s, nexts in edges.items():
        for n in nexts:
            back[n].append(s)
    alive = {s for s in seen if s.op in DONE}
    queue = deque(alive)
    while queue:
        for prev in back[queue.popleft()]:
            if prev not in alive:
                alive.add(prev)
                queue.append(prev)
    stuck = next((s for s in seen if s not in alive), None)
    if stuck:
        broken["every operation can still finish"] = stuck
    return seen, broken


def trace(seen, s):
    steps = []
    while seen[s]:
        s, label = seen[s]
        steps.append(label)
    return steps[::-1]


def main():
    names = list(PROPERTIES) + ["every operation can still finish"]
    seen, broken = explore(rules_2_2)
    for name in names:
        print(f"{'FAIL' if name in broken else 'pass'}  {name}")
        for n, step in enumerate(trace(seen, broken[name]) if name in broken else [], 1):
            print(f"        {n}. {step}")
    print(f"{len(names) - len(broken)} of {len(names)} properties hold in all {len(seen)} reachable states of this design")

    # The older design is here to show that the model can find these faults.
    old_seen, old_broken = explore(rules_2_1)
    print(f"For comparison, the first design breaks {len(old_broken)} of {len(names)}"
          + ("" if "--explain" in sys.argv else ". Add --explain to see how."))
    if "--explain" in sys.argv:
        for name, state in old_broken.items():
            print(f"  {name}: broken by")
            for n, step in enumerate(trace(old_seen, state), 1):
                print(f"        {n}. {step}")
    return 1 if broken or len(old_broken) != len(names) else 0


if __name__ == "__main__":
    sys.exit(main())
