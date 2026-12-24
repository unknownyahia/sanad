# Internals

This page says how each process of the platform works, step by step. [Design](design.md) says what all of it is for, and explains the words. Where a comment in the code names a step, it means the numbers on this page.

[The processes](#the-processes) · [API](#api) · [Git worker](#git-worker) · [Merge service](#merge-service) · [Status observer](#status-observer) · [Archive and drain](#archive-and-drain) · [Application controller](#application-controller) · [Replica count](#replica-count) · [Backup of the journal](#backup-of-the-journal) · [Restore of the platform](#restore-of-the-platform) · [Emergency change](#emergency-change) · [Portal](#portal)

## The processes

Seven processes share the work. Each one that uses the journal has a role of its own in the database, and the database refuses a step that belongs to another role.

| Process | Database role | What it does | Code |
| --- | --- | --- | --- |
| API | `platform_api` | Accepts requests, withdraws them, and answers questions | [`internal/api`](../internal/api/) |
| Git worker | `platform_git_worker` | Makes proposals and closes them | [`internal/gitworker`](../internal/gitworker/) |
| Merge service | `platform_merge_service` | Checks, merges, and records decisions | [`internal/mergeservice`](../internal/mergeservice/) |
| Status observer | `platform_observer` | Compares Git, Argo CD and Kubernetes, and enforces the deadlines | [`internal/observer`](../internal/observer/) |
| Application controller | None | Turns an `Application` into the objects that run it | [`internal/application`](../internal/application/) |
| Backup process | None | Brings copies of the journal and the forge to the recovery store | [`internal/backup`](../internal/backup/) |
| Portal | None | Shows people what the API says, and sends it what they ask for | [`internal/portal`](../internal/portal/) |

The commands of the operator use a fifth role, `platform_operator`. It changes settings and tenants, and it repairs the journal during a recovery.

In the lab, the controller runs in the cluster, and `make platform` runs the other six as programs beside it. If one of the six ends, the others stop too, and the window shows why.

The Git worker, the merge service, the observer and the controller can be killed at any moment. Each of their steps can be repeated, and what they keep in memory only saves work.

## API

The API reaches the journal and the public keys of the sign-in service, and nothing else. So it carries nothing out itself. It writes down what is wanted, and the other processes do it.

A request that changes an app passes these checks, in this order:

1. The access token is valid, and this person has not sent too many requests. The limit is 20 a second.
2. The person has the role in this tenant that the request needs. Somebody without any role there gets the answer that the tenant does not exist.
3. The body fits its schema in [`openapi.yaml`](../contracts/openapi.yaml). The API then writes the spec in its normal form.
4. The key is new. If it is known, the first operation comes back, whatever today's rules say.
5. For a new release, the rules allow it: the path of the image, the CPU and memory of a Pod, the tenant's quota, and the list of revoked images.
6. The tenant has fewer than 50 open operations.
7. The function `accept_operation` checks the recovery epoch, the age of the key, the write mode, the reservation, the lifecycle and the current release of the app. Then it stores everything in one transaction.

## Git worker

Each accepted request leaves a job in the journal's table `outbox`. The worker does up to five jobs at the same time, because each push needs 54 MB in the forge.

1. Claim a job with `claim_outbox`, for one minute. Keep its `claim_version` for the last step. The next job is one of the tenant with the fewest running, and no tenant has more than three at once. While the platform is not open, there is no job to claim.
2. For a new request, read the operation. If its proposal is recorded already, or if it has ended, finish the job.
3. Move it from `Accepted` to `PreparingChange`.
4. Build the commit from the stored request. Look for a proposal with this commit, open or closed. If there is none, push the commit to `refs/for/main/op-<operation ID>`, and look again.
5. Move the operation to `AwaitingApproval`, with the number of the proposal and its commit.
6. For a request that has ended without a merge, the job is `close_proposal`. Close every open proposal whose commit names the operation.
7. Call `finish_outbox`. After an error, call `retry_outbox` with a pause that doubles from 5 seconds to 5 minutes.

A worker that was too slow can still push a proposal after somebody else has finished or withdrawn the request. The journal then ignores its result, and the merge service closes the proposal.

## Merge service

It looks at every tenant's repository every five seconds, and at once when the forge reports a change there. There is never a second look at a repository beside the first one, so a tenant has one merge at a time.

1. If an operation is in `Merging` or `ReconciliationRequired`, settle it with step 9 before anything else. If the record of a merge is not complete, complete it with step 10. Then compare the content of `main` with the last recorded merge. If somebody else has changed it, merge nothing here. The waiting operations get the reason `outside_change`, and an alert fires.
2. Close every open proposal that does not belong to an open operation, or that has another commit than the recorded one.
3. For each operation in `AwaitingApproval`, judge the reviews. If a maintainer has asked for changes, end it as `Rejected`. Without an approval that counts, while the requester's own approval stands, or while the platform is paused, go to the next operation.
4. Compare the release with the rules in force now, and [decide about its image](#the-decision-about-an-image). If the rules no longer allow it, the operation waits with `policy_blocked`. If the image is revoked, or its signature or provenance is missing or wrong, the operation ends as `Failed`. Without an answer about the image, it waits. A removal and an archive skip this step.
5. Claim the operation with `start_merge`. Continue only if the answer is `started`.
6. Read everything again: the proposal and its commit, `main`, the rules, the decision about the image, and last the reviews. The commit may change only the file of this app, its content has to be the accepted one, and the app has to have the release that the request was made for. If the app has another release by now, end as `Conflict`. For any other problem, go back to `AwaitingApproval` with the reason.
7. Ask the forge for a merge commit, and name the reviewed commit as the only one that it may merge.
8. After a clear success, check the parents and the content of the new commit, and move to `Approved`. After a clear refusal, go back to `AwaitingApproval`. The reason follows from the forge's message: `awaiting_review` if it misses an approval, `repository_busy` for `Please try again later`, `proposal_changed` for any other `409`, and otherwise `forge_unavailable`. Without a clear answer, move to `ReconciliationRequired`.
9. For an operation without a clear answer, wait until no old call can be running any more. That takes a minute, and it counts only while the forge answers within five seconds, because a forge that stood still goes on with old calls. Then look for a merge of the reviewed commit on `main`. If there is one, check it and the commit before it, and move to `Approved`. If there is none, go back to `AwaitingApproval`.
10. For `Approved`, push the merge to the mirror and add its record to the ledger. Write a new or retired lifecycle into the ledger and then into `app-lifecycles`. Then move to `Syncing`. Until that is done, nothing else merges in this repository.

If step 8 or 9 finds a merge commit that is not the one it has checked, the protection of `main` has failed. The service then closes the platform for new work, and an operator has to look.

After a refusal, the next attempt waits for five seconds, and twice as long every time up to five minutes. A notification from the forge ends this pause. If the last look took more than half a minute, the service gives the claim back without a merge, because its call could otherwise arrive too late.

The pure rules of these steps are in [`internal/mergerules`](../internal/mergerules/). They have to pass the same cases as the reference in [`test_merge_rules.py`](../contracts/tests/test_merge_rules.py).

### Whether a proposal is merged

Only `main` shows that. When a merge call is cut, the forge can merge the proposal and still show it as open, even after a restart. It answers a second merge call with `Please try again later`.

So neither a program nor a person should use the forge's word to find out what has become of a change. The merge service reads `main`, as in step 9. Everything else reads the operation in the journal, and a restore reads the merge records in the ledger. Step 2 closes such a proposal once its operation has ended. The forge then shows it as closed without a merge, although the change is live.

### The rule on `main`

The forge has to refuse what happens after the merge service's last look. [`forge-rule.json`](../contracts/forge-rule.json) holds the rule as the forge's API takes it. Nobody can push, only the account `merge-service` can merge, and each merge needs a maintainer's approval of exactly this commit. `make tenant` puts the accounts of the maintainers in.

- **The name of the rule is a pattern,** `{main}`. With the plain name, an administrator of the repository could rename the branch, and the rule would move along with it.
- **The list has to equal the maintainers in the journal.** The forge decides whether an approval counts at the moment when it is given. So when somebody stops being a maintainer, `make tenant` also dismisses their approvals that still stand.
- **`block_on_outdated_branch` and `block_on_rejected_reviews` are off.** Proposals are usually behind `main`, and a requester can take an approval back by asking for changes.

### The decision about an image

1. Read the list `image-decisions` and note its version. Then read the image's record in the ledger.
2. If the ledger has none, check the signature and the provenance with the commands below. The provenance has to name the build service that the platform trusts. Copy the image to the recovery store with both of them, and add `approved` to the ledger.
3. If the list does not have the approval, add it and send the noted version along. If the API server answers `409`, somebody has changed the list since, so begin again.

~~~sh
cosign verify --key cosign.pub --rekor-threshold=0 IMAGE@sha256:DIGEST
cosign verify-attestation --key cosign.pub --rekor-threshold=0 --type https://slsa.dev/provenance/v1 IMAGE@sha256:DIGEST
~~~

A rollback goes through step 2 although the ledger has approved the image. The registry may have lost it since, and the signature alone does not show that every part is still there.

A revocation goes into the ledger first and then into the list. Because of the noted version, an approval that is on its way cannot overwrite it.

cosign ends with 10 if the image has no signature. It ends with 1 and `no matching` if the signature is by another key, or with `none of the attestations matched` if there is no provenance by this key. Only that is a no, and only after a second try, because cosign may find fewer signatures while the registry goes down. Every other failure is no answer. The operation then waits with the reason `image_unverified`, and the next look tries again. If a copy takes longer than five seconds, it goes on in the background.

### What an administrator asks for

The API reaches neither the ledger nor the cluster. So a route under `/v1/admin` only writes into the journal, and the merge service does the rest. It looks every five seconds, also while the platform is paused or being restored.

- **A revocation** goes into the ledger and into `image-decisions`, with the administrator who asked for it, and then `note_revoked` confirms it. The API refuses new requests with the image from the first moment on.
- **A quota** goes into the tenant's ResourceQuota, and then `quota_reached` confirms the same numbers. If somebody has set others in the meantime, those are still open, and the next round brings them.
- **A new tenant** needs rights that no process has. Its route only notes that somebody wants it, and `make tenant` sets it up.

Triggers in the database write the record `operator_events`. So it also has the changes that somebody makes with a command.

## Status observer

1. Every five seconds, read the objects of every app from Argo CD and Kubernetes, and only then the journal. Store what was seen with `record_observation`. The API reads the view `application_status`, which shows an app as `Unknown` when its newest observation is older than 30 seconds.
2. For each merged operation that is still open, compare the [three observations](design.md#proof-of-the-running-release), and move the operation on. If something is in the way, it gets a reason from `openapi.yaml`. If another commit on `main` has replaced the release, it ends as `Superseded`.
3. For a removal, move to `Deleted` when the Deployment, its ReplicaSets and Pods, the Service and its endpoints are gone.
4. Look for passed deadlines. Before the merge, call `close_before_merge` with `Cancelled` and `review_expired`. A merge that has begun is left to the merge service. After the merge, record Argo CD's result and the live Pods. Then move to `Failed` if nothing of the workload has got the release, or to `Degraded` if something has.

The journal comes last in step 1 because the cluster can then only be behind, which looks like a change on its way. The other way round, a new release could look like a change that nobody has asked for.

Step 4 needs a fresh answer from Argo CD and the cluster. Without one, the operation stays open, because nobody can say how it ended. The observer changes nothing but the journal, and its accounts elsewhere can only read. During a restore it does nothing.

## Archive and drain

The merge service does this when the archive has merged and the observer has moved it to `Progressing`, which means that Argo CD has seen the removal.

1. Record the lifecycle as `archived` in the ledger, and then in `app-lifecycles`.
2. As the tenant's sync account, send the old spec to the API server as a dry run, at every look until admission refuses it. The dry run has a release ID of its own, because admission lets a spec pass that has not changed.
3. Wait for a minute, which is how long the API server gives a request by default.
4. Delete the `Application` with its UID as a precondition. The next look confirms that it stays away.
5. Move the operation to `Archived`.

After a restart, the service begins with step 1 again. Every step can be repeated, and the minute starts anew.

A maintainer can stop waiting for an archive, and it also ends at its deadline. The app's file is then gone from `main` already. The next archive of this app starts from that merge, so its proposal changes no file. The forge merges it all the same, and the service completes it like the first one.

## Application controller

Two replicas run on different workers. One of them leads. If it fails, the other one takes over when the lease has run out after 15 seconds. The controller needs the Kubernetes API and nothing else.

For each app, it reads the objects that run, then the `Application`, and does what is missing:

1. For a new release, ask `app-lifecycles` whether the lifecycle still admits it. What was applied before is kept up without asking.
2. Render the Deployment, the Service, the disruption budget and, with automatic scaling, the autoscaler. The same spec always gives the same objects.
3. Apply them with Server-Side Apply. Each write names the UID and the version of the object that was read. So a former leader that was paused cannot put an old release over a newer one.
4. Write into the status what was applied, and what is in the way.

- An object with the app's name that belongs to somebody else is left alone, and the status says so.
- A direct change of a field that the release sets is undone. If it happens again and again, the pauses before that get longer.
- For a removed app, the autoscaler, the disruption budget and the Service go first. Then the Deployment gets the order to want no Pods, and it is deleted when Kubernetes has seen that, or after 30 seconds.

## Replica count

With a fixed number of Pods, the field `spec.replicas` belongs to the controller, and with an automatic one to the autoscaler. If it belonged to nobody in between, the API server would reset the Deployment to one replica. This order avoids that.

- **Fixed to automatic.** Apply only `spec.replicas`, with its current value, under a second field manager, `platform-replicas-handoff`. Then apply the Deployment without the field under the main one. Create the autoscaler last.
- **Automatic to fixed.** Delete the autoscaler and wait until it is gone. Then apply the Deployment with the fixed number, and take the field over by force.

While metrics-server is away, the autoscaler leaves the number of Pods as it is, and the app shows the reason `metrics_unavailable`.

## Backup of the journal

The database writes a log of every change, and copies each finished file of it into a folder beside it. These settings in [`compose.yaml`](../deploy/local/compose.yaml) matter here:

~~~ini
archive_mode = on
archive_timeout = 60s
archive_command = 'f=/recovery/wal/%f.gz; if [ -e $f ]; then gunzip -c $f | cmp -s - %p; else gzip -1 -c %p >$f.part && sync $f.part && mv $f.part $f && sync /recovery/wal; fi'
idle_in_transaction_session_timeout = 60s
~~~

The command has to survive a crash at any moment. A file gets its name only when it is complete. After a crash the server may archive the same file again, and the command then accepts equal content. It never replaces a file with other content. The shorter command in PostgreSQL's manual fails on the first two points, and the backup then stops.

The database cannot reach the recovery store itself, because its container has no SSH. So the backup process brings the copies there. Its key can only add them. The script on the store alone decides which ones are old enough to be deleted.

| Copy | When | How long it stays |
| --- | --- | --- |
| Every finished file of the log | The process looks every ten seconds | Seven days, and longer while the oldest copy of the database needs it |
| The whole database, made with `pg_basebackup` | A day after the last one, or at once if the log has a gap | Seven days, and the newest two in any case |
| The folder of the forge, which stands still for that | A day after the last one | Seven days, and the newest two in any case |

If the computer is lost, about 75 seconds of the journal are lost with it at most: 60 until a file ends, ten until the process looks, and a few for the copy.

The forge is started again after ten minutes at most, even without a copy. [The alert for a service that is away](runbooks/alerts.md#serviceaway) leaves that time out. If Docker hangs meanwhile, [another alert](runbooks/alerts.md#standstilltoolong) fires.

`make restore` puts the newest copies into new volumes. It unpacks the copy of the database, fetches the log that came after it, adds this setting, and creates an empty file with the name `recovery.signal`. The server then goes through the log at its first start.

~~~ini
restore_command = 'test -e /recovery/wal/%f.gz || exit 1; gunzip -c /recovery/wal/%f.gz >%p || exit 255'
~~~

- **A damaged file stops the restore,** because of the exit code 255. A missing file would end it early without an error, because the server takes it for the end of the log. So `make restore` looks for gaps in the names of the files first, and the backup process looks for them all the time.
- **Every new database needs an empty folder,** because its files get the same names again from the start.
- **A full disk stops the database.** It keeps every file that it could not copy. `pg_stat_archiver` shows that, and [an alert](runbooks/alerts.md#journalcopylate) watches it.
- **A forgotten transaction hides the audit trail.** `audit_trail` shows an event only when every transaction that began before it has ended, in any database of the server. The last of the four settings above ends a session that does nothing in an open transaction. `oldest_write_transaction` tells the age of the oldest one, and [an alert](runbooks/alerts.md#audittrailheld) watches it.

## Restore of the platform

The [runbook](runbooks/restore.md) has the commands. `make restore` and `make services` are step 1, and `make recover` takes the steps 2 to 8.

1. Fill new volumes for the lost stores, and make a new cluster if it was lost. The write mode is `recovery`.
2. Find every copy of the ledger that is left, and use the one that contains the others. If two of them contradict each other, stop. A recovery approver has to decide then, which is a person who does not operate the platform.
3. Begin a new recovery epoch, first in the ledger and then in the journal.
4. Give each tenant's repository back what its mirror has, and the registry the images from their copies.
5. Make `app-lifecycles` and `image-decisions` again from the ledger. The merge service does that at every start and every five minutes, in every write mode. Before that, admission refuses every app.
6. Compare every merge on `main` with the journal, from the oldest to the newest. If the journal does not know one, `restore_operation` brings it back from its merge record.
7. Prepare the open proposals that the forge has lost for a second time. They need a new approval. `make tenant` brings back the accounts and the rule on `main`.
8. Work out the recovery point, which is the time until which nothing is missing in any store. List what was lost.
9. Open the platform, and take one new change from the request to `Ready`. The recovery ends there.

`main` in a copy of the forge is older than what runs. So `make restore` tells Argo CD to stand still, or it would put every app back to an old release. At its end, `make recover` lets it go on.

A journal that came back from a copy closes itself at the first login. The database notices it by its timeline, which changes with every restore. So a process that was still running cannot work with old data. `make platform` closes the journal as well, if the ledger has begun another epoch or the forge came back from a copy.

`make recover` acts only on what another store proves:

| It finds | It does |
| --- | --- |
| A merge with a record that the journal does not know | It restores the operation. If the journal still shows an older one of the same app as open, that one has ended before, and nobody knows how. It ends as `Superseded` with `outcome_lost`, or as `Conflict` if it had not merged. |
| The last merge of a tenant, without a record | The journal may know the request, and the forge may have the approval. Then it checks the merge as the merge service does, and writes the record. Otherwise it leaves the commit alone, and the platform cannot open before `make put-back`. |
| `main` without some merges that its mirror has | It adds them. |
| Two ledgers, or `main` and its mirror, that contradict each other | It stops, and the recovery approver decides. |
| An operation whose proposal the forge has lost | The Git worker makes the same proposal again. |
| An approval in a forge that came back from a copy | It dismisses it, because somebody may have taken it back after the copy was made. |
| An account in the forge whose number belongs to somebody else now, or to nobody | The journal forgets whose it was, and `make tenant` links the right one. |
| An open proposal of an operation that the journal has lost | It reports the loss, and the merge service closes the proposal. |
| An approved image that the registry lacks in whole or in part | It brings the copy back, and checks the signature and the provenance. It reads the whole image for that, because `cosign verify` reads only the signature. |
| An image without a copy on the recovery store | It makes the copy again. |

The journal keeps the report in the table `recoveries`. At the end, the platform is `restricted`. What had begun goes on, and an administrator reads the report before new work begins.

## Emergency change

This is the way past the merge service, for a day on which it cannot help. The [runbook](runbooks/emergency-change.md) has every command.

1. Switch to `restricted`, and give one named person access for a limited time. `make emergency` adds this person's account to the rule on `main`. It takes it out again when somebody presses Enter or the time is over. The journal knows of the access before the forge does.
2. Make the change on `main`, and write into the commit who made it and why. The merge service now merges nothing in this repository.
3. Put the content of `main` back to the last recorded merge. `make put-back` does that and ends the access. It adds a commit, so the emergency change stays in the history.
4. Open the platform, and send the wanted change as a normal request.

The platform cannot be opened while `main` differs from the last recorded merge or somebody still has the access. Otherwise the next release would undo the change without anybody noticing. The rules of the cluster hold in an emergency too: nobody can bring back a removed app, or start an image that is not approved.

## Portal

The portal is a client of the API, like the command line `sanad`. It has no rights of its own, and it reaches neither the journal nor the cluster nor the forge. It asks the API with the token of the person who looks. So both clients show the same state, and the API alone decides who may do what.

- **Pages are made on the server.** A small script brings news into a page that is open. Without it, everything still works.
- **The browser never gets a token.** It has a cookie that no script can read, and the tokens stay in the memory of the portal. After a restart of the portal, everybody signs in again.
- **A session ends** when the person signs out, after 30 minutes without a request, and after ten hours at the latest. A page that looks for news by itself does not count as a request.
- **Every form holds a word that only this session knows,** and the portal refuses a form that comes from another site.
- **Nothing is requested twice.** The form gets its idempotency key when the page is made. If an answer is lost, the portal says so and offers to ask again with the same key.
- **The page of an app begins with its sanad:** five rings, from the request to the Pods that run it. Each one says when, and the first two say who. The first four come from the journal and link to the place where that is written down, and the last one comes from the newest look at the cluster ([`chain.go`](../internal/portal/chain.go)).
- **Maroon means recorded or proven, and nothing else has this color.** The last ring is full only while every Pod of the approved release is ready. What waits for a person is amber, what is at work is blue, what has stopped is red and broken, and what nobody knows is only a dashed line. No page relies on the color alone.
- **Nothing comes from another site.** The style, the script, the signs and the fonts are in the program. The fonts are three unchanged files of IBM Plex, under the [SIL Open Font License](../internal/portal/static/LICENSE-IBM-Plex.txt).

This is how soon the platform notices that somebody may no longer do something:

| What has changed | Until when it still works |
| --- | --- |
| A role was taken away | Not at all. The API reads the roles from the journal at every request. |
| The account was closed in Keycloak | At most five minutes, until the access token ends. No client gets a new one. |
| Somebody has signed out in the portal | Not at all. The session ends there and in Keycloak. |
