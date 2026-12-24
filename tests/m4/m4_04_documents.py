#!/usr/bin/env python3
"""Package 4.4: a reader who does exactly what the documents say.

    tests/m4/m4_04_documents.py      # needs `make lab services controller monitoring`, about thirty minutes

Every command, every value and every word in bold comes from the page itself, in its order. The
commands go into a terminal that stays open. The words are looked for in a real browser, and
followed with the keys alone. So a step fails when a page and the platform do not fit together any
more, and also when a page changes and its test does not.

promises.tsv compares how long something takes with what the page says about it. The platform is one
of this run, so the names of the lab's tenants are replaced. The forge and metrics-server are away
for some minutes, and nothing else can use the lab meanwhile.
"""
import contextlib
import json
import os
import re
import time
import urllib.request

from shell import Reader, Terminal, Window, follow, lab, lib, somebody      # first: it makes the other helpers importable
import people
import portal as portals
from browser import Browser
from images import Image
from lab import forge
from lib import ROOT, check, evidence, kubectl, run, until
from portal import Visitor, keycloak, task

promises = []


@contextlib.contextmanager
def promise(what, words, most, since=None):
    """The page says how long this takes, and nobody should have to wait longer than most seconds."""
    began = since or time.monotonic()
    yield
    took = time.monotonic() - began
    promises.append(f"{what}\t{words}\t{took:.0f}")
    evidence("promises.tsv").write_text("what\twhat the page says\tseconds\n" + "\n".join(promises) + "\n")
    assert took <= most, f"{what} took {took:.0f} s, and the page says {words}"


def put(who, label, value):
    who.tab(label, "textbox")
    who.write(value)


def approve(link, state="Ready", limit=180):
    """mona opens the portal, follows the link in the list of open requests, and dana's page goes on by itself."""
    mona.visit("/")
    mona.approves(link)
    until(lambda: dana.state == state, f"{state} on dana's page", limit, 0.1)


def look_into(who, alert, unfold, info):
    """Unfolds the alerts on Alertmanager's page, and presses the button with the details of this one. The page is not
    ours, so it does not have to work with the keyboard alone. It shows the details of one alert at a time."""
    press = """(() => {
        const [name, alert] = %s, all = [...document.querySelectorAll('*')];
        const label = alert ? all.findLast(e => e.textContent.includes(`alertname="${alert}"`)) : document.body;
        const found = label && all.find(e => e.tagName === 'BUTTON' && e.innerText.trim() === name && label.compareDocumentPosition(e) & (alert ? Node.DOCUMENT_POSITION_FOLLOWING : Node.DOCUMENT_POSITION_CONTAINED_BY));
        if (found) found.click();
        return !!found;
    })()"""
    for name, at in ((unfold, None), (info, alert)):
        assert who.js(press % json.dumps([name, at])), f"no button {name} for {at}: {who.text()[:800]}"
        time.sleep(1)


@contextlib.contextmanager
def way_in(command, who):
    """The command that opens a way from this computer to the app, in a terminal of its own."""
    window = Window(command, who)
    try:
        window.says("Forwarding from 127.0.0.1:8090")
        yield
    finally:
        with contextlib.suppress(ProcessLookupError):
            os.killpg(window.process.pid, 2)
        window.process.wait(20)


def answer(said):
    """The JSON that curl has shown, past its progress."""
    return json.loads(re.search(r"\{.*\}", said)[0])


@check("quickstart 1 to 4: somebody signs in, corrects two mistakes, gets an approval, and sees the app answer")
def _():
    global platform, alpha, beta, page, desk, chromium, dana, mona, rita, vera, address, forward, ask
    lab.build("sanad", "portal", "tenant-setup")
    people.create("vera", people.administrator())
    platform = lab.Platform("m4_04")
    platform.data.mkdir(parents=True, exist_ok=True)
    platform.start()
    (_, alpha), (_, beta) = platform.onboard("qu-alpha"), platform.onboard("qu-beta", developers=("omar",), maintainers=("rita", "lina"))
    portals.start(platform)
    chromium = Browser()
    dana, mona, rita, vera = (Visitor(chromium, name) for name in ("dana", "mona", "rita", "vera"))
    desk = Terminal(somebody(platform, "dana", alpha))
    lab.atexit.register(desk.close)

    page = Reader("quickstart")
    page.word("Before you begin")
    with task("1: sign in", dana):
        dana.enter()
    page.word("team-alpha")
    assert alpha.name in dana.text("h1") and beta.name not in dana.text(), dana.text("main")

    address = dict(re.findall(r"^(fixture:[ab]) +(localhost:5001/\S+@sha256:[0-9a-f]{64})$", desk.run(page.command("make images"), timeout=300), re.M))
    assert set(address) == {"fixture:a", "fixture:b"}, address
    with task("2: ask for an app, with two mistakes", dana):
        dana.follow(page.word("Request a new app"), "link")
        for label in ("Name", "Image", "Port"):
            put(dana, label, page.field(label))
        dana.follow(page.word("Show the preview"), "button")
        wrong = dana.text(".mistakes")
        assert "There are 2 mistakes" in wrong and "Image: " in wrong and "Port: " in wrong and "1024" in wrong and "digest" in wrong, wrong
        for label, right, back in (("Image", address["fixture:a"], False), ("Port", "8080", True)):
            dana.tab(f"{label}: …", "link", back=back)
            dana.press("Enter")
            assert dana.focused() == ("textbox", label), dana.focused()
            dana.write(right)
        dana.follow(page.word("Show the preview"), "button")
        assert "Nothing was requested" in dana.text("main")
        dana.follow(page.word("Request this app"), "button")
    waiting = page.word("AwaitingApproval")
    with promise("the proposal is in the forge", "after some seconds", 15):
        until(lambda: dana.state == waiting, waiting, 30, 0.1)

    mona.enter()
    assert page.word("Open requests") in mona.text("main")
    link = page.word("Review create hello in the forge")
    page.word("Files changed", "Finish review", "Approve")                      # what approves() presses in the forge
    with task("3: review and approve", mona):
        mona.approves(link)
    ready = page.word("Ready")
    with promise("the app is ready after the approval", "less than a minute", 60):
        until(lambda: dana.state == ready, ready, 120, 0.1)

    forward, ask = page.command("kubectl --context kind-sanad -n team-alpha port-forward"), page.command("curl")
    with way_in(forward, desk.who):
        said = answer(desk.run(ask))
    assert said["version"] == "a" and said["pod"] in {p["metadata"]["name"] for p in alpha.pods("hello")} and len(alpha.pods("hello")) == 2, said


def change(**fields):
    """dana opens the form of hello, writes into its fields, and looks at the preview."""
    dana.visit(f"/tenants/{alpha.name}/apps/hello")
    dana.follow("Change it", "link")
    for label, value in fields.items():
        put(dana, label.replace("_", " "), value)
    dana.follow("Show the preview", "button")
    return [row["Setting"] for row in dana.table("Changes")]


def send():
    dana.follow("Request this change", "button")


@check("quickstart 5: a change shows the two values that differ, and the new version answers")
def _():
    page.chapter("5. Change it")
    global update
    with task("5: change two values", dana):
        dana.follow(page.word("hello"), "link")
        dana.follow(page.word("Change it"), "link")
        put(dana, "Image", address[page.field("Image")])
        for label in ("Variable 1", "Value 1"):
            put(dana, label, page.field(label))
        dana.follow(page.word("Show the preview"), "button")
        changes = [(row["Setting"], row["After the change"]) for row in dana.table("Changes")]
        assert changes == [("Image", address["fixture:b"]), ("Variable FIXTURE_COLOR", "green")], changes
        dana.follow(page.word("Request this change"), "button")
    update = page.word("Review update hello in the forge")
    until(lambda: dana.state == "AwaitingApproval", "the proposal", 30, 0.1)
    approve(update, page.word("Ready"))
    with way_in(forward, desk.who):
        said = answer(desk.run(ask))
    assert said["version"] == "b" and said["config"] == {"FIXTURE_COLOR": "green"}, said


@check("quickstart 6: a release fails, the page says why, a maintainer ends the waiting, and the way back works")
def _():
    page.chapter("6. A release that fails")
    names = {label: page.field(label) for label in ("Variable 2", "Value 2")}
    assert change(**{label.replace(" ", "_"): value for label, value in names.items()}) == ["Variable FIXTURE_HEALTH"]
    send()
    request = dana.at
    until(lambda: dana.state == "AwaitingApproval", "the proposal", 30, 0.1)
    approve(update, page.word("Progressing"))
    stuck, why = page.word("Blocked"), page.word("not_healthy")
    with promise("the page says why the release does not get on", "after about a minute", 120):
        until(lambda: dana.state == stuck, stuck, 180, 0.2)
    assert dana.facts()["Reason"] == why, dana.facts()
    dana.follow(page.word("hello"), "link")
    assert "This is not the wanted one." in dana.facts()["Release that serves"], dana.facts()
    # Which check fails, and what the app has answered, stands only in the cluster. Two pages say how to see it.
    failed, more = "Startup probe failed: HTTP probe failed with statuscode: 503", Reader("apps")
    said = desk.run(page.command("kubectl --context kind-sanad -n team-alpha get events"))
    assert failed in said, said[-1500:]
    more.chapter("When a release does not become ready")
    said = desk.run(more.command("kubectl --context kind-sanad -n team-alpha get events"))
    assert failed in said and "fixture-service b on port 8080" in said, said[-1500:]
    with task("6: end the waiting", mona):
        mona.visit("/")
        assert page.word("Open requests") in mona.text("main")
        mona.follow(page.word("update hello"), "link")
        put(mona, page.word("Reason"), "It never becomes healthy")
        mona.follow(page.word("Stop waiting for this release"), "button")
    ended = page.word("Degraded")
    until(lambda: mona.state == ended, ended, 60, 0.1)
    with task("6: roll back", dana):
        dana.visit(f"/tenants/{alpha.name}/apps/hello")
        assert page.word("Last operations") in dana.text("main")
        dana.follow("update hello", "link")
        assert dana.at == request, (dana.at, request)
        dana.follow(page.word("an earlier release"), "link")
        newest = next(row for row in dana.table("Releases") if row["Rollback"].startswith("Roll back"))
        dana.follow(f"{page.word('Roll back')} to {newest['Release']}", "link")
        dana.follow(page.word("Request the rollback of hello"), "button")
    until(lambda: dana.state == "AwaitingApproval", "the proposal", 30, 0.1)
    approve("Review rollback hello in the forge", page.word("Ready"))
    dana.follow("hello", "link")
    assert dana.state == "Ready" and "This is not the wanted one." not in dana.text() and {"Setting": "Variable FIXTURE_COLOR", "Value": "green"} in dana.table("Values")


@check("quickstart 7: with more load there are more Pods within two minutes")
def _():
    page.chapter("7. More load")
    global quiet
    dana.follow("Change it", "link")
    dana.tab("Always the same number", "radio")
    dana.press("ArrowDown")
    assert dana.focused() == ("radio", page.word("As many as the load needs")), dana.focused()
    for label in ("Fewest Pods", "Most Pods", "Load to aim for, in percent"):
        put(dana, label, page.field(label))
    dana.follow("Show the preview", "button")
    send()
    until(lambda: dana.state == "AwaitingApproval", "the proposal", 30, 0.1)
    approve(update)
    work = page.command("for n in 1 2 3 4")
    with way_in(forward, desk.who):
        desk.run(work)
        dana.follow(page.word("hello"), "link")
        pods = page.word("Pods")
        with promise("more Pods after the load has begun", "within two minutes", 120):
            until(lambda: int(dana.facts()[pods].split()[0]) > 2, "more Pods", 240, 0.5)
        most = dana.facts()[pods]
        desk.run(page.command("kill"))
    quiet = time.monotonic()
    return most


@check("quickstart 8: the forge and the load figures are away, the pages say what is missing, and the runbooks repair it")
def _():
    page.chapter("8. Something is away")
    try:
        something_is_away()
    finally:                                                        # the lab needs both again, also when something here fails
        run("docker", "start", "sanad-forge")
        kubectl("-n", "kube-system", "scale", "deployment/metrics-server", "--replicas=1")
        until(lambda: forge.api(forge.OPERATOR, "GET", "/version").ok, "the forge", 60, 0.5)


def something_is_away():
    stopped = time.monotonic()
    desk.run(page.command("docker stop sanad-forge"))
    change(**{page.word("Value 1").replace(" ", "_"): "blue"})
    send()
    away = page.word("forge_unavailable")
    until(lambda: dana.facts().get("Reason") == away, away, 60, 0.2)
    assert "Next step: The operator brings the forge back." in dana.text("main"), dana.text("main")[:500]
    alert = page.word("ServiceAway")

    def on_the_page():
        vera.go("http://127.0.0.1:9093/")
        time.sleep(2)                                               # the page asks for the alerts once, after it has opened
        return f'alertname="{alert}"' in vera.text()
    with promise("the alert is on the page of Alertmanager", "after about two minutes", 180):
        until(on_the_page, alert, 300, 1)
    look_into(vera, alert, page.word("Expand all groups"), page.word("Info"))
    vera.picture("alertmanager")
    for part in ('service="forge"', "No proposal can be made, reviewed or merged.", f"docs/runbooks/alerts.md#{alert.lower()}"):
        assert part in vera.text(), (part, vera.text()[:1500])
    desk.run(page.command("make services"), timeout=300)
    # The Git worker doubles its pause after each attempt, from 5 seconds to 5 minutes. A page may take some seconds more.
    absent = time.monotonic() - stopped
    with promise("the request goes on after the forge is back", f"as long as the forge was away, which is {absent:.0f} s here", min(absent, 300) + 20):
        until(lambda: dana.state == "AwaitingApproval", page.word("AwaitingApproval"), 330, 0.2)
    put(dana, page.word("Reason"), "The old color was better")
    dana.follow(page.word("Withdraw the request"), "button")
    assert dana.state == "Cancelled", dana.state

    dana.visit(f"/tenants/{alpha.name}/apps/hello")
    with promise("two Pods again after the load has ended", "after about five quiet minutes", 480, since=quiet):
        until(lambda: dana.facts()["Pods"] == "2 of 2 available", "two Pods again", 600, 1)
    desk.run(page.command("kubectl --context kind-sanad -n kube-system scale deployment metrics-server"))
    gap = lambda: "The autoscaler gets no load figures, so the number of Pods stays as it is." in dana.text('[data-part="live"]')
    with promise("the page of the app says that load figures are missing", "after about two minutes", 180):
        until(gap, "the missing figures", 300, 0.5)
    assert dana.state == page.word("Ready") and dana.facts()["Pods"] == "2 of 2 available", dana.text("main")[:400]
    desk.run(page.command("make metrics"), timeout=300)
    until(lambda: not gap(), "the figures", 180, 0.5)
    assert dana.state == "Ready"


@check("quickstart 9: two maintainers remove the app and set its name free")
def _():
    page.chapter("9. Remove it")
    rita.enter()
    with task("9: ask for the removal", rita):
        page.word("team-alpha")
        rita.follow(alpha.name, "link")
        rita.follow(page.word("hello"), "link")
        rita.follow(page.word("Decommission it"), "link")
        put(rita, "Name of the app", page.field("Name of the app"))
        rita.follow(page.word("Request the removal of hello"), "button")
    until(lambda: rita.state == "AwaitingApproval", "the proposal", 30, 0.1)
    mona.visit("/")
    mona.approves("Review decommission hello in the forge")
    gone = page.word("Deleted")
    until(lambda: rita.state == gone, gone, 180, 0.2)
    with task("9: set the name free", rita):
        rita.follow(page.word("hello"), "link")
        rita.follow(page.word("Archive it"), "link")
        put(rita, "Name of the app", "hello")
        rita.follow(page.word("Request the end of hello"), "button")
    until(lambda: rita.state == "AwaitingApproval", "the proposal", 30, 0.1)
    mona.visit("/")
    mona.approves("Review archive hello in the forge")
    ended = page.word("Archived")
    with promise("the name is free after the approval", "about two minutes", 180):
        until(lambda: rita.state == ended, ended, 300, 0.5)


@check("quickstart, the command line: whoever is signed in with the browser is signed in there too, and all of it works again")
def _():
    page.chapter("The same on the command line")
    # The program opens the page itself. Here a small script takes the place of the browser, and passes the address on.
    asked = desk.who.home / "address"
    for name in ("wslview", "xdg-open"):
        script = desk.who.home / "bin" / name
        script.write_text(f'#!/bin/sh\nprintf %s "$1" >{asked}.part && mv {asked}.part {asked}\n')
        script.chmod(0o700)
    file = ROOT / "lab" / "hello.yaml"
    lab.atexit.register(file.unlink, missing_ok=True)
    letters, began = dana.letters, time.monotonic()
    desk.type(page.command("make cli"))
    until(asked.exists, "the address for the browser", 180, 0.2)
    dana.go(asked.read_text())
    assert "You are signed in. You can close this page." in dana.text() and dana.letters == letters, dana.text()
    assert "Signed in as dana" in desk.ends()

    said = desk.run(page.command("cat >lab/hello.yaml"), timeout=300)
    assert address["fixture:a"] in file.read_text() and "hello" in said and platform.operator("SELECT count(*) FROM platform.operations WHERE state = 'Accepted'") == [(0,)], said

    def goes_on(command):
        """Types a command that waits, and opens the link that it shows."""
        desk.type(command)
        mona.approves(desk.says(r"http://127\.0\.0\.1:3000/\S+/pulls/\d+")[0])
        said = desk.ends(timeout=240)
        assert re.search(r"\bReady\b", said), said
        return said
    goes_on(page.command("sanad app create"))
    goes_on(page.command("sed -i"))
    look, back = page.command("sanad app status").rsplit("\n", 1)
    said = desk.run(look)
    releases = [line.split() for line in said.splitlines() if line.startswith("rel-")]
    assert "Ready" in said and len(releases) >= 2 and "RELEASE" in back, said
    goes_on(back.replace("RELEASE", releases[1][0]))
    assert alpha.app("hello")["spec"]["image"] == address["fixture:a"]
    page.end()
    evidence("terminal-session.txt").write_text(f"{desk.count} commands in {time.monotonic() - began:.0f} s on the command line\n")


@check("tenants: the operator sets up a tenant, gives its app a password, changes its quota and its people")
def _():
    global gamma, operator, image, member
    name, ivan = f"qu-gamma-{forge.RUN}", f"ivan-{forge.RUN}"
    lab.atexit.register(forget, ivan)
    told, file = Reader("runbooks/tenants"), platform.data / "description.yaml"
    names = {"deploy/local/team-gamma.yaml": str(file), "team-gamma": name, "ivan": ivan}
    operator = somebody(platform, "vera", alpha)
    operator.names = names
    follow('make administrators NAMES="vera"', operator)
    operator.login()

    follow(told.command("python3 scripts/people.py"), operator)
    text = told.file("name: team-gamma").replace("team-gamma", name).replace("ivan", ivan)
    file.write_text(text)
    setup = told.command("make tenant")
    assert "active" in follow(setup, operator).splitlines()[-1], "the last line does not say that the tenant is active"
    gamma = platform.tenants[name] = lab.Tenant.known(platform, name, ("dana",), ("mona", "rita"))
    vera.enter("/admin/tenants")
    assert told.word("Tenants and quotas") in vera.text() and name in vera.text("main"), vera.text("main")[:300]

    # The new developer asks for an app with a password. The page tells the operator how to put it there.
    rules = [told.word(w) for w in ("Somebody who is no longer in the file", "Somebody who is new in the file", "Somebody who leaves the company")]
    other = told.file("forgeAccounts: ")
    quota, secret = told.command("sanad admin quota"), told.command("kubectl --context kind-sanad -n team-gamma create secret generic hello-keys")
    follow(secret, operator)
    member, image = Visitor(chromium, ivan), {n: Image(n, like="a") for n in ("hello", "hello-2")}
    member.enter()
    assert name in member.text("h1")
    member.follow("Request a new app", "link")
    assert told.word("Values from Secrets") in member.text("main")
    for label, value in (("Name", "hello"), ("Image", image["hello"].reference), ("Variable 1 from a Secret", "FIXTURE_KEY"), ("Secret 1", "hello-keys"), ("Key 1 in the Secret", "api")):
        put(member, label, value)
    member.follow("Show the preview", "button")
    member.follow("Request this app", "button")
    until(lambda: member.state == "AwaitingApproval", "the proposal", 30, 0.1)
    mona.visit(f"/tenants/{name}")
    mona.approves("Review create hello in the forge")
    until(lambda: member.state == "Ready", "the app", 120, 0.2)
    with way_in(forward.replace("team-alpha", "team-gamma"), operator):
        with urllib.request.urlopen(ask.split()[1], timeout=10) as reply:       # not with curl, whose output is kept
            value = json.load(reply)["config"]["FIXTURE_KEY"]
    assert re.fullmatch("[0-9a-f]{40}", value), "the app did not get the password"
    member.follow("hello", "link")
    assert value not in member.js("document.documentElement.outerHTML") and "hello-keys" in member.text(), "the page shows the password, or no name of the Secret"

    hard = lambda: json.loads(gamma.kubectl("get", "resourcequota", "tenant-quota", "-o", "json"))["spec"]["hard"]
    follow(quota, operator)
    assert (hard()["pods"], hard()["requests.cpu"], hard()["requests.memory"]) == ("12", "3", "6Gi"), hard()
    follow(setup, operator)
    assert hard()["pods"] == "10", "the file did not bring its own numbers back"

    # ivan leaves the team, and dana comes in. The other account of dana is named, as the page wants it.
    file.write_text(text.replace(f"[{ivan}]", "[dana]") + "\n" + other + "\n")
    follow(setup, operator)
    member.visit(f"/tenants/{name}/apps/hello")
    assert "hello-keys" not in member.text() and member.title.startswith("There is no such"), (rules[0], member.title)
    assert forge.api(forge.OPERATOR, "GET", f"/repos/{gamma.forge.repo}/collaborators/{ivan}").status == 404, "the forge still lets ivan in"
    dana.visit("/")
    assert {alpha.name, name} <= set(dana.text("main ul").split()), (rules[1], dana.text("main"))
    accounts = platform.operator("SELECT count(*) FROM platform.forge_accounts f JOIN platform.principals p ON p.id = f.principal_id WHERE p.name = 'dana'")
    assert accounts == [(2,)], accounts
    told.end()


def forget(name):
    """Nobody else needs this person."""
    keycloak("DELETE", f"/users/{people.subject(name)}")
    (people.SECRETS / "keycloak" / name).unlink(missing_ok=True)
    forge.api(forge.OPERATOR, "DELETE", f"/admin/users/{name}?purge=true")
    for kept in forge.KEYS.glob(f"{name}*"):
        kept.unlink()


@check("images: the operator sees what was approved, and revokes an image, which stops new Pods and no running one")
def _():
    told = Reader("runbooks/images")
    assert image["hello"].digest in follow(told.command("kubectl --context kind-sanad -n platform-system get configmap image-decisions"), operator)
    window = Window(told.command("sanad admin revoke IMAGE").replace("IMAGE", image["hello"].reference), operator)
    window.says("12 characters")
    window.process.stdin.write(image["hello"].digest[:12] + "\n")
    window.ends()
    said = follow(told.command("sanad admin revocations"), operator)
    assert image["hello"].digest[:12] in said and "hello" in said, said

    told.word("Pods that run already go on.")
    dana.visit(f"/tenants/{gamma.name}/apps/hello")
    until(lambda: "The image was revoked, so no new Pod can start with it." in dana.text(), "the page to say it", 60, 0.2)
    assert dana.state == "Ready" and dana.facts()["Pods"] == "2 of 2 available", dana.facts()
    assert told.word("image_revoked")
    before = {p["metadata"]["uid"] for p in gamma.pods("hello")}
    follow(told.command("kubectl --context kind-sanad -n team-gamma delete pods"), operator)
    until(lambda: dana.facts()["Pods"] == "0 of 2 available", "an app without Pods", 60, 0.5)
    assert not {p["metadata"]["uid"] for p in gamma.pods("hello")} & before and dana.state != "Ready", dana.state
    dana.follow("Change it", "link")
    put(dana, "Image", image["hello-2"].reference)
    dana.follow("Show the preview", "button")
    send()
    until(lambda: dana.state == "AwaitingApproval", "the proposal", 30, 0.1)
    mona.visit(f"/tenants/{gamma.name}")
    mona.approves("Review update hello in the forge")
    until(lambda: dana.state == "Ready", "the app with another image", 180, 0.2)
    told.word("Without the API,")
    told.end()


if __name__ == "__main__":
    lib.main()
