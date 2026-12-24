# The command line `sanad`

`sanad` asks the platform for changes and shows what became of them. It uses only the [API](../contracts/openapi.yaml), so it can do exactly what you may do. Build it with `make cli`. The program is then at `lab/bin/sanad`. The [quickstart](quickstart.md) uses it once from the beginning to the end.

## From a request to a running app

1. Sign in. The browser opens Keycloak's page, and `sanad` never sees your password.

   ~~~bash
   sanad auth login
   ~~~

2. Describe the app in a file. Only `image`, `port`, and `resources` are required in `spec`.

   ~~~yaml
   name: payments-demo
   spec:
     image: localhost:5001/approved/demo@sha256:1111111111111111111111111111111111111111111111111111111111111111
     port: 8080
     resources:
       requests: {cpu: 100m, memory: 128Mi}
       limits: {cpu: 500m, memory: 256Mi}
   ~~~

3. Look at the full spec and at what the rules say. This changes nothing.

   ~~~bash
   sanad app plan --tenant team-alpha --file app.yaml
   ~~~

4. Send the request, and follow it to its end.

   ~~~bash
   sanad app create --tenant team-alpha --file app.yaml --watch
   ~~~

An accepted request is not a running app. A maintainer who did not make the request first has to approve its proposal. `sanad` shows the link to it.

## Commands

| Command | What it does |
| --- | --- |
| `sanad auth login` | Signs you in with the browser |
| `sanad auth status` | Shows who is signed in, with tenants and roles |
| `sanad auth logout` | Ends the session |
| `sanad platform status` | Shows whether the platform takes new work |
| `sanad tenant list` | Lists your tenants and roles |
| `sanad app list` | Lists the apps of a tenant |
| `sanad app plan` | Shows what a request would ask for. It changes nothing. |
| `sanad app create` | Requests a new app |
| `sanad app update` | Requests a changed app |
| `sanad app status` | Shows whether an app is Ready, which release serves, and who has to act if something is wrong. `--watch` shows every change. Its *Desired release* is the wanted release of the portal, and its *Serving release* the one that serves. |
| `sanad app history` | Lists the releases, and which of them a rollback can use |
| `sanad app rollback` | Requests an earlier verified release again |
| `sanad app decommission` | Requests that an app is removed from the cluster |
| `sanad app archive` | Requests that the name of a removed app becomes free |
| `sanad operation get` | Shows one operation. `--watch` follows it to its end. |
| `sanad operation list` | Lists the operations of a tenant, newest first |
| `sanad operation close` | Withdraws a request, or stops waiting for a merged release |
| `sanad audit list` | Lists the audit events of a tenant, oldest first |
| `sanad version` | Shows the version of the program |

These commands need an administrator of the platform. The [runbooks](runbooks/) say when to use them.

| Command | What it does |
| --- | --- |
| `sanad admin status` | Shows whether new work is paused, by whom and why, what from before the pause goes on, and what is in the way of opening |
| `sanad admin restrict` | Pauses all new work. `--watch` waits until nothing from before is left. |
| `sanad admin open` | Lets new work begin again |
| `sanad admin tenants` | Lists every tenant with its quota |
| `sanad admin add-tenant` | Writes down that somebody wants a tenant. `make tenant` sets it up. |
| `sanad admin quota` | Sets the quota of a tenant. `--watch` waits until the cluster has it. |
| `sanad admin revoke` | Revokes an image for good. `--watch` waits until no Pod can start with it. |
| `sanad admin revocations` | Lists the revoked images, and which apps need one of them |
| `sanad admin changes` | Lists what was changed in the settings, tenants, roles, and images, newest first |

Every command explains its flags with `--help`.

- **A change builds on a release.** `app update` takes the app's current release as its base. If you prepared the change for an earlier one, name that with `--base`. The platform refuses a request whose base is no longer current.
- **What cannot be undone has to be confirmed.** `app decommission` and `app archive` ask for the name of the app once more, and `admin revoke` for the first 12 characters of the digest. In a script, give them with `--confirm`.

## In scripts

- **Answers.** With `--output json`, the standard output holds one JSON document in one line. It is the API's own answer, so [`openapi.yaml`](../contracts/openapi.yaml) describes it. With `--watch`, there is one line for each change, and the last one is the newest state. The answer of `sanad app status` has the whole configuration of the app in `spec`, and a change can start from it.
- **Problems.** If something goes wrong, the document is a problem with a `code` and a `title`. Most come from the API. `sanad` adds the codes `usage`, `no_answer`, and `unexpected`.
- **Lost answers.** `sanad` repeats a request for 45 seconds if there is no answer. If that does not help, the problem has the fields `idempotencyKey` and `recoveryEpoch`. Send the same request again with `--idempotency-key` and `--recovery-epoch`, and with the same `--base` if it has one. The platform then finds the first request again and never carries it out twice.
- **Sign-in.** A job without a person puts an access token into the variable `SANAD_TOKEN`. Then `sanad` uses no session.

| Variable | Meaning |
| --- | --- |
| `SANAD_TENANT` | The tenant, if `--tenant` is missing |
| `SANAD_API` | The address of the API, for `auth login` and together with `SANAD_TOKEN` |
| `SANAD_ISSUER` | The address of the identity provider, for `auth login` |
| `SANAD_TOKEN` | An access token instead of a session |

### Exit codes

| Code | Meaning |
| --- | --- |
| 0 | It worked. With `--watch`, the operation has ended as Ready, Deleted, or Archived. |
| 1 | Something unexpected happened. |
| 2 | The command line or the file is wrong. |
| 3 | Nobody is signed in, or the role does not allow it. |
| 4 | There is no such thing, or you may not see it. |
| 5 | The platform's rules do not allow it. `app plan` also ends like this if a value breaks a rule. It does not look whether the name is taken, because the same file can be for a new app or for a change. |
| 6 | It does not fit the current state. For example, another operation of the app is open. |
| 7 | The platform gives no answer, or it takes no new work at the moment. Try again later. |
| 8 | The operation has ended without success. Only with `--watch`. |
| 9 | The time from `--timeout` is over, and the operation is still open. |
| 130 | Somebody has interrupted the command. An operation goes on without it. |
