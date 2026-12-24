# Results

<!-- tests/m5/results.py writes this page from the raw files of the runs. Nobody changes a number here by hand. -->

These are measurements on one laptop, from 23 December 2026 to 24 December 2026. The [measurement protocol](measurement-protocol.md) was fixed before the first run that counts: what is measured, how often, and which limits hold. A script computes every number on this page from the raw files, and an attempt that failed counts as slower than every other one.

**These runs used the old look of the portal.** It got a new design afterwards. Of everything that the platform runs, only the portal has changed since. The test with the requests that are sent twice came after that.

## From the approval to the running version

![A bar for each kind of update shows where its time goes](results/updates.svg)

| Update | Attempts | Correct | Median | p95 | 95% interval of the p95 | Limit for the p95 |
| --- | --- | --- | --- | --- | --- | --- |
| Through the platform, image already there | 30 | 30 | 27.8 s | 32.6 s | 32.6 s to 32.6 s | 120 s, kept |
| Plain Kubernetes, image already there | 30 | 30 | 8.0 s | 8.8 s | 8.4 s to 8.9 s | none |
| Through the platform, image to be fetched | 30 | 30 | 32.2 s | 32.6 s | 32.6 s to 32.8 s | 240 s, kept |
| Plain Kubernetes, image to be fetched | 30 | 30 | 8.1 s | 8.9 s | 8.7 s to 9.3 s | none |
| A new app, through the platform | 10 | 10 | 12.5 s | 22.5 s | 12.5 s to 22.5 s | none |

The clock starts when the approved merge is on `main`, and stops when every Pod runs the new release, the app answers with it, and the platform has proved both. With plain Kubernetes, a script applies the same objects at once, and the clock stops when the app answers.

The times through the platform come in steps, because it looks at the cluster every five seconds, and Argo CD asks for news every ten. With the image already there, 15 of 30 updates took at most 27.8 s, and each of the others at least 31.6 s. So the platform takes 19.8 s longer in the median when the image is there. Argo CD needs 19.6 s of that to see the merge: it asks every ten seconds, and the part of it that reads Git gives the same answer again for up to ten more.

Meanwhile a client asked both apps five times a second. The app on the platform left 0 of 15,633 requests without a good answer. The other one left 0 of 15,654 requests without a good answer.

The controller needed at most 100 ms from the new description of an app to all of its objects (p95 74 ms, limit 30 s, kept).

## Answers of the API

| Request | Attempts | Correct | Median | p95 | Slowest | Limit for the p95 |
| --- | --- | --- | --- | --- | --- | --- |
| Read the status of an app, 20 times a second | 12,000 | 12,000 | 3 ms | 4 ms | 29 ms | 300 ms, kept |
| Accept a change durably, five clients at once | 200 | 200 | 9 ms | 18 ms | 27 ms | 500 ms, kept |

The platform's six processes needed 111 MB of memory and 0.04 cores while the status was read, and 116 MB and 0.02 cores when nobody asked for anything (limits 512 MB, and 0.2 cores without load).

100 other requests were sent twice at the same moment, with the same key, and once more after they had been withdrawn. In 100 of 100 cases, all three got the same operation, and the journal had one.

## When something breaks

| What happens | Runs | Median | Longest | Limit for each run | Requests without a good answer | Longest time without one |
| --- | --- | --- | --- | --- | --- | --- |
| The leading controller is killed during a rollout | 5 | 16.8 s | 18.6 s | 60 s, kept | 0 of 6,846 | 111 ms |
| A Pod of the app is deleted | 5 | 7.4 s | 8.4 s | 60 s, kept | 0 of 6,306 | 111 ms |
| The computer under a Pod is gone without a word | 3 | 5.9 min | 5.9 min | 7 min, kept | 1,135 of 14,127 | 30.2 s |
| Load for five Pods arrives, and the app has two | 5 | 50.2 s | 80.2 s | 3 min, kept | 0 of 8,672 | 139 ms |

After the loss of a worker, Kubernetes needs a while to notice it, and sends requests to the dead Pods until then. The [known limits](known-limits.md#what-to-know-before-you-rely-on-it) say more about that. The clock stops when the cluster shows the whole app. The platform itself called it Ready again after 5.9 min at most. In 1 of the 3 runs, Argo CD's only controller was on the lost worker. Then the platform said Unknown until that worker was back, because nobody could prove anything.

When the load ended, the app was back to two Pods after 5.1 min to 5.4 min, never had fewer than 2, and left 0 requests unanswered. Kubernetes waits five minutes on purpose before it takes a Pod away.

In one more run, the source of the load figures was away for five minutes, once when the load began and once when it ended. The number of Pods stayed as it was, the platform said why, and scaling went on when the figures were back.

## Eight hours of one night

| Question | How often | Good answers | Share | Median | p95 | Limit |
| --- | --- | --- | --- | --- | --- | --- |
| Read the status of an app | 28,800 | 28,800 | 100.000% | 3 ms | 3 ms | 99.9%, kept |
| Ask the app itself | 28,800 | 28,800 | 100.000% | 2 ms | 3 ms | 99.9%, kept |
| Send a change, and withdraw it | 480 | 480 | 100.000% | 9 ms | 18 ms | 99.9%, kept |

The run took 8 hours. Meanwhile 8 of 8 approved changes became Ready, the slowest 37.0 s after its approval.

This is what the parts needed during that time:

| Part | Memory, average | Memory, highest | Processor, average |
| --- | --- | --- | --- |
| Platform's six processes | 127 MB | 139 MB | 0.02 cores |
| Prometheus and Grafana | 523 MB | 558 MB | 0.03 cores |
| Other monitoring | 70 MB | 83 MB | 0.02 cores |
| Forge | 232 MB | 248 MB | 0.02 cores |
| Database | 244 MB | 273 MB | 0.02 cores |
| Registry | 35 MB | 44 MB | 0.01 cores |
| Keycloak | 637 MB | 649 MB | 0.01 cores |
| Application controller | 60 MB | 65 MB | 0.00 cores |
| Argo CD | 226 MB | 238 MB | 0.01 cores |
| Apps | 98 MB | 134 MB | 0.01 cores |
| Rest of Kubernetes | 3306 MB | 3412 MB | 0.38 cores |

At least 6.1 GB of memory stayed free.

The disk of the laptop had 299 MB more on it at the end (limit 1,667 MB), and the archive of the journal was 53 MB of that (limit 333 MB). The copies on the second computer grew by 54 MB.

## After the loss of the lab, and during an upgrade

| What was tried once | Time | Limit |
| --- | --- | --- |
| The lab is lost: how much of the last work the copies do not have | 45.4 s | 15 min, kept |
| The lab is lost: from the beginning of the restore to a new change that is Ready in the new lab | 5.9 min | 60 min, kept |
| An upgrade: how long nobody can ask for a change | 29.9 s | 10 min, kept |

The cluster, the database, the forge and the registry were lost, and came back from the copies on a second computer. Two things were kept: the folder `lab/secrets`, which no copy holds, and the data of Keycloak, which stands for a sign-in service that a company has anyway. The restore ran on the same laptop, which still had the tools and the images of the services. On another computer, the time for installing and downloading them comes on top.

During the upgrade no Pod of an app was replaced, and a client left 0 of 263 requests to the apps without a good answer. The older version had no pause and no copies yet, so the first two commands of the [page about upgrades](runbooks/upgrade.md) could not be tried. In a later upgrade, the pause begins earlier, and its time comes on top.

## 28 faults

Each fault was caused once with the final code, and every check in the table has passed. The last column says which test it is.

|  | What goes wrong | What was checked | Test |
| --- | --- | --- | --- |
| F01 | A Pod of an app is gone | a Pod of the app is deleted, and another one takes its place | [m5_05_recovery](../tests/m5/m5_05_recovery.py) |
| F02 | The active controller is gone, or it is paused and comes back | the leading controller is killed when a release has just arrived, and the second one finishes it<br>a paused leader wakes up in the middle of the rollout that the second replica has begun | [m5_05_recovery](../tests/m5/m5_05_recovery.py)<br>[m1_05_failover](../tests/m1/m1_05_failover.py) |
| F03 | The API dies after it has accepted a request, and its answer is lost | the API dies after the commit and before its answer, 10 times: the same request then gives the same operation | [m2_03_api](../tests/m2/m2_03_api.py) |
| F04 | The Git worker dies between the forge and the journal | the worker is killed at every step of a proposal: one proposal exists, and the journal has its number<br>killed at every step of a merge: the operation still ends in the one correct state | [m2_04_git_worker](../tests/m2/m2_04_git_worker.py)<br>[m2_06_merge_service](../tests/m2/m2_06_merge_service.py) |
| F05 | The database stands still | while the database stands still, the API says so within its deadline, and works again afterwards | [m2_03_api](../tests/m2/m2_03_api.py) |
| F06 | The forge is away | while the forge is away, the operation says so, and the worker goes on by itself afterwards<br>the forge is away: nothing that runs is called unhealthy, and everything is Ready again afterwards<br>nothing merges during ten minutes without a merge service, and both proposals merge afterwards | [m2_04_git_worker](../tests/m2/m2_04_git_worker.py)<br>[m2_07_status_observer](../tests/m2/m2_07_status_observer.py)<br>[m0_05_races](../tests/m0/m0_05_races.py) |
| F07 | Argo CD stands still | Argo CD stands still: after 30 seconds every app is Unknown, and its last health is still shown | [m2_07_status_observer](../tests/m2/m2_07_status_observer.py) |
| F08 | The cluster's API is away for the controller | the cluster's API is away in the middle of a rollout: nothing is called Ready too early, the app answers, and the rollout ends afterwards | [m5_02_faults](../tests/m5/m5_02_faults.py) |
| F09 | An image is wrong or cannot be had | no room, a missing image and a crash: each has its own reason, and the last release goes on serving<br>without a signature and a provenance by the right people for this very image, nothing is copied or approved | [m2_07_status_observer](../tests/m2/m2_07_status_observer.py)<br>[m3_01_images](../tests/m3/m3_01_images.py) |
| F10 | A new release is never healthy | a release that never becomes Ready: the rollback is refused until its operation is closed, and then reaches Ready | [m3_03_rollback](../tests/m3/m3_03_rollback.py) |
| F11 | A worker is drained | a worker is drained: the app keeps the Pods that its owner wants, everything runs elsewhere, and nobody notices | [m5_02_faults](../tests/m5/m5_02_faults.py) |
| F12 | A worker is gone without a word | a worker is gone without a word, and the app is whole on the others | [m5_05_recovery](../tests/m5/m5_05_recovery.py) |
| F13 | The load figures are away | without metrics the number of Pods stays as it is, the platform says why, and scaling goes on when they are back | [m5_05_recovery](../tests/m5/m5_05_recovery.py) |
| F14 | The registry is away | while the registry is away, only the operation with the new image waits<br>while the registry is down: approved images start from the cache, new ones wait, and nothing else is held up | [m2_06_merge_service](../tests/m2/m2_06_merge_service.py)<br>[m0_09_images](../tests/m0/m0_09_images.py) |
| F15 | Something foreign has the name of an app's resource | the controller leaves something foreign with the app's name alone and says so, and it undoes what somebody changed by hand | [m5_02_faults](../tests/m5/m5_02_faults.py) |
| F16 | An administrator changes a resource by hand | the controller leaves something foreign with the app's name alone and says so, and it undoes what somebody changed by hand | [m5_02_faults](../tests/m5/m5_02_faults.py) |
| F17 | Two changes at the same moment, or one outside the platform | two people want different things for one app at the same moment, 20 times: one is accepted, the other hears why, and nothing is lost<br>after a change outside the platform nothing merges, until main has its recorded content again | [m5_02_faults](../tests/m5/m5_02_faults.py)<br>[m2_06_merge_service](../tests/m2/m2_06_merge_service.py) |
| F18 | The quota or the workers have no room | no room, a missing image and a crash: each has its own reason, and the last release goes on serving | [m2_07_status_observer](../tests/m2/m2_07_status_observer.py) |
| F19 | There is hardly any room on a disk | both disks have less room than the limit of 5 GB, and the alert for each of them fires. A disk of 1 GB in memory stood for both, and it was not full | [m4_05_backups](../tests/m4/m4_05_backups.py) |
| F20 | The platform comes back from its copies in a new place | a new change gets from the request to Ready in the new lab, and the clock stops | [m5_03_restore](../tests/m5/m5_03_restore.py) |
| F21 | A restart during a removal, and the same name again | during the drain: a late create brings the app back, the merge service is killed twice, and the app is still gone at the end<br>the name is used again: the new app has its own life, and the old spec is refused in every way | [m3_04_retirement](../tests/m3/m3_04_retirement.py) |
| F22 | What the rules of the cluster read is away, or somebody switches one off | admission needs a registered, matching lifecycle and refuses when the register is missing<br>Argo CD writes with the account of the tenant, and its own account is refused. So nothing would get into the cluster if somebody switched that off | [test_kubernetes](../contracts/tests/test_kubernetes.py) |
| F23 | One tenant floods the API and the queue | alpha floods the API and the queue: beta is served as before, alpha is told to wait, and nothing grows without end | [m3_05_isolation](../tests/m3/m3_05_isolation.py) |
| F24 | A sign-in has ended, is for somebody else, or lost its role | a token works until it ends, and not a second longer<br>a token for another audience is refused, although Keycloak signed it for the same person<br>a role that is taken away counts from the next request on, with the same token | [m2_02_signin](../tests/m2/m2_02_signin.py) |
| F25 | An image has no signature, or one by somebody else | without a signature and a provenance by the right people for this very image, nothing is copied or approved<br>an image without a signature, one that somebody else has signed and a revoked one are refused, for a Pod made by hand and for an app | [m3_01_images](../tests/m3/m3_01_images.py)<br>[m0_09_images](../tests/m0/m0_09_images.py) |
| F26 | A tenant reaches for something of another tenant | API: every route answers a foreign tenant and a foreign operation like ones that do not exist<br>network: from alpha, neither the app of beta nor a part of the platform can be reached<br>secrets: a reference to the secret of beta fails like one to a secret that nobody has | [m3_05_isolation](../tests/m3/m3_05_isolation.py) |
| F27 | A restore, and the registry has lost an image | an image that the registry had lost is there again, with its signature and its provenance | [m4_05_recover](../tests/m4/m4_05_recover.py) |
| F28 | The monitoring is away | Prometheus is away: a change gets to Ready as always, the watchdog falls silent, and the figures go on with a gap | [m5_02_faults](../tests/m5/m5_02_faults.py) |

The [protocol](measurement-protocol.md#7-cases-that-have-to-succeed-every-time) names three more cases. They are tests of their own, and have passed with the same code: a merge against a withdrawal and two merges at once in [m0_05_races](../tests/m0/m0_05_races.py), a new installation in [m4_04_rehearsal](../tests/m4/m4_04_rehearsal.py), and every critical alert in [m4_01_alerts](../tests/m4/m4_01_alerts.py) and [m4_05_backups](../tests/m4/m4_05_backups.py).

## Known holes in the parts

`make scan` has listed the parts of 13 programs and of the controller's image, 69 in all, and compared them with the public databases. It found no known hole. [Known holes](known-holes.md) has the decision about each one that was ever found.

## The runs

Every run that counts is here, with the raw files that this page needs.

| Run | What | Result |
| --- | --- | --- |
| [2026-12-23T21-37-57Z](results/raw/5.6/2026-12-23T21-37-57Z) | Eight hours | passed |
| [2026-12-24T05-39-06Z](results/raw/5.5/2026-12-24T05-39-06Z) | Updates | passed |
| [2026-12-24T06-39-30Z](results/raw/5.5/2026-12-24T06-39-30Z) | Answers of the API | passed |
| [2026-12-24T14-52-31Z](results/raw/5.5/2026-12-24T14-52-31Z) | Recoveries and scaling | passed |
| [2026-12-24T17-05-40Z](results/raw/5.3/2026-12-24T17-05-40Z) | Restore | passed |
| [2026-12-24T17-18-16Z](results/raw/5.4/2026-12-24T17-18-16Z) | Upgrade | passed |
| [2026-12-24T17-31-30Z](results/raw/5.1/2026-12-24T17-31-30Z) | Parts and known holes | passed |
| [2026-12-24T17-34-33Z](results/raw/5.2/2026-12-24T17-34-33Z) | Faults, without any figures | failed |
| [2026-12-24T17-35-46Z](results/raw/5.2/2026-12-24T17-35-46Z) | Faults | failed |
| [2026-12-24T17-46-05Z](results/raw/5.2/2026-12-24T17-46-05Z) | Faults | passed |
| [2026-12-24T19-12-33Z](results/raw/5.5/2026-12-24T19-12-33Z) | Requests that are sent twice | passed |

Why the ones that failed have failed:

- **2026-12-24T17-34-33Z:** It ended in its first second. The platform had been built from a folder with files that no commit had yet, and the test refuses such programs. The code was the same.
- **2026-12-24T17-35-46Z:** `F08` takes the cluster's API away. In a new cluster, both Pods of the DNS run on the same node as the API, so nobody could look up the app either, and that is another fault. Now the test moves the DNS to other nodes first. What it demands has not changed.
