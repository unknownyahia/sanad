#!/usr/bin/env python3
"""Package 4.3: the portal, used by people who have no mouse, beside the command line.

    tests/m4/m4_03_portal.py         # needs `make lab`, `make services` and `make controller`, about twelve minutes

A real browser visits a portal of this run, in front of a platform of this run. Whatever people do
there, they do with the keys alone, from the sign-in at Keycloak to the approval in the forge.
tasks.tsv says how many keys each task took. TEST_API moves the API, and the portal is one port
above it.
"""
import http.client
import http.server
import json
import re
import threading
import time
import urllib.parse

from shell import follow, lab, lib, somebody           # first: it makes the other helpers importable
import people
import portal as portals
from browser import Browser
from images import Image
from lab import forge
from lib import check, evidence, until
from portal import HOME, PORT, Visitor, keycloak, task

SHORT = 60                                              # an access token of this portal ends after a minute, so every session is renewed many times
compared = set()


def raw(method, path, form=None, cookie="", **headers):
    """A request past the browser. Returns the status, the headers and the page."""
    line = http.client.HTTPConnection("localhost", PORT, timeout=30)
    body = urllib.parse.urlencode(form) if form is not None else None
    line.request(method, path, body, {"Cookie": cookie, **({"Content-Type": "application/x-www-form-urlencoded"} if form is not None else {}), **{k.replace("_", "-"): v for k, v in headers.items()}})
    answer = line.getresponse()
    page = answer.read().decode()
    line.close()
    return answer.status, dict(answer.getheaders()), page


def same(who, terminal, tenant):
    """Reads the apps and the requests of a tenant in both clients, and compares them. They change all the time, so it reads
    them again if they were not the same. Returns the states of the apps by their names."""
    def page():
        who.visit(f"/tenants/{tenant.name}")
        apps = {row["App"]: (row["Health"], row["Pods available"]) for row in who.table("Apps")}
        who.visit(f"/tenants/{tenant.name}/operations")
        return apps, [(row["Request"], row["State"].split(" Review ")[0], row["By"]) for row in who.table("Operations")]

    def command():
        named = lambda a: a["name"] + ("" if a["lifecycleState"] == "active" else f" ({a['lifecycleState']})")
        pods = lambda h: f"{h['replicas']['available']} of {h['replicas']['desired']}" if "replicas" in h else "unknown"
        apps = {named(a): (a["health"], pods(a["health"])) for a in terminal.sanad("app", "list", "--tenant", tenant.name)["items"]}
        return apps, [(f"{o['type']} {o['application']}", f"{o['state']} {o['message']}", o["requestedBy"]) for o in terminal.sanad("operation", "list", "--tenant", tenant.name)["items"]]

    def equal():
        nonlocal shown, said
        shown, said = page(), command()
        apps = {name: (health.split()[0], pods) for name, (health, pods) in shown[0].items()}
        return apps == {name: (health["status"], pods) for name, (health, pods) in said[0].items()} and shown[1] == said[1]
    shown = said = None
    try:
        until(equal, "both clients to say the same", 20, 0.2)
    except AssertionError:
        raise AssertionError(f"the portal shows {shown}, and sanad says {said}") from None
    compared.update(("app", health["status"]) for health, _ in said[0].values())
    compared.update(("request", state.split()[0]) for _, state, _ in said[1])
    evidence("compared.json").write_text(json.dumps(sorted(compared)))
    return {name: health["status"] for name, (health, _) in said[0].items()}


@check("somebody signs in with the keys alone and sees their own tenants only, and the browser never gets a token")
def _():
    global platform, alpha, beta, portal, chromium, dana, mona, rita, sanad, image
    lab.build("sanad", "portal")
    platform = lab.Platform("m4_03")
    alpha, beta = platform.tenant("po-alpha"), platform.tenant("po-beta", developers=("omar",), maintainers=("rita", "mona"))
    platform.start()
    portal = portals.start(platform, SHORT)
    image = {name: Image(name, like=like) for name, like in (("web", "a"), ("web-2", "b"), ("shop", "a"), ("late", "a"), ("extra", "a"))}
    sanad = {name: somebody(platform, name, tenant) for name, tenant in (("dana", alpha), ("mona", alpha), ("omar", beta))}
    for who in sanad.values():
        who.login()

    chromium = Browser()
    dana, mona, rita = (Visitor(chromium, name) for name in ("dana", "mona", "rita"))
    with task("sign in", dana):
        assert dana.enter() == f"/tenants/{alpha.name}", dana.at                # there is only one
    assert "This tenant has no app yet." in dana.text() and "Signed in as dana" in dana.text("header")
    mona.enter()
    assert mona.text("main ul") == f"{alpha.name} Your roles: maintainer {beta.name} Your roles: maintainer", mona.text("main")
    rita.enter()

    [kept] = [c for c in dana.call("Network.getCookies", urls=[HOME])["cookies"]]
    assert (kept["name"], kept["httpOnly"], kept["sameSite"], kept["session"]) == ("sanad", True, "Lax", True), {k: v for k, v in kept.items() if k != "value"}
    assert dana.js("document.cookie + localStorage.length + sessionStorage.length") == "00"
    seen = " ".join([dana.js("document.documentElement.outerHTML"), *dana.asked, kept["value"]])
    assert not re.search(r"eyJ[\w-]+\.[\w-]+\.[\w-]*", seen), "a token got into the browser"
    outside = {urllib.parse.urlsplit(address).netloc for address in dana.asked} - {f"localhost:{PORT}", "127.0.0.1:8080"}
    assert not outside, outside
    return chromium.version


@check("a new app: each mistake is explained at its field, the preview changes nothing, and the request leads to the review")
def _():
    global first
    with task("ask for a new app, with two mistakes on the way", dana):
        dana.follow("Request a new app", "link")
        dana.fill(Name="web", Image="localhost:5001/approved/fixture:latest", Port="80", Memory_for_each_Pod="16Mi", Most_memory_for_each_Pod="32Mi")
        dana.follow("Show the preview", "button")
        assert dana.title.startswith("Error: ") and dana.focused()[0] == "alert" and "There are 2 mistakes" in dana.text(".mistakes"), dana.text("main")[:300]
        for label, right, back in (("Image", image["web"].reference, False), ("Port", "8080", True)):
            dana.tab(f"{label}: …", "link", back=back)
            dana.press("Enter")                                                 # a link to the field itself
            assert dana.focused() == ("textbox", label) and dana.js("document.activeElement.getAttribute('aria-invalid')") == "true", dana.focused()
            assert dana.js("document.activeElement.getAttribute('aria-describedby').split(' ').every((id) => document.getElementById(id).innerText.length > 10)")
            dana.write(right)
        dana.follow("Show the preview", "button")
        assert dana.title == "Check the new app web - Sanad" and "Nothing was requested" in dana.text("main"), dana.title
        planned = {row["Setting"]: row["Value"] for row in dana.table("Values")}
        assert planned["Image"] == image["web"].reference and planned["Path that says a Pod can take requests"] == "/ready" and planned["Number of Pods"] == "2", planned
        assert "3 Pods, 300 millicores and 48 MiB. That fits into the tenant's quota." in dana.text("main")
        assert platform.operator("SELECT count(*) FROM platform.operations") == [(0,)]
        dana.picture("1-preview")
        dana.follow("Request this app", "button")
    first = dana.at.removeprefix("/operations/")
    until(lambda: dana.state == "AwaitingApproval", "the proposal, without a key", 30, 0.1)
    review = alpha.operation(first)["reviewUrl"]
    assert f"Send this link to a maintainer: {review}" in dana.text("main") and review.endswith(f"/{alpha.forge.repo}/pulls/1"), review
    assert platform.operator("SELECT id::text, spec ->> 'image' FROM platform.operations") == [(first, image["web"].reference)]
    dana.picture("2-request")


@check("a maintainer follows the link and approves in the forge with the keys, and the requester's page goes on to Ready by itself")
def _():
    dana.tab("web", "link")                                                     # the focus has to stay there while the page changes
    dana.tab("web", "link")
    where, heard = dana.js("document.activeElement.closest('[data-part]')?.dataset.part ?? 'above'"), []
    with task("review and approve a request in the forge", mona):
        mona.follow(alpha.name, "link")
        proposal = mona.approves("Review create web in the forge")
    assert proposal == alpha.operation(first)["reviewUrl"], proposal

    def ready():
        if dana.news not in heard:
            heard.append(dana.news)
        return dana.state == "Ready"
    until(ready, "Ready, without a key", 120, 0.05)
    until(lambda: dana.news.startswith("New: Ready"), "the last news", 10, 0.05)
    assert dana.focused() == ("link", "web") and where == "facts", (dana.focused(), where)
    said = [h.split()[1] for h in heard if h.startswith("New: ")]
    assert "Syncing" in said and set(said) <= {"AwaitingApproval", "Merging", "Approved", "Syncing", "Progressing", "Ready"}, heard
    # Everything below the state has followed as well.
    steps = [row["State"] for row in reversed(dana.table("Steps"))]
    assert steps == [to for to, in platform.operator("SELECT to_state FROM platform.operation_events WHERE operation_id = %s ORDER BY sequence", first)], steps
    assert "Withdraw" not in dana.text() and "Stop looking for news" not in dana.text() and "Approved by mona" in dana.text(), dana.text("main")
    dana.follow("web", "link")
    assert dana.state == "Ready" and dana.facts()["Pods"] == "2 of 2 available" and re.match(r"(just now|\d+ seconds ago) \(", dana.facts()["Last seen"]), dana.facts()
    # The five rings name everybody who has passed the release on, and lead to where that is written down.
    chain, merge = dana.text(".chain.good"), alpha.operation(first)["mergeCommit"]
    assert re.fullmatch(rf"Requested dana \S+ Request {first} \(done\) Approved mona \S+ Proposal 1 \(done\) Merged into main \S+ Commit {merge[:8]} \(done\) "
                        rf"Rolled out to the cluster \S+ Release rel-{first} \(done\) Running 2 of 2 Pods verified \S+ \(done\)", chain), chain
    assert "All 2 Pods run the release that mona approved." in dana.text('[data-part="live"]'), dana.text("main")[:300]
    assert dana.js("[...document.querySelectorAll('.chain a')].map((a) => a.href)") == [f"{HOME}/operations/{first}", proposal, proposal.replace("/pulls/1", f"/commit/{merge}"), f"{HOME}/tenants/{alpha.name}/apps/web/history"]
    dana.picture("2b-chain")
    return " → ".join(said)


@check("a change shows only what differs, and no second one can begin meanwhile")
def _():
    with task("ask for a change of three values", dana):
        dana.follow("Change it", "link")
        assert dana.js("document.getElementById('image').value") == image["web"].reference
        dana.fill(Image=image["web-2"].reference, Number_of_Pods="3", Variable_1="COLOUR", Value_1="green")
        dana.follow("Show the preview", "button")
        [one, two, three] = dana.table("Changes")
        assert (one["Setting"], one["Now"], one["After the change"]) == ("Image", image["web"].reference, image["web-2"].reference), one
        assert (two, three) == ({"Setting": "Number of Pods", "Now": "2", "After the change": "3"}, {"Setting": "Variable COLOUR", "Now": "none", "After the change": "green"}), (two, three)
        dana.picture("3-change")
        dana.follow("Request this change", "button")
    change = dana.at.removeprefix("/operations/")
    dana.visit(f"/tenants/{alpha.name}/apps/web")
    assert "No other request can begin before the open one has ended." in dana.text() and "Open request: update" in dana.text() and "Change it" not in dana.text()
    # Somebody else has had the form open since before.
    dana.visit(f"/tenants/{alpha.name}/apps/web/change")
    dana.follow("Show the preview", "button")
    dana.follow("Request this change", "button")
    assert dana.title.startswith("Another operation of this app is open"), dana.title
    dana.follow("Look at the operation that is in the way", "link")
    assert dana.at == f"/operations/{change}"
    alpha.approve(change)
    until(lambda: dana.state == "Ready", "the change", 120, 0.2)
    dana.visit(f"/tenants/{alpha.name}/apps/web")
    assert dana.facts()["Pods"] == "3 of 3 available" and {"Setting": "Variable COLOUR", "Value": "green"} in dana.table("Values")
    # A new app cannot have the name of this one. The form says so, and nobody has to send a request to learn it.
    dana.visit(f"/tenants/{alpha.name}/new")
    dana.fill(Name="web", Image=image["extra"].reference)
    dana.follow("Show the preview", "button")
    assert "There is one mistake Name: There is an app with the name web already." in dana.text(".mistakes"), dana.text("main")[:300]
    dana.visit(f"/tenants/{alpha.name}/apps/web")


@check("a release that never becomes ready: the page says so, a maintainer ends the waiting, and a rollback brings the old one back")
def _():
    dana.follow("Change it", "link")
    dana.fill(Variable_2="FIXTURE_READY", Value_2="false")
    dana.follow("Show the preview", "button")
    dana.follow("Request this change", "button")
    bad = dana.at.removeprefix("/operations/")
    alpha.approve(bad)
    until(lambda: dana.state == "Progressing", "the rollout", 120, 0.2)
    assert "Stop waiting" not in dana.text(), "only a maintainer can end it now"
    with task("end the waiting for a release that never becomes ready", mona):
        mona.visit(f"/operations/{bad}")
        mona.follow("Stop waiting for this release", "button")
        assert mona.focused()[0] == "alert" and "Reason: It is missing." in mona.text(".mistakes"), mona.text("main")[:300]
        mona.tab("Reason", "textbox")
        mona.write("It never becomes ready")
        mona.follow("Stop waiting for this release", "button")
    until(lambda: dana.state == "Degraded", "the end, on the requester's page", 60, 0.1)
    same(dana, sanad["dana"], alpha)
    dana.visit(f"/operations/{bad}")
    with task("roll back after a failed release", dana):
        dana.follow("an earlier release", "link")
        history = dana.table("Releases")
        assert [(r["State"], r["Rollback"].split()[0]) for r in history] == [("Degraded", "not"), ("Ready", "Roll"), ("Ready", "Roll")], history
        dana.picture("4-releases")
        dana.follow(f"Roll back to {history[1]['Release']}", "link")
        now, then = dana.table("The two releases")
        assert (now["Release"], then["Release"]) == (history[0]["Release"], history[1]["Release"]), (now, then)
        dana.follow("Request the rollback of web", "button")
    back = dana.at.removeprefix("/operations/")
    alpha.approve(back)
    until(lambda: dana.state == "Ready", "the rollback", 120, 0.2)
    dana.visit(f"/tenants/{alpha.name}/apps/web")
    assert "Variable FIXTURE_READY" not in dana.text() and {"Setting": "Variable COLOUR", "Value": "green"} in dana.table("Values")


@check("every state is the same word in both clients, and what nobody knows never looks healthy")
def _():
    global never
    omar = Visitor(chromium, "omar")
    omar.enter()
    never, waits = alpha.create("never", image["extra"], FIXTURE_READY="false"), alpha.create("waits", image["extra"])
    alpha.approve(never)
    alpha.reach(never, "Progressing")
    # The namespace of the other tenant has room for one Pod only, although the journal promises more.
    beta.room(1)
    room = beta.create("shop", image["shop"])
    beta.approve(room)
    beta.reach(room, "Blocked", "quota_exceeded")
    alpha.reach(waits, "AwaitingApproval")
    platform.git_worker.stop()
    late = beta.create("late", image["late"])
    beta.health("shop", "Blocked", "quota_exceeded")
    assert same(dana, sanad["dana"], alpha) == {"web": "Ready", "never": "Progressing", "waits (pending)": "Unknown"}
    assert same(omar, sanad["omar"], beta) == {"shop": "Blocked", "late (pending)": "Unknown"}

    # One page each: every value, and who has to act.
    for who, tenant, app, operation in ((dana, alpha, "web", first), (dana, alpha, "never", never), (omar, beta, "shop", room), (omar, beta, "late", late)):
        def equal():
            nonlocal shown, said
            who.visit(f"/tenants/{tenant.name}/apps/{app}")
            facts, lead = who.facts(), who.text('[data-part="live"] .say')
            shown = who.state, facts["Wanted release"].split()[0], facts["Release that serves"].split()[0], facts["Life of the app"], facts["Pods"].removesuffix(" available")
            said = sanad[who.name].sanad("app", "status", "--name", app, "--tenant", tenant.name)
            health = said["health"]
            count = f"{health['replicas']['available']} of {health['replicas']['desired']}" if "replicas" in health else "unknown"
            assert "reason" not in health or "Next step:" in lead, lead
            return shown == (health["status"], said.get("desiredRelease", "none"), said.get("servingRelease", "none"), said["lifecycleState"], count)
        shown = said = None
        until(equal, f"both clients to say the same about {app}", 20, 0.2)

        def equal_too():
            nonlocal shown, said
            who.visit(f"/operations/{operation}")
            said = sanad[who.name].sanad("operation", "get", operation)
            shown = who.state, who.facts().get("Reason"), [row["State"] for row in reversed(who.table("Steps"))]
            text = who.text('[data-part="live"]')
            return shown == (said["state"], said.get("reason"), [e["toState"] for e in said["events"]]) and said["message"] in text and said["nextAction"] in text
        until(equal_too, f"both clients to say the same about {operation}", 20, 0.2)

    # Then nobody knows what the cluster has, because Argo CD stands still.
    alpha.pause()
    beta.pause()
    omar.visit(f"/tenants/{beta.name}/apps/shop")
    until(lambda: omar.state == "Unknown", "the page to say that nobody knows", 60, 0.2)
    assert "It was Blocked when it was last seen." in omar.text() and omar.js("document.querySelector('[data-part=live] .state').className") == "state unknown", omar.text("main")[:400]
    assert not omar.js("document.querySelectorAll('.chain.good').length") and "Pods run the" not in omar.text(), omar.text("main")[:400]
    omar.picture("5-unknown")
    assert set(same(dana, sanad["dana"], alpha).values()) == {"Unknown"}
    dana.visit(f"/tenants/{alpha.name}")
    assert not dana.js("document.querySelectorAll('.state.good, .way .proven').length"), "something looks healthy"
    until(lambda: beta.operation(room)["state"] == alpha.operation(never)["state"] == "ObservationUnknown", "the open requests to say the same", 60, 0.5)
    same(dana, sanad["dana"], alpha), same(omar, sanad["omar"], beta)
    alpha.pause(False)
    beta.pause(False)
    alpha.health("web", "Ready")

    platform.git_worker.start()
    beta.room(30)
    beta.reach(room, "Ready")
    with task("withdraw a request", dana):
        dana.visit(f"/operations/{waits}")
        dana.tab("Reason", "textbox")
        dana.write("Nobody needs it")
        dana.follow("Withdraw the request", "button")
    assert dana.state == "Cancelled", dana.state
    lab.Person("mona").call("POST", f"/v1/operations/{never}/close", {"comment": "It never becomes ready"})
    alpha.reach(never, "Degraded")
    same(dana, sanad["dana"], alpha)


@check("an app is removed and its name set free: the name has to be typed, and no other app notices")
def _():
    others = {p["metadata"]["uid"] for p in alpha.pods("web")}
    with task("ask for the removal of an app", rita):
        rita.visit(f"/tenants/{alpha.name}/apps/never")
        rita.follow("Decommission it", "link")
        assert "This stops never in" in rita.text("main") and "no other app is touched" in rita.text("main"), rita.text("main")
        rita.tab("Name of the app", "textbox")
        rita.write("web")
        rita.follow("Request the removal of never", "button")
        assert rita.focused()[0] == "alert" and "Name of the app:" in rita.text(".mistakes"), rita.text("main")[:300]
        rita.tab("Name of the app", "textbox")
        rita.write("never")
        rita.picture("6-removal")
        rita.follow("Request the removal of never", "button")
    gone = rita.at.removeprefix("/operations/")
    alpha.approve(gone)                                                         # mona does, because rita cannot approve this one
    until(lambda: rita.state == "Deleted", "the removal", 120, 0.2)
    assert same(dana, sanad["dana"], alpha)["never (retired)"] == "Deleted"
    with task("set the name of a removed app free", rita):
        rita.follow("never", "link")
        rita.follow("Archive it", "link")
        rita.tab("Name of the app", "textbox")
        rita.write("never")
        rita.follow("Request the end of never", "button")
    archive = rita.at.removeprefix("/operations/")
    alpha.approve(archive)
    until(lambda: rita.state == "Archived", "the end", 240, 0.5)
    rita.follow("never", "link")
    assert "The app is archived, and its name is free for a new one." in rita.text("main"), rita.text("main")[:600]
    assert not [name for name in same(dana, sanad["dana"], alpha) if name.startswith("never")], "an app whose life has ended is still in the lists"
    assert {p["metadata"]["uid"] for p in alpha.pods("web")} == others and "never" not in alpha.kubectl("get", "applications.sanad.internal", "-o", "name")
    wanted = {("app", s) for s in ("Ready", "Progressing", "Blocked", "Degraded", "Unknown", "Deleted")} | {("request", s) for s in (
        "Accepted", "AwaitingApproval", "Progressing", "Ready", "Blocked", "Degraded", "Cancelled", "ObservationUnknown", "Deleted", "Archived")}
    assert wanted <= compared, wanted - compared
    return f"{len(compared)} states were the same in both clients during this run"


@check("nobody sees or changes another tenant, and it looks the same as one that does not exist")
def _():
    theirs = beta.operation(platform.operator("SELECT id::text FROM platform.operations WHERE tenant_id = %s LIMIT 1", beta.id)[0][0])["id"]
    dana.visit(f"/tenants/{alpha.name}/new")
    counts = lambda: platform.operator("SELECT (SELECT count(*) FROM platform.operations), (SELECT count(*) FROM platform.operation_events), (SELECT count(*) FROM platform.operator_events)")
    word, cookie, before = dana.hidden("token"), dana.cookie, counts()
    paths = ["", "/new", "/apps/shop", "/apps/shop/history", "/apps/shop/change", "/apps/shop/rollback?to=rel-1", "/apps/shop/decommission", "/apps/shop/archive", "/operations", "/operations?application=shop", "/audit"]
    looks = lambda page, *names: re.sub(r"correlation ID .*?</span>", "", re.sub("|".join(map(re.escape, names)), "X", page))
    for path in paths:
        real, invented = (raw("GET", f"/tenants/{name}{path}", cookie=cookie) for name in (beta.name, "po-nobody"))
        time.sleep(0.3)                                                         # nobody may ask the API more than 20 times a second for long
        assert real[0] == invented[0] == 404 and looks(real[2], beta.name) == looks(invented[2], "po-nobody"), (path, real[0], invented[0])
    assert raw("GET", f"/operations/{theirs}", cookie=cookie)[0] == raw("GET", f"/operations/{lab.uuid7()}", cookie=cookie)[0] == 404
    spec = json.dumps(lab.wanted(image["late"]))
    once = {"token": word, "key": str(lab.uuid7()), "epoch": lab.Person("dana").call("GET", "/v1/platform")[1]["recoveryEpoch"], "base": beta.app("shop")["desiredRelease"]}
    for path, form in ((f"/tenants/{beta.name}/request", {**once, "kind": "create", "name": "mine", "spec": spec}), (f"/tenants/{beta.name}/request", {**once, "kind": "update", "name": "shop", "spec": spec}),
                       (f"/tenants/{beta.name}/request", {**once, "kind": "decommission", "name": "shop", "confirm": "shop"}), (f"/tenants/{beta.name}/new", {**once, "name": "mine", "image": image["late"].reference}),
                       (f"/operations/{theirs}/close", {**once, "comment": "x"})):
        status, _, page = raw("POST", path, form, cookie, Origin=HOME)
        time.sleep(0.3)
        assert status == 404, (path, form.get("kind"), status, page[-600:])
    for path in ("/admin", "/admin/tenants", "/admin/images", "/admin/record"):
        assert raw("GET", path, cookie=cookie)[0] == 403, path
    for path, form in (("/admin", {"mode": "restricted", "comment": "x"}), (f"/admin/tenants/{alpha.name}/quota", {"pods": "99", "cpu": "9", "memory": "9Gi"}), ("/admin/images", {"image": image["web"].reference, "confirm": image["web"].digest[:12], "comment": "x"})):
        assert raw("POST", path, {"token": word, **form}, cookie, Origin=HOME)[0] == 403, path
    assert counts() == before
    return f"{len(paths) + 5} pages and 8 forms"


@check("a form that comes from another page changes nothing, from another site or from another port of this computer")
def _():
    waits = alpha.create("waits", image["extra"])
    alpha.reach(waits, "AwaitingApproval")
    target, form = f"/operations/{waits}/close", {"comment": "from elsewhere"}

    class Trap(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            self.send_response(200)
            self.send_header("Content-Type", "text/html")
            self.end_headers()
            self.wfile.write(f'<body onload="document.forms[0].submit()"><form method="post" action="{HOME}{target}"><input name="comment" value="x"></form>'.encode())

        def log_message(self, *_):
            pass
    trap = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Trap)
    threading.Thread(target=trap.serve_forever, daemon=True).start()
    for host in ("127.0.0.1", "localhost"):                                     # another site, and another port of the same one
        dana.call("Page.navigate", url=f"http://{host}:{trap.server_port}/")
        until(lambda: dana.title == "This request came from another page - Sanad", "the refusal", 20, 0.1)
    cookie = dana.cookie
    dana.visit(f"/operations/{waits}")
    word = dana.hidden("token")
    mona.visit("/")
    for what, status in ((dict(form={**form, "token": word}, cookie=""), 401), (dict(form=form, cookie=cookie, Origin=HOME), 403), (dict(form={**form, "token": mona.js("document.querySelector('[name=token]').value")}, cookie=cookie, Origin=HOME), 403),
                         (dict(form={**form, "token": word}, cookie=cookie, Origin="http://sanad.example"), 403), (dict(form={**form, "token": word}, cookie=cookie, Sec_Fetch_Site="same-site"), 403),
                         (dict(form={**form, "token": word}, cookie=cookie, Host="sanad.example"), 403)):
        found = raw("POST", target, **what)
        assert found[0] == status, (status, found[0], sorted(what))
    assert alpha.operation(waits)["state"] == "AwaitingApproval"
    head = raw("GET", "/signed-out")[1]
    assert "frame-ancestors 'none'" in head["Content-Security-Policy"] and "script-src 'self'" in head["Content-Security-Policy"] and head["Cache-Control"] == "no-store", head
    assert raw("GET", "/", Host="sanad.example")[1]["Location"] == HOME + "/"
    dana.tab("Reason", "textbox")                                               # the same form, from the right page
    dana.write("It was only bait")
    dana.follow("Withdraw the request", "button")
    assert dana.state == "Cancelled"


@check("a role that is taken away is gone at the next click, a closed account when its token ends, and a session when its person signs out")
def _():
    name = f"po-{forge.RUN}"                                                    # nobody else needs this person
    people.create(name, people.administrator())
    account = people.subject(name)
    lab.atexit.register(lambda: (keycloak("DELETE", f"/users/{account}"), (people.SECRETS / "keycloak" / name).unlink()))
    [(who,)] = platform.operator("INSERT INTO platform.principals (issuer, subject, name) VALUES (%s, %s, %s) RETURNING id", people.ISSUER, account, name)
    role = lambda: platform.operator("INSERT INTO platform.memberships VALUES (%s, %s, 'developer')", alpha.id, who)
    role()
    guest = Visitor(chromium, name)
    assert guest.enter() == f"/tenants/{alpha.name}"
    guest.follow("Request a new app", "link")
    platform.operator("DELETE FROM platform.memberships WHERE principal_id = %s", who)
    guest.fill(Name="mine", Image=image["extra"].reference)
    guest.follow("Show the preview", "button")
    assert "Nothing was requested" not in guest.text() and guest.js("document.querySelectorAll('form').length") == 1, guest.text()      # only the one to sign out
    guest.visit("/")
    assert "The platform knows no tenant of this account yet." in guest.text("main"), guest.text("main")
    role()
    guest.visit(f"/tenants/{alpha.name}/apps/web")
    assert guest.state == "Ready"

    keycloak("PUT", f"/users/{account}", {**keycloak("GET", f"/users/{account}"), "enabled": False})
    closed = time.monotonic()
    until(lambda: "Your session has ended" in guest.news, "the open page to say that the session is over", SHORT + 15, 0.1)
    took = time.monotonic() - closed
    guest.visit("/")
    assert "/realms/sanad/" in guest.js("location.pathname"), "somebody without an account is still in"

    cookie = rita.cookie
    assert raw("GET", f"/tenants/{alpha.name}", cookie=cookie)[0] == 200
    rita.follow("Sign out", "button")
    assert "Your session has ended, here and at the sign-in service." in rita.text("main"), rita.text("main")
    assert raw("GET", f"/tenants/{alpha.name}", cookie=cookie)[1]["Location"].startswith("/sign-in"), "the old cookie still works"
    rita.visit("/")
    assert rita.focused()[1] in ("Username or email", "Password") or "Username or email" in rita.text(), rita.text()[:200]
    assert took <= SHORT + 5, took
    return f"the closed account was out after {took:.0f} s, with tokens that last {SHORT} s"


@check("nothing pretends while the platform is away, and a request whose answer got lost can be sent again without doing it twice")
def _():
    dana.visit(f"/tenants/{alpha.name}/apps/web")
    assert dana.state == "Ready"
    platform.api.stop()
    until(lambda: "this page can be old" in dana.news, "the page to say that it is old", 20, 0.1)
    dana.visit(f"/tenants/{alpha.name}/apps/web")
    assert dana.title == "The platform does not answer - Sanad" and not dana.js("document.querySelectorAll('.state').length"), dana.text("main")
    dana.picture("7-away")
    platform.api.start()
    until(lambda: lab.call("GET", "/readyz")[0] == 200, "the API", 30, 0.1)

    between = lab.loses_answers()
    portal.stop()
    portal.start(api=f"http://127.0.0.1:{between.server_port}")
    portals.answers()
    dana.visit(f"/tenants/{alpha.name}/new")                                    # Keycloak still knows dana, so nobody types a password
    dana.fill(Name="twice", Image=image["extra"].reference)
    dana.follow("Show the preview", "button")
    lab.Loses.left = 9
    dana.follow("Request this app", "button")
    lab.Loses.left = 0
    assert dana.title.startswith("Nobody can say whether the request has arrived"), dana.title
    arrived = platform.operator("SELECT id::text FROM platform.operations WHERE app_name = 'twice'")
    dana.follow("Send the same request again", "button")
    assert arrived == [(dana.at.removeprefix("/operations/"),)] == platform.operator("SELECT id::text FROM platform.operations WHERE app_name = 'twice'"), (arrived, dana.at)
    assert len({key for key, _ in lab.Loses.keys if key}) == 1, "it was asked for with two keys"
    portal.stop()
    portal.start()
    portals.answers()


@check("an administrator pauses the platform, changes a quota, writes down a tenant and revokes an image, and sanad shows the same")
def _():
    global vera
    people.create("vera", people.administrator())
    sanad["vera"] = somebody(platform, "vera", alpha)
    sanad["vera"].login()
    vera = Visitor(chromium, "vera")
    vera.enter()
    assert vera.at == "/" and "Administration" not in vera.text("header")
    follow('make administrators NAMES="vera"', sanad["vera"])
    vera = Visitor(chromium, "vera")
    vera.enter()
    dana.visit(f"/tenants/{alpha.name}/new")
    dana.fill(Name="later", Image=image["extra"].reference)
    dana.follow("Show the preview", "button")                                   # somebody is in the middle of a request
    with task("pause all new work", vera):
        vera.follow("Administration", "link")
        vera.follow("Pause all new work", "button")
        assert "Reason: It is missing." in vera.text(".mistakes"), vera.text("main")[:300]
        vera.tab("Reason", "textbox")
        vera.write("The forge gets a new disk")
        vera.follow("Pause all new work", "button")
    now = sanad["vera"].sanad("admin", "status")
    assert (now["mode"], now["comment"]) == ("restricted", "The forge gets a new disk") and "The forge gets a new disk" in vera.text("main"), now
    dana.follow("Request this app", "button")
    assert dana.title.startswith("New work is paused") and "Restricted: the operator has paused all new work." in dana.text("header"), dana.text()[:500]
    with task("open the platform again", vera):
        vera.tab("Reason", "textbox")
        vera.write("The new disk is in")
        vera.follow("Open the platform", "button")
    assert sanad["vera"].sanad("admin", "status")["mode"] == "open" and "Open: the platform takes new requests." in vera.text("main")

    with task("change a quota", vera):
        vera.follow("Tenants and quotas", "link")
        vera.follow(f"Change the quota of {beta.name}", "link")
        vera.fill(Pods="12", CPU="2", Memory="4Gi")
        vera.follow("Set this quota", "button")
    in_force = lambda: beta.kubectl("get", "resourcequota", "tenant-quota", "-o", "jsonpath={.spec.hard.pods} {.spec.hard.requests\\.cpu}") == "12 2"
    until(in_force, "the quota in the cluster", 30, 0.2)
    until(lambda: vera.visit("/admin/tenants") and {r["Tenant"]: (r["Pods"], r["Quota"]) for r in vera.table("Tenants")}[beta.name] == ("12", "The cluster has this quota."), "the page to know it", 20, 0.2)
    vera.fill(Name=f"po-new-{forge.RUN}", Pods="7", CPU="1", Memory="2Gi")
    vera.follow("Write it down", "button")
    shown = {r["Tenant"]: (r["Status"], r["Pods"], r["Millicores"], r["MiB"]) for r in vera.table("Tenants")}
    said = {t["name"]: (t["status"], *(str(t["quota"][k]) for k in ("pods", "cpuMillicores", "memoryMebibytes"))) for t in sanad["vera"].sanad("admin", "tenants")["items"]}
    assert shown == said and said[f"po-new-{forge.RUN}"] == ("Provisioning", "7", "1000", "2048"), (shown, said)

    bad = image["shop"]
    with task("revoke an image", vera):
        vera.follow("Revoked images", "link")
        vera.fill(Image=bad.reference, First_12_characters_of_the_digest=image["late"].digest[:12], Reason="It sends passwords away")
        vera.follow("Revoke it for good", "button")
        assert "First 12 characters of the digest:" in vera.text(".mistakes") and platform.operator("SELECT count(*) FROM platform.revoked_images") == [(0,)], vera.text("main")[:400]
        vera.tab("First 12 characters of the digest", "textbox")
        vera.write(bad.digest[:12])
        vera.follow("Revoke it for good", "button")
    until(lambda: vera.visit("/admin/images") and vera.table("Revoked images")[0]["In force"] == "yes", "the revocation to be in force", 60, 0.5)
    [row], [told] = vera.table("Revoked images"), sanad["vera"].sanad("admin", "revocations")["items"]
    assert row["Image"].endswith(bad.digest) and row["Apps that need another one"] == f"{beta.name}/shop" and row["Reason"] == told["comment"] and told["inForce"], (row, told)
    vera.follow("Record", "link")
    record, events = vera.table("Changes"), sanad["vera"].sanad("admin", "changes", "--limit", "50")["items"]
    assert [r["Reason"] for r in record][:20] == [e.get("comment", "") for e in events][:20] and {"The forge gets a new disk", "The new disk is in", "It sends passwords away"} <= {r["Reason"] for r in record}, record[:6]
    vera.picture("8-record")


@check("no page has a barrier: in light and dark, on a small screen, with every stop of the keyboard in sight")
def _():
    rita.enter()
    release, last = alpha.app("web")["desiredRelease"], platform.operator("SELECT id::text FROM platform.operations WHERE tenant_id = %s ORDER BY created_at DESC LIMIT 1", alpha.id)[0][0]
    older = next(r["id"] for r in lab.Person("dana").call("GET", alpha.path("web", "releases"))[1]["items"] if r["rollbackEligible"])
    a = f"/tenants/{alpha.name}"
    pages = [(dana, [a, a + "/new", a + "/apps/web", a + "/apps/web/change", a + "/apps/web/history", f"{a}/apps/web/rollback?to={older}", a + "/operations", a + "/operations?application=nothing", f"/operations/{first}", f"/operations/{last}", "/nowhere"]),
             (rita, ["/", a + "/apps/web", a + "/apps/web/decommission", a + "/audit", a + "/audit?since=yesterday"]),
             (vera, ["/admin", f"/admin/tenants?change={alpha.name}", "/admin/images", "/admin/record"])]
    looks = {"light": (1280, False), "dark": (1280, True), "small": (320, False), "small and dark": (320, True)}
    found, asked, stops, seen = [], 0, 0, 0

    def look(who, page):
        nonlocal asked, stops, seen
        for name, (width, dark) in looks.items():
            who.size(width)
            who.colors(dark)
            bad, still, good = who.barriers()
            found.extend((page, name, "found", line) for line in bad)
            found.extend((page, name, "axe cannot tell", line) for line in still)
            wide = who.js("document.documentElement.scrollWidth")
            assert wide <= width, f"{page} is {wide} pixels wide on a screen of {width}"
            asked, seen = asked + good, seen + 1
            if name in ("light", "small"):
                stops += len(who.walk())
        who.size(1280)
        who.colors(False)
    for who, paths in pages:
        for path in paths:
            who.visit(path)
            look(who, path)
    # What only a form leads to.
    dana.visit(a + "/new")
    dana.fill(Name="Web", Image="x", CPU_for_each_Pod="much")
    dana.follow("Show the preview", "button")
    look(dana, "the form with mistakes")
    dana.visit(a + "/apps/web/change")
    dana.follow("Show the preview", "button")
    look(dana, "the preview")
    dana.visit("/signed-out")
    look(dana, "/signed-out")
    evidence("barriers.tsv").write_text("page\tlook\twhat\tbarrier\n" + "".join("\t".join(line) + "\n" for line in found))
    assert not [line for line in found if line[2] == "found"], found
    broken = [error for who in (dana, mona, rita, vera) for error in who.errors]
    assert not broken, broken
    dana.visit(a + "/apps/web")
    dana.colors(True)
    dana.picture("9-dark")
    dana.colors(False)
    dana.size(320)
    dana.picture("10-small")
    dana.size(1280)
    return f"{seen} views, {asked} rules of axe-core passed, {len([1 for line in found if line[2] != 'found'])} times it could not tell, {stops} stops of the keyboard"


@check("without any script, somebody can still ask for a change and see what became of it")
def _():
    plain = Visitor(chromium, "dana", scripts=False)
    plain.enter(f"/tenants/{alpha.name}/apps/web")
    assert plain.state == "Ready" and "Stop looking for news" not in plain.text()
    plain.follow("Change it", "link")
    plain.fill(Value_1="blue")
    plain.follow("Show the preview", "button")
    plain.follow("Request this change", "button")
    change = plain.at.removeprefix("/operations/")
    alpha.approve(change)
    alpha.reach(change, "Ready")
    plain.visit(plain.at)                                                       # nothing comes by itself
    assert plain.state == "Ready" and [row["State"] for row in plain.table("Steps")][0] == "Ready"
    plain.follow("Sign out", "button")
    assert "You have signed out" in plain.text("main")


@check("the portal's log and figures name nobody, no output holds a secret, and no process has crashed")
def _():
    figures = lab.urllib.request.urlopen(f"http://127.0.0.1:{PORT + 1}/metrics", timeout=5).read().decode()
    routes = set(re.findall(r'sanad_portal_answers_total\{route="([^"]*)",status="(\d+)"\}', figures))
    assert ("GET /tenants/{tenant}/apps/{app}", "200") in routes, routes
    log = (lib.EVIDENCE / "portal.log").read_text()
    names = [alpha.name, beta.name, "dana", "mona", "rita", "vera", "twice", "FIXTURE_READY"]
    assert not [n for n in names if n in log or n in figures], [n for n in names if n in log or n in figures]
    memory = int(re.search(r"VmRSS:\s+(\d+)", lab.pathlib.Path(f"/proc/{portal.process.pid}/status").read_text())[1]) // 1024
    text = "".join(file.read_text() for file in lib.EVIDENCE.glob("*") if file.suffix in (".log", ".txt", ".json", ".tsv"))
    hidden = [forge.key(name.name) for name in forge.KEYS.iterdir()] + [people.secret(f"keycloak/{n}") for n in ("dana", "mona", "rita", "omar", "vera")]
    hidden += [(platform.data / "portal-client").read_text(), dana.cookie.split("=")[1]] + [json.loads(who.session.read_text())["accessToken"] for who in sanad.values()]
    assert not [1 for one in hidden if one in text], "a secret is in the output"
    crashed = [line for line in text.splitlines() if line.startswith(("panic:", "fatal error:")) or '"level":"ERROR"' in line and '"msg":"cannot make a page"' in line]
    assert not crashed, crashed
    return f"the portal uses {memory} MB"


if __name__ == "__main__":
    lib.main()
