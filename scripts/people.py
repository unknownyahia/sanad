#!/usr/bin/env python3
"""Creates the people of the lab in Keycloak, each with a random password.

    scripts/people.py dana mona omar rita lina   # `make services` runs this

A password is kept in lab/secrets/keycloak/<name>. Somebody who exists already keeps their
account and their password. `make tenant` gives people their roles.
"""
import json
import pathlib
import secrets
import sys
import urllib.error
import urllib.parse
import urllib.request

ROOT = pathlib.Path(__file__).resolve().parent.parent
SECRETS = ROOT / "lab" / "secrets"
ADDRESS, REALM = "http://127.0.0.1:8080", "sanad"
ISSUER = f"{ADDRESS}/realms/{REALM}"


def secret(file):
    """The text of a file in lab/secrets, which is created with a random value if it is missing."""
    file = SECRETS / file
    if not file.exists():
        file.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
        file.touch(mode=0o600)
        file.write_text(secrets.token_hex(20) + "\n")
    return file.read_text().strip()


def call(method, path, body=None, token=None, form=None):
    data = urllib.parse.urlencode(form).encode() if form else json.dumps(body).encode() if body is not None else None
    head = {"Content-Type": "application/x-www-form-urlencoded" if form else "application/json"}
    if token:
        head["Authorization"] = f"Bearer {token}"
    with urllib.request.urlopen(urllib.request.Request(ADDRESS + path, data, head, method=method), timeout=30) as answer:
        text = answer.read()
    return json.loads(text) if text else None


def administrator():
    """A token of Keycloak's own administrator, which lasts for a minute."""
    password = (SECRETS / "keycloak.env").read_text().strip().split("=", 1)[1]
    return call("POST", "/realms/master/protocol/openid-connect/token",
                form={"client_id": "admin-cli", "grant_type": "password", "username": "admin", "password": password})["access_token"]


def subject(name, token=None):
    """The ID that Keycloak gives a person in every token, or None if there is no such account."""
    found = call("GET", f"/admin/realms/{REALM}/users?exact=true&username={urllib.parse.quote(name)}", token=token or administrator())
    return found[0]["id"] if found else None


def create(name, token):
    """Returns whether the account is new."""
    if subject(name, token):
        return False
    call("POST", f"/admin/realms/{REALM}/users", {
        "username": name, "enabled": True, "firstName": name.capitalize(), "lastName": "Lab", "email": f"{name}@platform.invalid", "emailVerified": True,
        "credentials": [{"type": "password", "value": secret(f"keycloak/{name}"), "temporary": False}]}, token)
    return True


if __name__ == "__main__":
    if not sys.argv[1:] or sys.argv[1].startswith("-"):
        sys.exit(__doc__)
    try:
        admin = administrator()
        for person in sys.argv[1:]:
            print(f"{person}: {'created' if create(person, admin) else 'exists already'}")
    except urllib.error.HTTPError as exc:
        sys.exit(f"Keycloak answered {exc.code}: {exc.read().decode(errors='replace')[:300]}")
