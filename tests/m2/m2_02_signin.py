#!/usr/bin/env python3
"""Package 2.2: the API with tokens of the real Keycloak.

    tests/m2/m2_02_signin.py            # needs `make services`, about a minute

The Go tests try every wrong token that somebody can make. This one shows that the lab's
Keycloak and the API agree: a person signs in as with a browser, and the API takes exactly
the token that is meant for it. Two clients that exist only during this run give a token for
another audience, and one that ends after two seconds.
"""
import json
import time

import lab
from lab import call, part, people, tokens
from lib import check, main

REALM = f"/admin/realms/{people.REALM}"
made = []


def client(name, audience, seconds=300):
    """A copy of the command line's client with other settings."""
    admin = people.administrator()
    good = people.call("GET", f"{REALM}/clients?clientId=sanad-cli", token=admin)[0]
    mappers = [{**{k: v for k, v in m.items() if k != "id"}, "config": {**m["config"], **({"included.custom.audience": audience} if "included.custom.audience" in m["config"] else {})}}
               for m in good["protocolMappers"]]
    people.call("POST", f"{REALM}/clients", {**{k: v for k, v in good.items() if k not in ("id", "protocolMappers")}, "clientId": name, "protocolMappers": mappers,
                                             "attributes": {**good["attributes"], "access.token.lifespan": str(seconds)}}, admin)
    made.append(name)
    return name


@check("a person signs in with a browser, a code and PKCE, and gets an access token for this API")
def _():
    global journal, dana, alpha, beta
    lab.build("platform-api")
    journal = lab.journals.database("m2_02")
    ids = [journal.one("operator", "INSERT INTO platform.tenants (name, namespace, repository, first_commit, status) VALUES (%s, %s, %s, %s, 'Active') RETURNING id",
                       name, name, name + "/apps", "f" * 40) for name in ("alpha", "beta")]
    for name, tenant, role in (("dana", ids[0], "developer"), ("omar", ids[1], "developer")):
        who = journal.one("operator", "INSERT INTO platform.principals (issuer, subject, name) VALUES (%s, %s, %s) RETURNING id", people.ISSUER, lab.subject(name), name)
        journal.sql("operator", "INSERT INTO platform.memberships VALUES (%s, %s, %s)", tenant, who, role)
    lab.api(journal)
    dana = tokens("dana")
    header, claims = part(dana["access_token"], 0), part(dana["access_token"], 1)
    missing = {"iss", "exp", "aud", "sub", "client_id", "iat", "jti"} - set(claims)
    assert header["typ"] == "at+jwt" and claims["aud"] == "sanad-api" and not missing, (header, sorted(claims))
    assert dana["expires_in"] == 300, dana["expires_in"]
    status, found = call("GET", "/v1/tenants", dana["access_token"])
    assert (status, found) == (200, {"items": [{"name": "alpha", "roles": ["developer"]}]}), (status, found)
    return f"type {header['typ']}, signed with {header['alg']}, valid for {dana['expires_in']} s, with every claim that RFC 9068 requires"


@check("a member of one tenant gets 404 for the other one, in the same words as for a tenant that does not exist")
def _():
    body = {"name": "web", "spec": {"image": "localhost:5001/approved/fixture@sha256:" + "1" * 64, "port": 8080, "resources": {
        "requests": {"cpu": "10m", "memory": "16Mi"}, "limits": {"cpu": "100m", "memory": "32Mi"}}}}
    omar = lab.Person("omar")
    status, theirs = omar.request("/v1/tenants/beta/applications", body)
    assert status == 202, (status, theirs)
    seen = []
    for real, fake in ((f"/v1/operations/{theirs['id']}", "/v1/operations/11111111-1111-4111-8111-111111111111"),
                       ("/v1/tenants/beta/applications/web", "/v1/tenants/gamma/applications/web"), ("/v1/tenants/beta/operations", "/v1/tenants/gamma/operations")):
        answers = [call("GET", path, dana["access_token"]) for path in (real, fake)]
        for status, text in answers:
            text.pop("correlationId")
            assert status == 404 and text["code"] == "not_found", (real, status, text)
        assert answers[0] == answers[1], answers
        seen.append(real.split("/")[2])
    assert omar.call("GET", f"/v1/operations/{theirs['id']}")[0] == 200
    return f"{len(seen)} pairs of answers, each the same"


@check("the ID token of the same sign-in, a refresh token and no token are refused")
def _():
    kinds = {name: call("GET", "/v1/tenants", dana[name]) for name in ("id_token", "refresh_token")}
    kinds["none"] = call("GET", "/v1/tenants")
    for name, (status, text) in kinds.items():
        assert status == 401 and text["code"] == "unauthenticated", (name, status, text)
    return ", ".join(f"{name}: {status}" for name, (status, _) in kinds.items())


@check("a token for another audience is refused, although Keycloak signed it for the same person")
def _():
    found = tokens("dana", client("m2-other-audience", "another-api"))["access_token"]
    claims = part(found, 1)
    assert part(found, 0)["typ"] == "at+jwt" and claims["aud"] == "another-api" and claims["sub"] == part(dana["access_token"], 1)["sub"], claims
    status, text = call("GET", "/v1/tenants", found)
    assert status == 401 and text["code"] == "unauthenticated", (status, text)


@check("a token works until it ends, and not a second longer")
def _():
    found = tokens("dana", client("m2-short-life", "sanad-api", seconds=2))["access_token"]
    first, end = call("GET", "/v1/tenants", found)[0], part(found, 1)["exp"]
    assert first == 200, first
    time.sleep(max(0, end + 1 - time.time()))
    status, text = call("GET", "/v1/tenants", found)
    assert status == 401 and text["code"] == "unauthenticated", (status, text)


@check("a role that is taken away counts from the next request on, with the same token")
def _():
    path = "/v1/tenants/alpha/applications"
    before = call("GET", path, dana["access_token"])[0]
    journal.sql("operator", "DELETE FROM platform.memberships USING platform.principals p WHERE principal_id = p.id AND p.name = 'dana'")
    after, text = call("GET", path, dana["access_token"])
    assert (before, after, text["code"]) == (200, 404, "not_found"), (before, after, text)


@check("the API's log names no token, and the two extra clients are gone again")
def _():
    admin = people.administrator()
    for name in made:
        people.call("DELETE", f"{REALM}/clients/{people.call('GET', f'{REALM}/clients?clientId={name}', token=admin)[0]['id']}", token=admin)
    log = lab.evidence("platform-api.log").read_text()
    assert "eyJ" not in log and dana["access_token"][-40:] not in log, "a token is in the log"
    left = [c["clientId"] for c in people.call("GET", f"{REALM}/clients", token=admin) if c["clientId"].startswith("m2-")]
    assert not left, left
    refused = [json.loads(line)["reason"] for line in log.splitlines() if '"refused a token"' in line]
    return f"it gives a reason for each of {len(refused)} refused tokens"


if __name__ == "__main__":
    main()
