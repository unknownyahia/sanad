"""A real browser for the checks of M4, used like somebody without a mouse uses one.

It is Chromium in a container, and these functions talk to it over its input and output, so it
opens no port. axe-core, which looks for barriers in a page, is downloaded once and compared with
versions.lock.
"""
import atexit
import base64
import hashlib
import io
import itertools
import json
import os
import queue
import re
import subprocess
import tarfile
import threading
import time
import urllib.request

from lib import ROOT, evidence, lock, run, until

KEYS = {"Tab": 9, "Enter": 13, "Escape": 27, " ": 32, "End": 35, "Home": 36, "ArrowLeft": 37, "ArrowUp": 38, "ArrowRight": 39, "ArrowDown": 40}


class Browser:
    def __init__(self):
        version, digest = lock()["image", "chromedp/headless-shell"]
        self.name, self.numbers, self.answers, self.windows, self.lock = f"sanad-browser-{os.getpid()}", itertools.count(1), {}, {}, threading.Lock()
        # The browser visits only the lab, and its own sandbox needs more rights than a container has.
        start = ("exec /headless-shell/headless-shell --remote-debugging-pipe --no-sandbox --disable-gpu --disable-dev-shm-usage --hide-scrollbars "
                 "--user-data-dir=/tmp/profile 3<&0 4>&1 >/dev/null 2>&1")
        self.process = subprocess.Popen(["docker", "run", "--rm", "-i", "--name", self.name, "--network", "host", "--memory", "1g", "--memory-swap", "1g", "--log-driver", "none",
                                         "--user", "1000:1000", "--read-only", "--tmpfs", "/tmp:size=512m,mode=1777", "-e", "HOME=/tmp", "--cap-drop", "ALL",
                                         "--entrypoint", "sh", f"chromedp/headless-shell:{version}@{digest}", "-c", start], stdin=subprocess.PIPE, stdout=subprocess.PIPE, bufsize=0)
        atexit.register(self.stop)
        threading.Thread(target=self.read, daemon=True).start()
        self.version = self.call("Browser.getVersion")["product"]

    def stop(self):
        run("docker", "rm", "-f", self.name, ok=False)

    def read(self):
        rest = b""
        while piece := self.process.stdout.read(1 << 20):
            *whole, rest = (rest + piece).split(b"\0")
            for text in whole:
                said = json.loads(text)
                if "id" in said:
                    self.answers.pop(said["id"]).put(said)
                elif window := self.windows.get(said.get("sessionId")):
                    window.hear(said["method"], said["params"])
        for waiting in list(self.answers.values()):
            waiting.put({"error": {"message": "the browser has ended"}})

    def call(self, method, session=None, **params):
        number, answer = next(self.numbers), queue.Queue()
        self.answers[number] = answer
        with self.lock:
            self.process.stdin.write(json.dumps({"id": number, "method": method, "params": params, **({"sessionId": session} if session else {})}).encode() + b"\0")
        said = answer.get(timeout=60)
        if "error" in said:
            raise RuntimeError(f"{method}: {said['error']['message']}")
        return said["result"]


class Window:
    """The browser of one person, with cookies of its own and one page."""

    def __init__(self, browser, width=1280, height=900, dark=False, scripts=True):
        self.browser, self.asked, self.errors, self.keys, self.letters = browser, [], [], 0, 0
        self.context = browser.call("Target.createBrowserContext")["browserContextId"]
        target = browser.call("Target.createTarget", url="about:blank", browserContextId=self.context)["targetId"]
        self.session = browser.call("Target.attachToTarget", targetId=target, flatten=True)["sessionId"]
        browser.windows[self.session] = self
        for part in ("Page", "Runtime", "Network", "DOM", "Accessibility"):
            self.call(f"{part}.enable")
        self.size(width, height)
        self.colors(dark)
        self.scripts = scripts
        if not scripts:
            self.call("Emulation.setScriptExecutionDisabled", value=True)

    def call(self, method, **params):
        return self.browser.call(method, self.session, **params)

    def hear(self, method, params):
        if method == "Network.requestWillBeSent":
            self.asked.append(params["request"]["url"])
        elif method == "Runtime.exceptionThrown":
            self.errors.append(params["exceptionDetails"].get("exception", {}).get("description") or params["exceptionDetails"]["text"])
        elif method == "Log.entryAdded" and params["entry"]["level"] == "error":
            self.errors.append(params["entry"]["text"])

    def size(self, width, height=900):
        self.call("Emulation.setDeviceMetricsOverride", width=width, height=height, deviceScaleFactor=1, mobile=False)

    def colors(self, dark):
        self.call("Emulation.setEmulatedMedia", features=[{"name": "prefers-color-scheme", "value": "dark" if dark else "light"}])

    # --- looking ------------------------------------------------------------------

    def js(self, expression, wait=False):
        said = self.call("Runtime.evaluate", expression=expression, returnByValue=True, awaitPromise=wait)
        if "exceptionDetails" in said:
            raise RuntimeError(said["exceptionDetails"].get("exception", {}).get("description", "")[:300] or said["exceptionDetails"]["text"])
        return said["result"].get("value")

    def text(self, where="body"):
        """What somebody can read, with one space between all words."""
        return re.sub(r"\s+", " ", self.js(f"document.querySelector({json.dumps(where)})?.innerText ?? ''")).strip()

    @property
    def at(self):
        return self.js("location.pathname + location.search")

    @property
    def title(self):
        return self.js("document.title")

    def table(self, label):
        """The rows of a table, each as {column: text}."""
        return self.js("""(() => {
            const table = document.querySelector(`[aria-label=${JSON.stringify(%s)}] table`), text = (e) => e.innerText.replace(/\\s+/g, ' ').trim();
            if (!table) return [];
            const names = [...table.tHead.rows[0].cells].map(text);
            return [...table.tBodies[0].rows].map((row) => Object.fromEntries([...row.cells].map((cell, i) => [names[i], text(cell)])));
        })()""" % json.dumps(label))

    def facts(self):
        """The values of a page that stand beside their names."""
        return self.js("Object.fromEntries([...document.querySelectorAll('dl.facts div')].map((d) => [...d.children].map((e) => e.innerText.replace(/\\s+/g, ' ').trim())))")

    def focused(self):
        """What a screen reader says about the element that has the focus: (role, name)."""
        element = self.call("Runtime.evaluate", expression="document.activeElement")["result"].get("objectId")
        self.node = None
        if not element:
            return "", ""
        node = self.call("Accessibility.getPartialAXTree", objectId=element, fetchRelatives=False)["nodes"][0]
        self.node = node.get("backendDOMNodeId")
        return node.get("role", {}).get("value", ""), re.sub(r"\s+", " ", node.get("name", {}).get("value", "")).strip()

    def picture(self, name):
        """Keeps a picture of the whole page in the evidence."""
        height = min(self.js("document.documentElement.scrollHeight"), 4000)
        shot = self.call("Page.captureScreenshot", format="png", captureBeyondViewport=True, optimizeForSpeed=False,
                         clip={"x": 0, "y": 0, "width": self.js("innerWidth"), "height": height, "scale": 1})
        evidence(name + ".png").write_bytes(base64.b64decode(shot["data"]))

    # --- acting -------------------------------------------------------------------

    def loaded(self, act, what="the next page", timeout=30):
        """Does something that leads to another page, and waits for that one."""
        self.js("window.before = true")
        act()

        def there():
            return self.js("!window.before && document.readyState === 'complete'")
        until(there, what, timeout, 0.05)
        return self.at

    def go(self, address):
        """Types an address, which is the one thing that no page can offer."""
        return self.loaded(lambda: self.call("Page.navigate", url=address), address)

    def press(self, key, shift=False):
        self.keys += 1
        text = {"Enter": "\r"}.get(key, key if len(key) == 1 else "")
        event = {"key": key, "code": {" ": "Space"}.get(key, key), "windowsVirtualKeyCode": KEYS.get(key, 0), "modifiers": 8 if shift else 0}
        self.call("Input.dispatchKeyEvent", type="keyDown" if text else "rawKeyDown", text=text, unmodifiedText=text, **event)
        self.call("Input.dispatchKeyEvent", type="keyUp", **event)

    def write(self, text):
        """Replaces what stands in the field that has the focus."""
        self.call("Input.dispatchKeyEvent", type="rawKeyDown", key="a", code="KeyA", windowsVirtualKeyCode=65, modifiers=2, commands=["selectAll"])
        self.call("Input.dispatchKeyEvent", type="keyUp", key="a", code="KeyA", windowsVirtualKeyCode=65, modifiers=2)
        if not text:
            self.call("Input.dispatchKeyEvent", type="rawKeyDown", key="Delete", code="Delete", windowsVirtualKeyCode=46)
            self.call("Input.dispatchKeyEvent", type="keyUp", key="Delete", code="Delete", windowsVirtualKeyCode=46)
        self.letters += len(text)
        for letter in text:
            self.call("Input.dispatchKeyEvent", type="keyDown", key=letter, text=letter, unmodifiedText=letter)
            self.call("Input.dispatchKeyEvent", type="keyUp", key=letter)

    def tab(self, name, role=None, back=False, limit=200, own=True):
        """Presses Tab until the element with this name has the focus. name can end with "…" for the
        rest. own means a page of the portal: there, everybody has to see where the focus is."""
        def fits(found):
            return (role is None or found[0] == role) and (found[1].startswith(name[:-1]) if name.endswith("…") else found[1] == name)
        seen, first = [], None
        for _ in range(limit):
            self.press("Tab", shift=back)
            found = self.focused()
            if self.node is not None and self.node == first:
                break                                                       # once around the page
            first = first or self.node
            seen.append(found)
            if own:
                self.shows_focus(found)
            if fits(found):
                return found
        raise AssertionError(f"the keyboard does not reach {role or 'anything'} {name!r} at {self.at}: {seen}")

    def shows_focus(self, found):
        look = self.js("""(() => {
            const e = document.activeElement, s = getComputedStyle(e), r = e.getBoundingClientRect();
            return e === document.body ? null : {line: s.outlineStyle !== 'none' && parseFloat(s.outlineWidth) >= 2, seen: r.bottom > 0 && r.top < innerHeight && r.width > 0};
        })()""")
        assert look is None or look["line"] and look["seen"], f"nobody sees that {found} has the focus at {self.at}: {look}"

    def follow(self, name, role=None, own=True):
        """Goes to a link or a button with Tab, and presses Enter."""
        self.tab(name, role, own=own)
        return self.loaded(lambda: self.press("Enter"), f"the page after {name}")

    def fill(self, **fields):
        """Goes from field to field with Tab. An underscore stands for a space."""
        for label, value in fields.items():
            self.tab(label.replace("_", " "), "textbox")
            self.write(value)

    def walk(self, limit=400):
        """Goes once around the page with Tab. Every stop needs a name and has to be in sight. Returns the stops."""
        seen, first = [], None
        for _ in range(limit):
            self.press("Tab")
            found = self.focused()
            if self.js("document.activeElement === document.body"):          # between the end and the beginning
                continue
            if self.node == first:
                return seen
            first = first or self.node
            assert found[1], f"a {found[0]} at {self.at} has no name, after {seen[-1:]}"
            self.shows_focus(found)
            seen.append(found)
        raise AssertionError(f"the keyboard finds no way around {self.at}")

    # --- barriers -----------------------------------------------------------------

    def barriers(self):
        """What axe-core finds in this page, as one line for each kind."""
        self.js(axe())
        found = self.js("axe.run(document, {resultTypes: ['violations', 'incomplete']}).then(r => ({bad: r.violations, open: r.incomplete, good: r.passes.length}))", wait=True)
        line = lambda v: f"{v['id']} ({v['impact']}): {v['help']}: " + "; ".join(str(n["target"][0]) for n in v["nodes"][:4])
        return [line(v) for v in found["bad"]], [line(v) for v in found["open"]], found["good"]


def axe():
    """The text of axe-core, whose archive has the checksum in versions.lock."""
    version, digest = lock()["script", "axe-core"]
    kept = ROOT / "lab" / "tools" / f"axe-core-{version}.tgz"
    if not kept.exists():
        kept.parent.mkdir(parents=True, exist_ok=True)
        with urllib.request.urlopen(f"https://registry.npmjs.org/axe-core/-/axe-core-{version}.tgz", timeout=60) as answer:
            kept.write_bytes(answer.read())
    content = kept.read_bytes()
    assert "sha256:" + hashlib.sha256(content).hexdigest() == digest, f"{kept} has another checksum than versions.lock"
    with tarfile.open(fileobj=io.BytesIO(content)) as archive:
        return archive.extractfile("package/axe.min.js").read().decode()


def sign_in(window, name, password, address):
    """Signs somebody in on Keycloak's page, which this project did not make."""
    window.go(address)
    until(lambda: "/realms/sanad/" in window.js("location.pathname"), "the page of Keycloak", 30, 0.1)
    if window.focused()[1] != "Username or email":
        window.tab("Username or email", "textbox", own=False)
    window.write(name)
    window.tab("Password", "textbox", own=False)
    window.write(password)
    window.loaded(lambda: window.press("Enter"), "the page after the sign-in")
    until(lambda: window.js("location.port") == address.rsplit(":", 1)[1].split("/")[0], "the portal", 30, 0.05)
    return window.at
