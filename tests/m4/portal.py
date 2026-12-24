"""A portal in front of a platform of this run, and people who visit it with the keys alone."""
import contextlib
import http.client
import re
import secrets
import time

from shell import lab                                               # first: it makes the other helpers importable
import people
from browser import Window, sign_in
from lab import forge
from lib import evidence, until

PORT = int(lab.API.split(":")[1]) + 1
HOME = f"http://localhost:{PORT}"
CLIENT = f"sanad-portal-{forge.RUN}"
tasks = []


def keycloak(method, path, body=None):
    return people.call(method, f"/admin/realms/{people.REALM}{path}", body, people.administrator())


def start(platform, seconds=None):
    """A client at Keycloak like the one that platform-setup makes for the lab's portal, with another address, and a
    portal that uses it. seconds is how long an access token lasts, if not as long as in the lab."""
    [real] = keycloak("GET", "/clients?clientId=sanad-portal")
    own = lambda d: {k: v for k, v in d.items() if k not in ("id", "secret", "access")}
    new = {**own(real), "clientId": CLIENT, "secret": secrets.token_urlsafe(32), "redirectUris": [f"{HOME}/callback"], "protocolMappers": [own(m) for m in real["protocolMappers"]]}
    if seconds:
        new["attributes"] = {**real["attributes"], "access.token.lifespan": str(seconds)}
    [named] = [m for m in new["protocolMappers"] if m["config"].get("claim.value") == "sanad-portal"]
    named["config"]["claim.value"] = CLIENT
    keycloak("POST", "/clients", new)
    [made] = keycloak("GET", f"/clients?clientId={CLIENT}")
    lab.atexit.register(lambda: keycloak("DELETE", f"/clients/{made['id']}"))
    word = platform.data / "portal-client"
    word.write_text(new["secret"])
    portal = lab.Process("portal", listen=f"127.0.0.1:{PORT}", address=HOME, api=f"http://{lab.API}", client=CLIENT, client_secret_file=word, graphs="http://127.0.0.1:3001",
                         metrics=f"127.0.0.1:{PORT + 1}").start()
    answers()
    return portal


def answers():
    """Waits until the portal sends somebody without a session to the sign-in."""
    def there():
        line = http.client.HTTPConnection("localhost", PORT, timeout=5)
        with contextlib.closing(line):
            line.request("GET", "/")
            return line.getresponse().status == 303
    until(there, "the portal", 20, 0.1)


@contextlib.contextmanager
def task(name, who):
    """One line of tasks.tsv."""
    keys, letters, started = who.keys, who.letters, time.monotonic()
    yield
    tasks.append((name, who.name, who.keys - keys, who.letters - letters, f"{time.monotonic() - started:.0f}"))
    evidence("tasks.tsv").write_text("task\tperson\tkeys\tletters typed\tseconds\n" + "".join("\t".join(map(str, t)) + "\n" for t in tasks))


class Visitor(Window):
    """Somebody with a browser of their own."""

    def __init__(self, browser, name, **look):
        super().__init__(browser, **look)
        self.name = name

    def enter(self, to="/"):
        """Signs in at Keycloak, with the keys as well."""
        return sign_in(self, self.name, people.secret(f"keycloak/{self.name}"), HOME + to)

    def visit(self, path):
        return self.go(HOME + path)

    @property
    def state(self):
        return self.text('[data-part="live"] .state')

    @property
    def news(self):
        return self.text(".news [role=status]")

    @property
    def cookie(self):
        [found] = [c for c in self.call("Network.getCookies", urls=[HOME])["cookies"] if c["name"] == "sanad"]
        return f"sanad={found['value']}"

    def hidden(self, name):
        return self.js(f"document.querySelector('main input[name={name}]').value")

    def approves(self, link):
        """Follows the link to a proposal, or opens its address, and approves it on the forge's own page. Returns the address."""
        self.go(link) if link.startswith("http") else self.follow(link, "link")
        if self.at.startswith("/user/login"):
            if self.focused()[1] != "Username or email address *":
                self.tab("Username or email address *", "textbox", own=False)
            self.write(self.name)
            self.tab("Password *", "textbox", own=False)
            self.write(people.secret(f"forge/{self.name}"))
            self.loaded(lambda: self.press("Enter"), "the proposal after the sign-in at the forge")
        proposal = self.js("location.href")
        self.follow("Files changed …", "link", own=False)
        self.tab("Finish review", "button", own=False)
        self.press("Enter")
        self.tab("Approve", "button", own=False)
        self.loaded(lambda: self.press("Enter"), "the proposal after the review")
        assert re.search(rf"{self.name} approved these changes", self.text()), self.text()[:600]
        return proposal
