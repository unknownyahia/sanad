# Design

This page says what Sanad guarantees, how it does that, and why it is built this way. [The architecture in one figure](architecture/README.md) follows one change through all the parts, and [Internals](internals.md) has the steps of each process. If you have only a few minutes, read the guarantees and then [the decisions](#decisions).

[Guarantees](#guarantees) · [Parts](#parts) · [The way of a change](#the-way-of-a-change) · [States](#states-of-an-operation) · [API](#answers-of-the-api) · [Proof](#proof-of-the-running-release) · [Life of an app](#life-of-an-app) · [Security](#security) · [Recovery](#loss-and-recovery) · [Fixed values](#fixed-values) · [Decisions](#decisions)

## Guarantees

A developer asks for a change of an app, somebody else approves it, and the platform brings it into a Kubernetes cluster. The following holds even when a process is killed, an answer is lost, or a store has to come back from a copy.

| Guarantee | How |
| --- | --- |
| A second person has approved every release. | The approved state is the branch `main` in Git. Only the merge service can change it, and it merges only what a maintainer has approved who did not ask for it. [One narrow case](known-limits.md#what-to-know-before-you-rely-on-it) is known. In an [emergency](internals.md#emergency-change), an operator can open a way past this, and the history shows it. |
| Every running version leads back to its request. | Each Pod carries the ID of its release, and this ID contains the one of the request. The request has the person who asked, the person who approved, the merged commit and the image. |
| A request is carried out once. | It comes with a key. Whoever repeats it gets the first one back, also after a lost answer. |
| `Ready` is proven. | Git, the app's object in the cluster, and its Pods all have to show this release. |
| A removed app stays removed. | The decision is in a ledger outside the cluster, and the cluster refuses every older spec. |
| Running apps do not need the platform. | While one of its processes or stores is away, changes wait. The controller in the cluster needs nothing but Kubernetes. |
| Nothing is guessed after a loss. | Each store gets back what another one proves. A report names the rest, and a person decides. |

This works for one kind of app: an HTTP service that keeps no data of its own and that only the apps of its own team can reach. There is one cluster, one Git forge, one sign-in service and one registry. Each team is a tenant with its own namespace, quota and repository. [Known limits](known-limits.md) says what is missing.

## Parts

~~~mermaid
flowchart LR
    Dev[Developer] --> Client[Command line or portal]
    Client --> API[API]
    API <--> Journal[(Journal)]
    Journal <--> Worker[Git worker]
    Worker -- proposes --> Git[(Tenant repository)]
    Reviewer[Maintainer] -- approves --> Git
    Journal <--> Merge[Merge service]
    Merge -- checks and merges --> Git
    Merge --> Ledger[(Recovery ledger)]
    Merge --> Lists[Lists of apps and images]
    Git --> Argo[Argo CD]
    Argo --> Admission[Admission]
    Lists --> Admission
    Admission --> App[Application]
    App --> Controller[Application controller]
    Controller --> Pods[Deployment, Service, Pods]
    Argo --> Observer[Status observer]
    App --> Observer
    Pods --> Observer
    Observer --> Journal
~~~

Each store is the authority for one thing. If two of them differ, this table says which one counts.

| Store | What it decides | Who changes it |
| --- | --- | --- |
| `main` in a tenant's repository | The approved spec of each app, and whether a request has merged. Each app has one file. | Only the merge service |
| Forge (Forgejo) | What was proposed, and who has approved it | The Git worker proposes, and maintainers review |
| Journal (PostgreSQL) | Requests, their states and deadlines, roles, and the audit trail | Each process, through functions in the database that allow only its own steps |
| Recovery ledger, a Git repository that belongs on another computer | Which apps are retired or archived, which images are approved or revoked, the recovery epoch, and a record of every merge | The merge service adds to it. Nothing can be taken back. |
| Cluster | What runs now | Argo CD applies the approved specs, and the application controller makes the other objects from them |

The cluster also has two lists, `app-lifecycles` in each tenant's namespace and `image-decisions` for all of them. The admission rules, which Kubernetes asks before it stores an object, read these lists. Both are copies of the ledger, and the merge service corrects them when they differ from it.

Each process has its own login for every store that it uses, with only the rights that its steps need. [Internals](internals.md#the-processes) lists the processes.

## The way of a change

1. **Accept.** The API checks the token and the role, writes out every default of the spec, and applies the platform's rules. One transaction then stores the request as an operation, with its first audit event, a job for the Git worker, and the reservation of the app. Only after that does the client get the ID of the operation. The request comes with a key that the client has made. The same key with the same content returns the first operation, and with other content it is refused.
2. **Propose.** The Git worker makes one commit from the stored request alone, and pushes it as a proposal, which is the forge's pull request. The commit starts from the last merge of this app. So every retry makes the same commit, even if `main` has moved on.
3. **Approve.** A maintainer reviews the proposal in the forge. An approval counts for this commit only, and only if this person did not make the request. All forge accounts of one person count as that person. While the requester's own approval stands, nothing merges. If a maintainer asks for changes, the operation ends as `Rejected`.
4. **Merge.** The merge service merges one proposal at a time in each repository. It first compares `main` with the last merge that it recorded, and stops there if somebody else has changed it. Then it claims the operation by moving it from `AwaitingApproval` to `Merging`. A withdrawal, a rejection and a passed deadline need the same row of the journal, so exactly one of them wins. While it holds the claim, it reads the commit, `main`, the rules, the image and the reviews again. Then it asks the forge to merge exactly this commit, and checks that the new commit on `main` has the parents and the content that it should have.
5. **Record.** The merge service copies `main` to a mirror on the recovery store and adds a record of the merge to the ledger: who asked, who approved, the commits, the version of the rules, and the image. The operation goes on only after that.
6. **Observe.** Argo CD applies the approved spec, and the application controller turns it into Pods. The status observer compares both with the release, and ends the operation.

[`test_merge_rules.py`](../contracts/tests/test_merge_rules.py) holds the exact behavior of steps 2 to 4. The Go code has to pass the same cases.

## States of an operation

An operation is one change of one app, and an app has one open operation at a time. In the journal, this reservation is a unique index over the open operations. So the transaction that ends an operation also frees the app. The [migrations](../migrations/) hold every state and every change between two states, with the process that may make it and the evidence that it has to bring. The database refuses everything else.

~~~mermaid
stateDiagram-v2
    [*] --> Accepted
    Accepted --> PreparingChange
    PreparingChange --> AwaitingApproval
    AwaitingApproval --> Merging: merge service claims
    Merging --> AwaitingApproval: a check failed
    Merging --> Approved
    Merging --> ReconciliationRequired: answer lost
    ReconciliationRequired --> Approved
    ReconciliationRequired --> AwaitingApproval
    Approved --> Syncing: merge recorded
    Syncing --> Progressing
    Syncing --> Blocked
    Progressing --> Blocked
    Blocked --> Syncing
    Blocked --> Progressing
    AwaitingApproval --> ClosedBeforeMerge
    ReconciliationRequired --> ClosedBeforeMerge: not on main
    Progressing --> Succeeded
    Progressing --> ClosedAfterMerge
    Blocked --> ClosedAfterMerge: deadline or maintainer
    ClosedBeforeMerge: Rejected, Cancelled, Conflict or Failed
    Succeeded: Ready, Deleted or Archived
    ClosedAfterMerge: Failed, Degraded or Superseded
~~~

The diagram shows the main ways. The tables are complete.

| Open state | What is true, and what can follow |
| --- | --- |
| `Accepted` | The request and the reservation are stored. Next is `PreparingChange`, or the end as `Cancelled`. After a restore, `ReconciliationRequired` if `main` holds the change already. |
| `PreparingChange` | The Git worker is making the proposal. Next is `AwaitingApproval`, or the end as `Cancelled`, `Conflict` or `Failed`. After a restore, `ReconciliationRequired` if `main` holds the change already. |
| `AwaitingApproval` | The forge has the recorded proposal. Next is `Merging`, or the end as `Rejected`, `Cancelled`, `Conflict` or `Failed`. After a restore, `ReconciliationRequired` if `main` holds the change already, or `PreparingChange` if the forge has lost the proposal. |
| `Merging` | The merge service holds this operation and the only merge claim of the repository. Next is `Approved`. It goes back to `AwaitingApproval` if a check fails or the forge refuses, ends as `Conflict` if the app has another release by now, and becomes `ReconciliationRequired` if the answer is lost. |
| `ReconciliationRequired` | Nobody knows yet whether the merge took place. It becomes `Approved` if `main` shows the merge. Otherwise it goes back to `AwaitingApproval`, or ends as `Rejected`, `Cancelled`, `Conflict` or `Failed`. |
| `Approved` | The merge is confirmed. Next is `Syncing`, as soon as the mirror and the ledger have it. After a restore, it ends as `Superseded` if a later merge of the same app is proven. |
| `Syncing` | The merged change is on its way into the cluster. Next is `Progressing`, `Blocked` or `ObservationUnknown`, or the end as `Failed` or `Superseded`. |
| `Progressing` | The cluster has the change and carries it out. It ends as `Ready`, `Deleted`, `Archived`, `Degraded`, `Failed` or `Superseded`, or becomes `Blocked` or `ObservationUnknown`. |
| `Blocked` or `ObservationUnknown` | Something is in the way, or nobody can see the app. The operation has a reason. It moves between `Blocked` and `ObservationUnknown`, goes back to `Syncing` or `Progressing`, or ends as `Failed`, `Degraded` or `Superseded`. |

| Final state | What was proven |
| --- | --- |
| `Ready` | This release serves with all its replicas. |
| `Deleted` | Nothing of the app runs any more, and the ledger says that it is retired. |
| `Archived` | The ledger says so, no older request can still arrive, and the app's object is gone. |
| `Rejected` or `Cancelled` | A reviewer refused it, somebody withdrew it, or its time for a review was over, each before a merge had begun. |
| `Conflict` | The app has another release than the one that the request was made for, and no merge of this operation can be running. |
| `Failed` or `Degraded` | Before the merge, `Failed` means that the image was refused. After it, both need the merge commit, Argo CD's result and a look at the Pods. `Failed` means that the release never reached them, and `Degraded` that it did. |
| `Superseded` | Another commit has replaced this release on `main`, for example in an emergency. A normal request cannot do that, because the app is reserved. After a restore, it also ends a merge whose outcome the journal has lost. |

[What an app needs, and what its states mean](apps.md#the-states-of-a-request) says who has to act in each state, and explains every reason.

**Deadlines.** A request has 72 hours to be approved. Then it ends as `Cancelled`. After the merge, the release has 15 minutes, and then it ends as `Failed` or `Degraded` as soon as the evidence is complete. A maintainer can end this wait earlier. So a release that never gets ready cannot hold its app for long, and the way to a rollback is free.

**Lost answers.** When the answer to a merge is lost, the merge can still arrive. The operation keeps its claim as `ReconciliationRequired` until no old call can be running any more. Then `main` tells whether it took place. The forge's own word about a proposal does not count, because a proposal can show as open after it has merged.

**Rollback.** A rollback is a new request with the spec of an older release, and it needs a review like any other. That release has to belong to the same [lifecycle](#life-of-an-app) of the app and to have been `Ready`, and today's rules and its image still have to allow it.

## Answers of the API

[`openapi.yaml`](../contracts/openapi.yaml) is the complete reference, and both clients use it. A new request gets `202` with a `Location`. A repeated one gets `200` with the same operation, whatever has become of it. `POST /v1/operations/{id}/close` ends an open operation: before the merge it withdraws the request, and after the merge a maintainer stops waiting with it. An error has the form of [RFC 9457](https://www.rfc-editor.org/rfc/rfc9457.html) and one of these codes.

| HTTP status | Code, and what the client does next |
| --- | --- |
| `400`, `413`, `415` | `invalid_request`, `request_too_large`, `unsupported_media_type`: correct the request. A missing key or [epoch](#loss-and-recovery) belongs here too. |
| `401`, `403`, `404` | `unauthenticated`: sign in again. `forbidden`: ask for the role. `not_found`: it does not exist, or belongs to a tenant in which the person has no role. |
| `409`, about repeating | `idempotency_conflict`: the key was used for something else. `idempotency_expired`: the key is too old. `recovery_reconciliation_required`: the key is from before a loss, so look into the app's history first. |
| `409`, about the app | `app_operation_in_progress`: follow or close the open operation. `base_revision_conflict`: the app has another release by now. `lifecycle_conflict`: the app was removed, or the name is still taken. `merge_started`: read the operation again in a moment. `operation_closed`: it has ended. |
| `409`, for an administrator | `write_mode_conflict`: the platform cannot be opened yet, and the answer says why. |
| `422` | `invalid_spec`, `policy_denied`: correct the values that the answer lists. `rollback_ineligible`: choose another release. |
| `429`, `503` | `throttled`: wait as long as `Retry-After` says. `dependency_unavailable`, `restricted_mode`: send the same request again later, with the same key and epoch. |
| `500` | `internal_error`: send the same request again, with the same key and epoch, and report the ID in the answer. |

## Proof of the running release

The ID of a release comes from the operation that made it, so every approved change has its own, also a rollback. The controller writes it on every Pod, together with a fingerprint of the spec. If an app goes from A to B and back to A, the first and the third release have the same fingerprint and different IDs, so nobody can take one for the other. [`contracts/fixtures/`](../contracts/fixtures/) has this case with its exact output.

An operation becomes `Ready` when three observations agree:

| Observation | What has to be true |
| --- | --- |
| Argo CD | It has looked within the last 30 seconds. This app's own entry is `Synced`, at the merge commit or at a later commit of `main` in which the app's file is the same. The tenant's other apps play no part. |
| `Application`, the app's object in the cluster | It has this lifecycle, this release and the expected fingerprint, and the controller has reported this release for the current version of the object. |
| Pods | The Deployment belongs to this object and carries this release. All wanted replicas are updated and available, none of an older release is left, and for each there is a ready Pod with this release and this fingerprint. |

An older observation does not count. After 30 seconds without a new one, the health of the app is `Unknown`, and the last known one stands beside it.

## Life of an app

The ID of a lifecycle comes from the request that created the app. The spec holds it from the first proposal on, and it never changes. The merge service writes each decision about it, `active`, `retired` or `archived`, first into the ledger and then into the tenant's list `app-lifecycles`. A decision can only move forward. Admission asks the list about every changed spec, and the controller asks it before it carries a new one out. If the list is missing, both refuse, and what runs already stays.

| Step | What protects it |
| --- | --- |
| Remove | A reviewed request turns the spec into `Decommissioned`. Once it has merged, the lifecycle is `retired`, and admission accepts no active spec of it any more. The controller then takes the Pods down and deletes the rest. |
| Archive | A second reviewed request takes the app's file away from `main`. When Argo CD has seen that, the lifecycle is `archived`, and admission accepts no spec of it at all. The merge service tries the old spec until it is refused, waits for one more minute, and only then deletes the object. |
| Use the name again | The name stays taken until the archive is complete. A new app then gets a new lifecycle, and the old one stays refused. |
| Restore | The lists are made again from the ledger before anything new is admitted. So an old commit or an old copy of the journal cannot bring the app back. |

The minute is there for one case. Admission may have let a create through just before the list changed, and it can still arrive until its request times out.

No other way through the platform removes an app. A normal change may not take a file away, and Argo CD may not delete anything.

## Security

| Boundary | How it is kept |
| --- | --- |
| Sign-in | People sign in at one OpenID Connect service, with the authorization code flow and PKCE, so neither the command line nor the portal sees a password. The API checks the type, issuer, audience, signature and expiry of every token. A person is the pair of issuer and subject. The name that people see decides nothing. |
| Roles | Developers ask for changes, maintainers approve, and auditors read. [The exact rights](apps.md#who-may-do-what) are in the journal, and the API reads them at every request, so a role that was taken away is gone at once. Somebody without a role in a tenant gets the same answer as for one that does not exist. |
| Processes | Proposing and merging are two accounts in the forge. In the journal, each process can only call the functions for its own steps. In the cluster, the observer can only read. The merge service changes the two lists and the quotas, tries out old specs for an archive, and deletes archived apps. |
| Recovery store | The platform holds two keys for it, and each of them starts a script there instead of a shell. One key reads the ledger and adds records, commits and images. The other adds backups. Neither can take back or delete what is there, and the script alone decides which backups are old enough to go. |
| Workloads | A tenant's namespace has the restricted Pod Security level and a quota. Its Pods reach each other and the cluster's DNS, and nothing else. They get no token for the API server. |
| Repositories | People can only read them. The forge tells everybody with an account whether a name exists, so the name of a tenant's repository ends at random. |
| Secrets | A spec names a Secret in the tenant's namespace. Its value never reaches Git, the journal, or an answer of the API. |

**Argo CD** comes with the right to change everything in the cluster. The platform takes that away. Argo CD can read the `Application` objects, and it applies the specs of each tenant as that tenant's own account, `tenant-sync`, which can write only these objects in this namespace and cannot delete them. If somebody switches these accounts off, nothing gets synced any more, because Argo CD has no rights of its own to fall back on.

**Images.** Before the first release with an image merges, the merge service checks its signature and the record of its build, and copies it to the recovery store. Then it writes the decision into the ledger and into the list `image-decisions`. Admission refuses every image that is not on the list as approved, for each app and for each single Pod.

**Revocation.** An administrator can revoke an image, and that is final. From then on no new Pod starts with it, even if a worker still has it, or if the autoscaler asks. Pods that run go on, and the app shows the reason `image_revoked`. An app with a revoked image can still be changed to another image, or removed.

## Loss and recovery

There is no common snapshot of all stores. Each one is copied in its own way, and every merge writes its own proof.

| What | How it is copied | What a loss can cost at most |
| --- | --- | --- |
| Journal | Its log goes to the recovery store all the time, and a copy of the whole database once a day | The requests of about 75 seconds |
| `main` of every tenant | To a mirror, with a record in the ledger, before the operation goes on | A merge of the last few seconds, which the journal still shows as open |
| Images with their signatures | Before the image is approved | Nothing that an approved release needs |
| Decisions about apps and images, recovery epoch | Written into the ledger before they count | Nothing |
| Accounts, open proposals and settings of the forge | A copy once a day, while the forge stands still for it | A day. Open proposals are made again from the journal, and need a new approval. |

**The ledger** accepts only additions to its history, so an old copy cannot replace a newer one. New work stops if the ledger belongs to another environment, or lacks the last position that the platform has relied on. If several copies are left after a loss, the one that contains the others counts. If they contradict each other, a person has to decide.

**The recovery epoch** is a number with a random part, and each recovery begins a new one. A request names the epoch in which its key was made. If an old client repeats a request from before a loss, it gets the first operation back, or it is told that the journal has forgotten it. It never starts the same work a second time by accident.

**The write mode** says how far the platform is open:

| Mode | What happens |
| --- | --- |
| `open` | Everything |
| `restricted` | No new requests, proposals or merges. What has merged is recorded, synced and observed, and open requests can be withdrawn. |
| `recovery` | The stores are being compared, and nothing else changes an operation. |

A journal that came back from a copy closes itself at the first login, so no process can work with old data. The recovery then compares every merge in the repositories with the journal and the ledger, and ends in the mode `restricted`. An administrator reads its report and opens the platform. The [runbook](runbooks/restore.md) has the commands, and [Internals](internals.md#restore-of-the-platform) what they do.

## Fixed values

A test compares most of these answers with the files that set them.

| Question | Answer | Set in |
| --- | --- | --- |
| What is the API group? | `sanad.internal`, from the product's name. The ending `.internal` is [reserved for private use](https://datatracker.ietf.org/doc/html/draft-davies-internal-tld-06), so it needs no domain and cannot clash with a public one. | [`application-crd.yaml`](../deploy/base/application-crd.yaml) |
| What are the IDs? | `rel-<operation ID>` for a release, and `lc-<ID of the operation that created the app>` for a lifecycle | [`0001_journal.sql`](../migrations/0001_journal.sql) |
| What is a valid idempotency key? | A UUIDv7 that is at most 7 days old | `0001_journal.sql` |
| How long are the deadlines? | 72 hours for review, 15 minutes for the rollout, and 300 seconds for `progressDeadlineSeconds` | `0001_journal.sql`, [`reference.py`](../contracts/tests/reference.py) |
| When is an observation too old? | After 30 seconds | `reference.py`, `0001_journal.sql` |
| What is the normal form of a spec? | CPU in `m`, memory in `Mi`, and every default written out. The fingerprint is the SHA-256 of its canonical JSON without the two IDs. | `reference.py` |
| What is in a tenant's repository? | `apps/<app>.yaml` for each app, and `apps/README.md`, so that the folder never disappears | [`tenant.yaml`](../deploy/base/tenant.yaml) |
| Where does a proposal start? | From the merge commit of the app's current release, or for a new app from the repository's first commit | `test_merge_rules.py` |
| How is it merged? | With a merge commit. `main` is the first parent, and the reviewed commit is the second. | `test_merge_rules.py` |
| How does Argo CD learn of a merge? | It polls every 10 seconds and can need twice that long | [`argocd.yaml`](../deploy/base/argocd.yaml) |
| How long does Argo CD retry? | Without limit, at most 30 seconds apart | `tenant.yaml` |
| How does Argo CD compare? | By itself, without asking the API server | `tenant.yaml` |

## Decisions

Each of these had an alternative that looked simpler. The last column says what the choice costs.

| Decision | Why | Price |
| --- | --- | --- |
| **People approve, and only the merge service merges.** | A green check in the forge can be out of date when somebody presses the button. The merge service checks everything at the moment of the merge, with rules and credentials that no proposal can change. [`check_merge_protocol.py`](../contracts/tests/check_merge_protocol.py) goes through every order of events for both designs, and only this one passes. | Nothing merges while this process is away, and it holds more rights than any other. |
| **The database enforces the steps.** | The states, the reservation and the rights of each process are constraints and functions in PostgreSQL. A bug in one process cannot make a step of another one, and of two rivals only one gets the row. | Important rules are written in SQL. Changing them needs a migration, and testing them a real PostgreSQL. |
| **Only `main` tells whether something has merged.** | When a merge call is cut, the forge can merge the proposal and still show it as open. | After a lost answer, the app waits for about a minute. The forge can later show the proposal as closed without a merge, although the change is live. |
| **A proposal depends only on the stored request.** | Every retry makes the same commit. So a killed worker or a lost answer does no harm, and the worker can simply try again. | Proposals start from the app's last merge and are usually behind `main`, so the forge's own check for that stays off. |
| **Every Pod carries the ID of its release.** | A later release can have the same image and the same settings as an earlier one. Only the ID tells the two apart. | Every change replaces all Pods, even one that only asks for another number of them. |
| **The ledger is a Git repository on another computer, written before a decision counts.** | After a loss, it proves what was approved without the journal and without the forge. Git already has what this needs: a push either adds to the history or fails, and of two copies it shows which one is older. | While that computer is away, approved requests wait. |
| **Images are checked before the merge, and the cluster only reads a list.** | A new Pod needs no answer from the registry or from a check of signatures, as long as its worker has the image. No policy engine has to run in the cluster. | The list has to be kept equal to the ledger. The first release with a large image waits until the copy is done. |
| **Argo CD runs without its web server, and has no rights of its own.** | The full installation would add a server, a second sign-in, and an account that can read every Secret. With one account for each tenant, a mistake in one tenant's settings cannot reach another tenant. | Syncing as such an account is a beta feature in Argo CD 3.6. |
| **Argo CD compares by itself, and never gives up.** | If it asked the API server, one change that admission refuses would stop every app of the tenant. By default it gives up on a commit after five retries, and a release that was refused for longer would never arrive. | It goes on trying a refused change until somebody corrects it. |
| **An app is removed in two reviewed steps.** | An old commit, a slow request or a restored copy must not bring it back. So the decision is in the ledger before anything is deleted, and the last object goes only when no old request can arrive any more. | It takes two approvals, and the name is free only after the second step. |
| **The controller depends on nothing but Kubernetes.** | It keeps the apps as they were approved while the journal, the forge or the merge service is away. | The platform has a controller of its own to write, test and run, with two replicas and an elected leader. |
| **Every request names the recovery epoch.** | After a loss, a client may repeat a request that is on `main` already, while the journal has forgotten it. The old epoch gives it away. | A client has to ask for the epoch before it makes a key, and keep both until it has an answer. |
| **An emergency change is put back, and then requested normally.** | `main` has to hold what the platform has recorded. Otherwise the next release would undo the change without anybody noticing. So the platform cannot be opened before `main` is as it was. | The change is made twice, once in the emergency and once as a request with a review. |
| **The portal is a Go program that sends plain HTML.** | It only shows what the API says. A framework in the browser would bring a second language, a build of its own, and hundreds of packages that somebody has to watch. | Every step loads a new page, and an open page has to ask for news every few seconds. |
