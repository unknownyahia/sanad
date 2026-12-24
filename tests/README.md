# Tests

The tests of a single package are beside its code, and `make test` runs them. The tests of the contracts are in [`contracts/tests/`](../contracts/tests/). This folder has the larger ones. They run the real programs against the forge, the database and the cluster of the lab, and cause the trouble that the platform has to survive.

Sanad was built in six steps, `m0` to `m5`, and each folder has the tests of one step. A number like 2.6 comes from the work plan, which is not a part of this repository: `m2_06_merge_service.py` tests what was built as number 2.6. Where a comment says M0-06, it means `m0_06_late_calls.py`.

## Run one

1. Start the lab as [Start and stop](../docs/runbooks/start-and-stop.md#the-first-time) describes. The comment at the top of each script says which parts it needs, and how long it takes.
2. Run the script from the main folder of the project:

   ~~~sh
   lab/venv/bin/python -B tests/m2/m2_06_merge_service.py
   ~~~

A script prints one line for each check, and ends with the number of checks that have passed. Some of them have conditions of their own:

- `m3_06_recovery_key.py`, `m4_05_key.py`, `m4_05_restore.py` and `m5_03_restore.py` need `make platform` with a recovery store on another computer. `m0_12_recovery_store.py` needs one too, or `--trial`.
- `m0_01_host.py`, `m0_12_recovery_store.py`, `m4_01_alerts.py`, `m4_04_documents.py`, `m5_03_restore.py` and `m5_04_upgrade.py` stop parts of the lab. Nothing else can use it meanwhile.
- `m5_04_upgrade.py` needs the version before this one, which the history of this repository does not have. It is here for reading.
- `m5_02_faults.py` comes last, because it looks up in the kept output of the other scripts whether they have passed.

`scripts/evidence.py` runs a script and keeps its raw output, the commit, the free memory during the run, and the checksums of these files in a new folder. It takes out the passwords and keys of the lab first. A failed run is kept as well. Commit your changes first, or it refuses to start.

~~~sh
scripts/evidence.py 2.6 --expected "every check passes" -- lab/venv/bin/python -B tests/m2/m2_06_merge_service.py
~~~

## m0: the risky questions first

These were written before the platform, to find out whether the design can work at all.

| Script | What it shows |
| --- | --- |
| `m0_01_host.py` | The whole lab fits on one computer, also with one worker stopped. It deletes the cluster first. |
| `m0_02_cluster.py` | The cluster runs the test service, and the tests of the Kubernetes files pass on it. |
| `m0_03_protection.py` | Only the merge service changes `main`, whatever four other accounts try through Git, the API and the web pages. |
| `m0_04_reviews.py` | `main` changes only for a current approval, by another maintainer, of exactly this commit. |
| `m0_05_races.py` | A merge races with a withdrawal, with another merge, and with a change of the proposal. |
| `m0_06_late_calls.py` | Calls to the forge arrive late, twice, or are cut. It measures how late a merge can still arrive. |
| `m0_07_argocd.py` | Argo CD uses each tenant's own account, and tries again after a refusal. It runs `make check-argocd`. |
| `m0_09_images.py` | Only images with the right signature are approved. A revoked one is refused, even in the middle of a merge. |
| `m0_10_isolation.py` | Two tenants are kept apart by the network rules, the quota and the rules for Pods. |
| `m0_11_journal_capture.py` | A database that was killed comes back from its recovery folder alone. It counts what is lost. |
| `m0_12_recovery_store.py` | Every kind of copy gets to the recovery store. A registry and a forge start from the copies alone. |

Helpers: `lib.py`, `forge.py`, `journal.py` and `store.py` hold what the scripts share. `cut.py` interrupts a process at an exact message. `versions.py` compares `versions.lock` with what is running, and `clock.py` checks the clock of Ubuntu.

## m1: the controller

| Script | What it shows |
| --- | --- |
| `m1_05_failover.py` | The leading replica is killed or paused, and the other one finishes the rollout. No earlier release comes back. |
| `checkpoint.py` | A rollout with real Pods, a second look that changes nothing, and a release that never becomes ready. |

Helper: `lab.py` plays Argo CD and the merge service.

## m2: from a request to a rollout

| Script | What it shows |
| --- | --- |
| `m2_02_signin.py` | The API takes exactly those tokens of the real Keycloak that are meant for it. |
| `m2_03_api.py` | The API is killed after it has stored a request, and the database stands still. |
| `m2_04_git_worker.py` | The Git worker is killed and delayed at every step. |
| `m2_06_merge_service.py` | The merge service is killed and delayed at every step of a merge. |
| `m2_07_status_observer.py` | The status observer finds out by itself what has become of real apps. |
| `m2_08_cli.py` | The command line works with real sign-ins, for people and for a release job (`release_job.py`). |
| `m2_09_onboarding.py` | A tenant is set up, set up again, and gets other maintainers. |
| `checkpoint.py` | One change goes from the request to `Ready`, although an answer gets lost and somebody goes around the platform. |

Helpers: `lab.py` signs people in and runs the processes, and `images.py` makes signed images.

## m3: governance and the life of an app

| Script | What it shows |
| --- | --- |
| `m3_01_images.py` | An image is checked, copied to the recovery store, approved and revoked. |
| `m3_02_autoscaling.py` | The number of Pods moves between the controller and the autoscaler while a client asks the app. |
| `m3_03_rollback.py` | A rollback is a new release, made from one that was `Ready`. |
| `m3_04_retirement.py` | An app is removed for good, and its old specs are refused at every step. |
| `m3_05_isolation.py` | Two tenants attack each other, and learn nothing from the answers. |
| `m3_06_recovery_key.py` | What the platform's own SSH key can do on the recovery store, and what it cannot. |

Helpers: `common.py` holds what the scripts share, and `flood.py` sends requests as fast as it can. `harmless.py` tries every attack on a copy first. `standin.py` is a container that stands in for the other computer, and `sshwords/` prints the SSH command that the platform uses.

## m4: operation

| Script | What it shows |
| --- | --- |
| `m4_01_rules.py` | The rules of the alerts on invented figures. `make check-monitoring` runs it. |
| `m4_01_alerts.py` | Every critical alert fires when its fault really happens, and ends after the repair. |
| `m4_02_operator.py` | The commands of the runbooks work as they stand there: pause, emergency change, tenants, quotas and revocations. |
| `m4_03_portal.py` | People without a mouse use the portal in a real browser, from the sign-in to the approval. |
| `m4_04_documents.py` | A reader does exactly what the documents say, and gets what they promise. |
| `m4_04_rehearsal.py` | Somebody who knows only the documents goes through nine tasks on an empty computer, a container with Ubuntu. The script prepares it, waits for them, and checks what they have done. |
| `m4_05_backups.py` | The copies get to the store by themselves, a restore from them works, and a missing one raises an alert. |
| `m4_05_key.py` | What the key of the backup process cannot do on the recovery store. |
| `m4_05_recover.py` | `make recover` brings the platform back after the loss of one store after the other. |
| `m4_05_restore.py` | A second database and a second forge come back from the copies of the day before. |

Helpers: `browser.py` drives the browser, `portal.py` and `monitoring.py` start a portal and a monitoring for one test, and `shell.py` types the commands of the documents.

## m5: the final measurements

The rules for these are in the [measurement protocol](../docs/measurement-protocol.md). The measurements use the platform that `make platform` has started, with the monitoring beside it.

| Script | What it shows |
| --- | --- |
| `m5_01_scan.py` | What the platform's programs are made of, and which known holes are in that. `make scan` runs it. |
| `m5_02_faults.py` | Every fault from F01 to F28 was tried. It causes those that no other script causes. |
| `m5_03_restore.py` | The cluster and every store of the platform are lost, and it comes back in a new lab. The data of the sign-in service and `lab/secrets` are kept. |
| `m5_04_upgrade.py` | An older version of the platform is upgraded to this one while apps run. |
| `m5_05_updates.py` | The time from an approved merge to `Ready`, through the platform and with plain Kubernetes. |
| `m5_05_answers.py` | How fast the API answers, and what the lab needs meanwhile. |
| `m5_05_twice.py` | A request is sent twice at the same moment and once more later, 100 times, and is carried out once. |
| `m5_05_recovery.py` | How long it takes until an app is whole again, and what its users notice. |
| `m5_06_night.py` | How the platform and an app behave during one night without a fault. |
| `results.py` | It writes the page with the results from the raw files, so nobody types a number into it. |
| `test_figures.py` | The numbers are computed correctly, shown on small examples. `make check` runs it. |

Helpers: `bench.py` holds what the scripts share, `figures.py` computes every number, and `resources.py` measures what each part of the lab uses. `labs.py` puts one lab aside for another, and `probe/` is the client that asks an app at fixed times.
