# What an app needs, and what its states mean

This page is for developers who bring an app to the platform. The [quickstart](quickstart.md) goes through it once. Here you look things up.

## What the platform expects of an app

| The app | Because |
| --- | --- |
| answers HTTP requests on one port, from 1024 to 65535. | It has none of an administrator's rights, and lower ports need them. |
| answers with 200 at `/ready` when it can take requests, and at `/health` once it has started and for as long as it is well. These are three checks, and you can name another path for each. | A Pod that is not ready gets no requests. A Pod that is not well is started again. |
| runs as an ordinary user, and its image names that user with a number, for example `USER 65532`. | The cluster starts no container as root, and cannot tell from a name whether it is root. |
| writes no files. | The file system of its container is read-only. |
| keeps nothing that it needs later. | Every Pod can go at any moment, and a new one starts from the image. |
| finishes its open requests when it gets the signal SIGTERM, within 30 seconds. | That is how a Pod ends during every change. |
| comes from the company's build service, with a signature and a record of how it was built. Name it with its digest, `…@sha256:…`. | Nothing else gets into the cluster, and nobody can put another image behind the same name later. |

The other apps of the tenant reach it at `http://NAME`, for example `http://hello`. Nobody else can. It reaches them in the same way, and nothing outside the tenant, not even the internet.

## The settings

Three of them are required. The preview shows all the others with their values.

| In the portal | In the file | If you write nothing | Allowed |
| --- | --- | --- | --- |
| Image | `image` | required | From `localhost:5001/approved/`, with its digest |
| Port | `port` | required | 1024 to 65535 |
| CPU for each Pod | `resources.requests.cpu` | required | Not more than the next one |
| Most CPU for each Pod | `resources.limits.cpu` | required | At most `2` |
| Memory for each Pod | `resources.requests.memory` | required | Not more than the next one |
| Most memory for each Pod | `resources.limits.memory` | required | At most `2Gi` |
| Number of Pods | `scaling.replicas` | 2 | 1 to 20 |
| Fewest Pods | `scaling.minReplicas` | required with `scaling.mode: auto` | 1 to 20 |
| Most Pods | `scaling.maxReplicas` | required with `scaling.mode: auto` | 1 to 20 |
| Load to aim for, in percent | `scaling.targetCPUUtilization` | 65 | 10 to 90 |
| Pods that stay while a worker is emptied | `disruption.minAvailable` | 1, or 0 for an app with a single Pod | Less than the number of Pods |
| Path that says a Pod can take requests | `health.readinessPath` | `/ready` | |
| Path that says a Pod is alive | `health.livenessPath` | `/health` | |
| Path that says a Pod has started | `health.startupPath` | `/health` | The app has a minute to answer there for the first time |
| Variables | `config.nonSecret` | none | 50, with names in capital letters |
| Values from Secrets | `config.secretRefs` | none | 20 |

- **CPU and memory.** A Pod is sure to get the first amount, and can use up to the second one. With more memory than that it is stopped and started again. With more CPU it only gets slower.
- **How many Pods.** Take a fixed number, or let the load decide. The load is the CPU that the Pods use, compared with what they are sure to get. While a change runs, there is one Pod more.
- **Variables are no place for passwords.** Everybody in the tenant can read them, and they stay in Git for ever. Ask the operator to put a password into a [Secret](runbooks/tenants.md#give-an-app-a-password), and name that Secret here.
- **All apps of a tenant share its quota.** The portal and `sanad app plan` say whether a request fits into it.

A file with every setting looks like this:

~~~yaml
name: hello
spec:
  image: localhost:5001/approved/fixture@sha256:1111111111111111111111111111111111111111111111111111111111111111
  port: 8080
  resources:
    requests: {cpu: 100m, memory: 64Mi}
    limits: {cpu: 500m, memory: 128Mi}
  scaling: {mode: auto, minReplicas: 2, maxReplicas: 4, targetCPUUtilization: 65}   # or {mode: fixed, replicas: 2}
  disruption: {minAvailable: 1}
  health: {readinessPath: /ready, livenessPath: /health, startupPath: /health}
  config:
    nonSecret: {LOG_LEVEL: info}
    secretRefs: [{env: API_KEY, secret: hello-keys, key: api}]
~~~

## Who may do what

| Role | May ask for | May also |
| --- | --- | --- |
| Developer | A new app, a change, a rollback | Withdraw a request of their own |
| Maintainer | The removal of an app, and its archive | Approve what somebody else has asked for, withdraw any request, stop waiting for a release, read the audit trail |
| Auditor | Nothing | Read the audit trail |

Everybody in a tenant can read everything about its apps. Nobody can approve their own request, not with two roles and not with a second account.

## The health of an app

This is how the app is now.

| Health | Meaning |
| --- | --- |
| `Ready` | The wanted release serves with all its Pods. |
| `Progressing` | A change is on its way. Until the new Pods are ready, the old ones serve. |
| `Blocked` | Something keeps a change from being carried out, such as a full quota. What served before still does. |
| `Degraded` | Fewer Pods serve than should, or another release serves than the wanted one. |
| `Unknown` | Nobody has seen the app for 30 seconds. That says nothing about the app itself. The page says how it was before. A new app is `Unknown` too, until its first request is approved. |
| `Deleted` | The app was removed. |

## The states of a request

A request is one change of one app. An app can have one open request at a time. Without an approval it ends after 72 hours, and after the merge the platform waits 15 minutes for the new release.

| State | What it means | Who has to act |
| --- | --- | --- |
| `Accepted` | The request is stored. | Nobody has to act. The platform is about to prepare the proposal. |
| `PreparingChange` | The platform is preparing the proposal. | Nobody has to act. The proposal appears in the forge in a moment. |
| `AwaitingApproval` | The proposal waits for a review. | A maintainer who did not make the request reviews the proposal. |
| `Merging` | The merge is running. | Nobody has to act. Read the operation again in a moment. |
| `ReconciliationRequired` | The answer to the merge was lost, so nobody knows yet whether it took place. | Nobody has to act. The platform looks at main once no old call can still arrive. That takes about a minute. |
| `Approved` | The change is merged. | Nobody has to act. The platform is recording the merge in the recovery store. |
| `Syncing` | The merged change is on its way into the cluster. | Nobody has to act. Read the operation again in a moment. |
| `Progressing` | The cluster has the change and is carrying it out. | Nobody has to act. Read the operation again in a moment. |
| `Blocked` | Something keeps the change from being carried out. | The operator finds out what is in the way. |
| `ObservationUnknown` | Nobody can see the current state of the app. | The operator brings the observation back. |
| `Ready` | The change is complete, and all Pods of its release were ready. | Nothing is left to do. |
| `Deleted` | The workload is removed. | A maintainer can archive the app, which frees its name. |
| `Archived` | The app is archived. | Nothing is left to do. The name can be used again. |
| `Rejected` | A maintainer has asked for changes. | The developer reads the review and sends a new request. |
| `Cancelled` | The request was withdrawn. | Nothing is left to do. |
| `Conflict` | The app has changed since the request was made. | The developer reads the app again and sends a new request against its current release. |
| `Failed` | The request has failed. | The developer corrects the cause and sends a new request. |
| `Degraded` | The release has reached the cluster but does not serve completely. | The developer sends a fix, or rolls back if there is an earlier release. Until then the merged spec stays in force. |
| `Superseded` | An administrator's change in Git has replaced this release. | Nothing is left to do. |

From `Ready` on, they are ends: nothing more happens to the request.

## The reasons

If something is in the way, there is a reason beside the state.

| Reason | What it means | Who has to act |
| --- | --- | --- |
| `awaiting_review` | No current approval of an eligible maintainer. | A maintainer who did not make the request reviews the proposal. |
| `approval_not_independent` | The requester has approved the proposal, so it cannot be merged. | The requester opens the proposal again, presses Finish review, and chooses Request changes. That takes the approval back. Then another maintainer approves. |
| `proposal_changed` | The proposal in the forge is closed, or it is no longer the one that was requested. | The requester withdraws the request and sends it again. Only the operator can open a closed proposal again. |
| `repository_busy` | Another merge is running in this tenant's repository. | Nobody has to act. It goes on by itself. |
| `outside_change` | main was changed outside the platform, so nothing is merged. | The operator puts main back to its last recorded content. |
| `forge_unavailable` | The forge cannot be reached. | The operator brings the forge back. The operation then goes on by itself, at the latest after about five minutes. |
| `merge_unresolved` | The answer to the merge was lost. | Nobody has to act. The platform looks at main once no old call can still arrive. That takes about a minute. |
| `restricted_mode` | All new work is paused, so nothing is merged. | The operator opens the platform again. The operation then goes on by itself. |
| `evidence_pending` | The record of this change is not complete yet. | The operator brings the recovery store and the cluster back. The operation then goes on by itself. |
| `image_unverified` | The proposal is approved, and the platform is still checking and copying the image. | Nobody has to act at first, because a large image takes time. After 15 minutes, the operator looks whether the registry, the recovery store or the cluster is away. The operation then goes on by itself. |
| `policy_blocked` | The platform's rules do not allow this release, or its image has no valid signature and provenance. | The developer requests a release that the rules allow. |
| `image_revoked` | The image was revoked, so no new Pod can start with it. | The developer requests a release with another image. |
| `sync_denied` | The cluster's admission has refused the change. | The operator finds out why. |
| `sync_failed` | Argo CD or the controller could not apply the change. | The operator finds out why. |
| `quota_exceeded` | The tenant's quota has no room for the new Pods. | The developer makes room, or the operator raises the quota. Then the Pods start by themselves, at the latest after about 17 minutes. |
| `unschedulable` | No worker has room for the new Pods. | The operator adds capacity. |
| `image_pull_failed` | The image cannot be pulled. | The developer checks the image, and the operator the registry. |
| `not_healthy` | The new Pods do not become ready. | The developer looks for the cause in the image, the port, the variables and the health paths. While the request is open, a maintainer can stop waiting for it. Then a fix or a rollback is possible. |
| `observation_stale` | There is no current evidence of the app's state. | The operator brings the observation back. |
| `metrics_unavailable` | The autoscaler gets no load figures, so the number of Pods stays as it is. | The operator brings metrics-server back. |
| `cleanup_incomplete` | Some of the workload is still there. | The operator finds out what keeps it. |
| `withdrawn` | The request was withdrawn. | Nothing is left to do. |
| `rejected_by_reviewer` | A maintainer has asked for changes. | The developer reads the review and sends a new request. |
| `review_expired` | Nobody approved the request in time. | The developer sends the request again. |
| `base_changed` | The app has changed since the request was made. | The developer sends a new request against the current release. |
| `closed_by_maintainer` | A maintainer has stopped waiting. | The developer sends a fix, or rolls back if there is an earlier release. |
| `rollout_deadline` | The change was not complete in time. | The developer sends a fix, or rolls back if there is an earlier release. |
| `replaced_by_admin_change` | An administrator's change in Git has replaced this release. | Nothing is left to do. |
| `outcome_lost` | A loss has taken the record of how this release ended. A later one was merged since then. | Nothing is left to do. |

## When a release does not become ready

`not_healthy` means that the new Pods run, but one of the three checks fails. The portal says neither which one, nor what the app has answered. The cluster knows both. In the lab, these commands ask it about the app hello of team-alpha. Elsewhere, only the operator reaches the cluster, so ask there.

~~~bash
kubectl --context kind-sanad -n team-alpha get events --field-selector type=Warning --sort-by=.lastTimestamp
kubectl --context kind-sanad -n team-alpha logs -l sanad.internal/app=hello --tail=50 --prefix
~~~

The first one shows what the cluster has noticed, the newest at the end. Look for the lines about the new Pods. A Pod that is being stopped also fails its last checks, and that is normal.

| The line begins with | The question to the app | The setting |
| --- | --- | --- |
| `Startup probe failed` | Has it started? It has a minute for that. | Path that says a Pod has started |
| `Readiness probe failed` | Can it take requests? | Path that says a Pod can take requests |
| `Liveness probe failed` | Is it still alive? | Path that says a Pod is alive |
| `Back-off restarting failed container` | None. The program has ended by itself. | The variables, and the log |

The rest of the line is the answer. `statuscode: 503` came from the app itself, `statuscode: 404` means that it does not know the path, and `connection refused` that nothing listens on this port. The second command shows what the app itself has written. Each line begins with the name of its Pod.

## When a request is refused at once

- **"The spec is not valid"** and **"The platform's rules do not allow this"**: a value is wrong, or the platform does not allow it. The answer names every such value.
- **"Another operation of this app is open"**: somebody has asked for something that has not ended yet. Follow the link to it, and wait or withdraw it.
- **"The app has another release by now"**: your change was made for an older one. Look at the app again, and make the change on top of what is there now.
- **"The app is not in the right state for this"**: an app with this name is there already, or it was removed, or the name still belongs to a removed app. Take another name, change the app that is there, or let a maintainer archive the removed one. The portal says already in the preview that a name is taken.
- **"This release cannot be restored"**: it was never ready, or it is older than the last removal. The list of releases says which ones you can go back to.
- **"New work is paused"**: the operator has stopped the platform for a while. Your apps go on. Send the request again later.
- **"Too many requests"** and **"Too many open requests"**: wait a moment, or close requests that nobody needs any more.
- **Nobody can say whether the request has arrived**: send the same one again with the button on that page, or with the flags that `sanad` shows. The platform recognizes it and never does it twice.

## Words

| Word | What it means here |
| --- | --- |
| Pod | One running copy of an app |
| Worker | One of the machines of the cluster, on which the Pods run |
| Millicore | A thousandth of a processor core. `100m` is a tenth of one. |
| Autoscaler | The part of the cluster that changes the number of Pods with the load. metrics-server measures the load for it. |
| Digest | The fingerprint of an image, `sha256:…`. It names exactly one image, and changes with every byte of it. |
| Provenance | The signed record of who has built an image, and from what |
| Request, operation | You send a request, and the platform keeps it as an operation. It is the same thing. |
| Proposal, pull request | What the platform opens in the forge for each request, so that somebody can review it. The forge calls it a pull request. |
| Journal | The platform's database. It keeps every request, every approval and every change of a state. |
| Ledger | A second record of every merge, in a Git repository among the copies. It is still there when the journal is lost. |
| Recovery epoch | A number that goes up when the platform comes back after a loss. It shows whether a request is from before that. |
| git-worker, merge-service, status-observer | Programs of the platform. They stand under "By" in the history of a request, and the first one as the author of every proposal. It writes the proposals, the second one checks and merges them, and the third one watches the cluster. |
| Argo CD | The program that brings what was merged from Git into the cluster |
| Controller | The platform's own program in the cluster. It makes the Pods of an app from its description, and keeps them that way. |
| Admission | The cluster's own check of every change. It refuses whatever breaks the platform's rules, no matter who sends it. |
