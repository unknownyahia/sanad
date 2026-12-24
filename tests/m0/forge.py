"""The lab's forge for the M0 checks: accounts, tenant repositories, the rule on main,
and what a person can do through Git, the API and the web pages.

Accounts and passwords are created once and kept in lab/secrets/forge. Each run makes new
repositories, so earlier runs stay in the forge and can be looked at.
"""
import base64
import dataclasses
import html
import http.client
import http.cookiejar
import json
import re
import secrets
import time
import urllib.error
import urllib.parse
import urllib.request

from lib import ROOT, evidence, run, secret, until             # first: it makes the contract tests importable
import reference as ref
from test_merge_rules import Repository

HOST = "127.0.0.1:3000"
OPERATOR = "platform-operator"          # the site administrator, who also owns every organization
RUN = time.strftime("%m%d%H%M%S", time.gmtime())
KEYS = ROOT / "lab" / "secrets" / "forge"


@dataclasses.dataclass
class Answer:
    status: int
    text: str

    @property
    def json(self):
        return json.loads(self.text)

    @property
    def ok(self):
        return self.status < 400

    @property
    def message(self):
        try:
            return str(self.json.get("message") or self.json.get("errorMessage") or self.text)[:160]
        except (ValueError, AttributeError):
            return self.text[:160].strip()


def key(name, make=None):
    file = KEYS / name                                          # a whole path stays as it is
    if not file.exists():
        file.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
        value = make() if make else secrets.token_hex(20)
        file.touch(mode=0o600)
        file.write_text(value + "\n")
    return file.read_text().strip()


def api(who, method, path, body=None, timeout=60, password=None, host=HOST):
    login = f"Basic {base64.b64encode(f'{who}:{password}'.encode()).decode()}" if password else f"token {key(who + '.token')}"
    line = http.client.HTTPConnection(host, timeout=timeout)
    try:
        line.request(method, "/api/v1" + path, json.dumps(body) if body is not None else None,
                     {"Authorization": login, "Content-Type": "application/json"})
        answer = line.getresponse()
        return Answer(answer.status, answer.read().decode())
    finally:
        line.close()


def must(answer, *also):
    assert answer.ok or answer.status in also, f"{answer.status}: {answer.message}"
    return answer


def token(name, password):
    made = must(api(name, "POST", f"/users/{name}/tokens", {"name": f"m0-{secrets.token_hex(4)}", "scopes": ["all"]}, password=password))
    return made.json["sha1"]


def accounts(*names):
    """Creates the accounts that do not exist yet. Returns the forge's number of each one."""
    admin = lambda *a, **k: run("docker", "exec", "sanad-forge", "forgejo", "admin", "user", *a, **k)
    if not (KEYS / f"{OPERATOR}.token").exists():
        if OPERATOR not in admin("list"):
            admin("create", "--admin", "--username", OPERATOR, "--email", f"{OPERATOR}@platform.invalid",
                  "--password", secret("forge-admin"), "--must-change-password=false")
        key(f"{OPERATOR}.token", lambda: token(OPERATOR, secret("forge-admin")))
    for name in names:
        if not (KEYS / f"{name}.token").exists():
            must(api(OPERATOR, "POST", "/admin/users", {"username": name, "email": f"{name}@platform.invalid",
                 "password": key(name), "must_change_password": False}), 422)
            key(f"{name}.token", lambda: token(name, key(name)))
    return {name: must(api(OPERATOR, "GET", f"/users/{name}")).json["id"] for name in names}


def rule(maintainers, **changes):
    """The contract for the protection of main, with the accounts of the tenant's maintainers."""
    text = (ROOT / "contracts" / "forge-rule.json").read_text()
    return {**json.loads(text.replace('["MAINTAINERS"]', json.dumps(sorted(maintainers)))), **changes}


class Tenant:
    """A tenant's repository <name>/apps, protected, and a local copy to build commits in."""

    def __init__(self, name, members, maintainers=("mona",), protect=True, private=True):
        """members maps an account to read, write or admin. maintainers are the accounts whose approval counts."""
        self.name, self.repo = name, f"{name}/apps"
        must(api(OPERATOR, "POST", "/orgs", {"username": name, "visibility": "private" if private else "public"}))
        must(api(OPERATOR, "POST", f"/orgs/{name}/repos", {"name": "apps", "private": private, "default_branch": "main"}))
        must(api(OPERATOR, "PATCH", f"/repos/{self.repo}", {
            "has_issues": False, "has_wiki": False, "has_projects": False, "has_packages": False, "has_releases": False,
            "allow_merge_commits": True, "allow_rebase": False, "allow_rebase_explicit": False, "allow_squash_merge": False,
            "allow_fast_forward_only_merge": False, "allow_manual_merge": False, "autodetect_manual_merge": False,
            "default_merge_style": "merge"}))
        folder = ROOT / "lab" / "m0" / "repos" / f"{name}.git"
        folder.parent.mkdir(parents=True, exist_ok=True)
        run("git", "init", "-q", "--bare", "-b", "main", folder)
        self.local = Repository(folder)
        readme = self.local.git("hash-object", "-w", "--stdin", stdin="One file per app.\n")
        empty = self.local.git("mktree", stdin="")
        self.first = self.local.commit(self.local.tree_with(empty, "apps/README.md", readme), [], "Start\n", OPERATOR, int(time.time()))
        self.push(OPERATOR, f"{self.first}:refs/heads/main")
        until(lambda: self.main() == self.first and not api(OPERATOR, "GET", f"/repos/{self.repo}").json["empty"],
              "the forge to notice the first push", 30, 0.1)
        for account, permission in members.items():
            must(api(OPERATOR, "PUT", f"/repos/{self.repo}/collaborators/{account}", {"permission": permission}))
        if protect:
            made = must(api(OPERATOR, "POST", f"/repos/{self.repo}/branch_protections", rule(maintainers))).json
            same = lambda a, b: set(a) == set(b) if isinstance(a, list) else a == b          # the forge sorts names its own way
            wrong = {k: made.get(k) for k, v in rule(maintainers).items() if not same(v, made.get(k))}
            assert not wrong, f"the forge made another rule than the contract says: {wrong}"

    @classmethod
    def known(cls, name, repository):
        """A tenant that somebody else has set up. The journal knows its repository."""
        t = cls.__new__(cls)
        t.name, t.repo = name, repository
        folder = ROOT / "lab" / "m0" / "repos" / f"{name}.git"
        run("git", "init", "-q", "--bare", "-b", "main", folder)
        t.local = Repository(folder)
        t.fetch()
        t.first = t.local.git("rev-list", "--max-parents=0", "main")
        return t

    def url(self, who):
        return f"http://{who}:{key(who + '.token')}@{HOST}/{self.repo}.git"

    def push(self, who, *refs, check=True):
        out = self.local.git("push", "-q", self.url(who), *refs, check=False)
        if check and out.returncode:
            raise RuntimeError(out.stderr.strip())
        return out

    def main(self):
        """The commit of main, or None if the branch is gone."""
        answer = api(OPERATOR, "GET", f"/repos/{self.repo}/branches/main")
        return answer.json["commit"]["id"] if answer.ok else None

    def fetch(self):
        self.local.git("fetch", "-q", "--force", self.url(OPERATOR), "refs/heads/main:refs/heads/main")
        return self.local.git("rev-parse", "main")

    def propose(self, commit, topic, who="git-worker", *options):
        """What the Git worker does. Returns the output of the push."""
        return self.push(who, *options, f"{commit}:refs/for/main/{topic}", check=False)

    def proposals(self, state="all", who=OPERATOR):
        """Every proposal. The API leaves out the topic that a proposal was pushed with."""
        found = []
        for page in range(1, 100):
            part = must(api(who, "GET", f"/repos/{self.repo}/pulls?state={state}&limit=50&page={page}")).json
            found += part
            if len(part) < 50:
                break
        return found

    def proposal(self, number, who=OPERATOR):
        return must(api(who, "GET", f"/repos/{self.repo}/pulls/{number}")).json

    def review(self, who, number, event="APPROVED", commit=None):
        body = {"event": event, "body": "" if event == "APPROVED" else "Please change this."}
        if commit:
            body["commit_id"] = commit
        return api(who, "POST", f"/repos/{self.repo}/pulls/{number}/reviews", body)

    def merge(self, who, number, head=None, **more):
        body = {"Do": "merge", "MergeTitleField": f"Merge proposal {number}", **more}
        if head:
            body["head_commit_id"] = head
        return api(who, "POST", f"/repos/{self.repo}/pulls/{number}/merge", body)

    def new_commit(self, app, text=None, parent=None, message=None):
        """Any commit that changes one app file. Checks that need the exact proposal use proposal_commit."""
        parent = parent or self.first
        blob = self.local.git("hash-object", "-w", "--stdin", stdin=text or f"app: {app}\nchange: {secrets.token_hex(6)}\n")
        return self.local.commit(self.local.tree_with(parent, f"apps/{app}.yaml", blob), [parent], message or f"Change {app}\n",
                                 "platform-git-worker", int(time.time()))

    def same_change(self, commit):
        """Another commit with the same content and the same parent. For the forge, an approval of the first one still counts."""
        return self.local.commit(self.local.git("rev-parse", commit + "^{tree}"), [self.local.git("rev-parse", commit + "^")],
                                 "The same change again\n", "platform-git-worker", int(time.time()))

    def open_proposal(self, app, commit=None):
        """Pushes a proposal and returns its number and head, once the forge can merge it."""
        commit = commit or self.new_commit(app)
        out = self.propose(commit, f"op-{app}")
        assert out.returncode == 0, out.stderr
        return int(re.search(r"/pulls/(\d+)", out.stderr)[1]), commit


class Browser:
    """A signed-in web session. It sends what the forge's own pages send."""

    def __init__(self, who):
        self.opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))
        self.post("/user/login", user_name=who, password=key(who))
        assert who in self.get("/user/settings").text, f"{who} is not signed in"

    def _open(self, request):
        try:
            with self.opener.open(request, timeout=60) as answer:
                return Answer(answer.status, answer.read().decode(errors="replace"))
        except urllib.error.HTTPError as exc:
            return Answer(exc.code, exc.read().decode(errors="replace"))

    def get(self, path):
        return self._open(f"http://{HOST}{path}")

    def post(self, path, **form):
        answer = self._open(urllib.request.Request(f"http://{HOST}{path}", urllib.parse.urlencode(form).encode(),
                                                   {"Origin": f"http://{HOST}"}))
        # Some buttons answer with the address of the page that shows the result.
        target = answer.json.get("redirect") if answer.text.startswith("{") else None
        return self.get(target) if target else answer


def page_error(answer):
    """The error that a web page shows, without its markup."""
    shown = re.search(r'<div[^>]*(?:flash-error|negative message)[^>]*>(.*?)</div>', answer.text, flags=re.S)
    text = re.sub(r"<[^>]+>|\s+", " ", shown[1]) if shown else answer.message if answer.text.startswith("{") else ""
    title = re.search(r"<title>(.*?)</title>", answer.text, flags=re.S)
    return html.unescape(" ".join((text or (title[1] if title and answer.status >= 400 else "")).split()))[:160]


def release(namespace, app, number, image="1" * 64, **spec):
    """The Application resource that a request for this app leads to."""
    resource = ref.load("a-first")
    resource["metadata"].update(name=app, namespace=namespace)
    resource["spec"]["image"] = resource["spec"]["image"][:-64] + image
    resource["spec"]["release"]["id"] = f"rel-{number}"
    resource["spec"]["lifecycle"]["id"] = f"lc-{number}"
    resource["spec"].update(spec)
    return resource


def save(name, data):
    evidence(name).write_text(data if isinstance(data, str) else json.dumps(data, indent=1) + "\n")
