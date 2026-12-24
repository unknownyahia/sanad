# Measurement protocol

This page was fixed before the first run that counts, so that nobody could choose the rules after seeing the numbers. If a value changes, the whole campaign is repeated. [Known limits](known-limits.md#what-the-tests-cannot-show) says what the results cannot show.

## 1. What stays the same in every run

| What | Value |
| --- | --- |
| Computer | One laptop: Intel Core Ultra 7 155H, 8 threads and 11 GB for Linux. On mains power, in one Windows power mode, with no other program running. |
| Topology | [`kind.yaml`](../deploy/local/kind.yaml) with three workers. Forge, database, registry and Keycloak run beside the cluster, with the limits in [`compose.yaml`](../deploy/local/compose.yaml). |
| Versions | [`versions.lock`](../versions.lock). Every `run.json` holds its checksum. |
| Test service | The two images `fixture:a` and `fixture:b`, with the digests in `versions.lock` |
| App | The spec of [`a-first.yaml`](../contracts/fixtures/a-first.yaml): 3 replicas, 100m CPU and 128 MiB each |
| Tenants | Two. All measured apps are in one, and the other has five apps that nobody touches. |
| How Argo CD learns of a merge | It asks the forge every 10 seconds, without an extra random delay ([`argocd.yaml`](../deploy/base/argocd.yaml)). It can need up to 20 seconds to see a commit, because its repository server keeps the last answer for the same time. In the first tests, a release took 9 to 20 seconds from the push until its spec was in the cluster. Argo CD's default, two to three minutes, would use up the whole warm target. There is no webhook, and nobody starts a sync by hand. |
| Random choices | Seed 20261222 |
| Clock | One process measures, with its monotonic clock. Times of day only label the data. |

## 2. From the approved merge to `Ready`

**Start:** the merge commit is on `main`. **End:** the operation is `Ready`, every Pod carries the release ID and fingerprint, and the service answers with the version that was asked for. The time that people need for a review is recorded separately.

| Cohort | Attempts | Limit |
| --- | --- | --- |
| Warm update through the platform | 30 | All correct, because one of 30 is more than one of 100. p95 at most 120 s |
| Cold update through the platform | 30 | All correct, p95 at most 240 s |
| Warm and cold update with plain Kubernetes | 30 each | None. They show what the platform adds. |
| Create through the platform | 10 | Reported only |

- **Warm** means that all three workers hold the image, and **cold** that none does. Before each attempt, `crictl images` on every worker proves it. This preparation is outside the measured time.
- **Order.** Ten blocks. Each one has three attempts of each cohort, and the seed decides the order of the cohorts in a block. Updates alternate between `a` and `b`.
- **Stages.** Every attempt also records when Argo CD reported the merge commit, when the new spec was in the cluster, and when the last Pod was ready. So the report can say how much of the time is Argo CD's polling.
- **Timeout.** An attempt that isn't correct after 15 minutes has failed. It stays in the count and ranks as slower than every other.
- **Plain Kubernetes** uses the same manifests, admission rules and cluster. A script applies the merged file at once.

## 3. Responsiveness

| What | Load | Limit |
| --- | --- | --- |
| Status read | 20 requests a second for 10 minutes, after one minute that is not counted | p95 at most 300 ms |
| Durable acceptance | 5 clients at once, each with its own app, 40 rounds. Every request is withdrawn afterwards. | p95 at most 500 ms |
| Reconcile | Every platform attempt of section 2, from the new generation to all children applied | p95 at most 30 s |

A request without a correct answer after 5 seconds has failed and ranks as slower than every other. Refusals because of a rate limit are listed separately.

## 4. Faults and scaling

Each case runs five times, and the loss of a worker three times. Every single run has to stay within the limit. A recovery ends with the first of five good probes in a row, one second apart.

| Case | Limit |
| --- | --- |
| The leading controller is killed. The second one takes the lease and finishes pending work. | 60 s |
| A Pod of the test service is deleted | 60 s |
| A worker stops | 420 s |
| Load for five replicas: 6 requests a second to `/work?ms=50`, with [`auto-scaling.yaml`](../contracts/fixtures/auto-scaling.yaml) | 180 s until five Pods are Ready |

A good probe means that the cluster shows the whole app, and that the platform calls it `Ready` with the same number of Pods. After the loss of a worker, the cluster alone decides, and what the platform says is recorded beside it. This rule came after a trial and before the first run that counts. Argo CD has one controller in the lab, and Kubernetes does not replace it while its worker is only silent. If that worker is the lost one, the platform says `Unknown` until it is back. Argo CD's other parts are replaced like every Pod, and the platform says `Unknown` until then. That is a [known limit](known-limits.md#what-to-know-before-you-rely-on-it).

Six requests of 50 ms need 300m CPU. At 65% of 100m for each Pod, that is five Pods, the maximum in this spec.

The time alone doesn't show what somebody who uses the app notices. So these three things are observed as well. They have no limits, only expectations.

| What | How | Expected |
| --- | --- | --- |
| **Serving impact,** in every case | Ten requests a second to `/` through the Service, from one minute before the fault or the load until one minute after the recovery | Reported: how many answers failed or took longer than 1 s, and the longest time without a good one |
| **Missing metrics** (fault `F13`), in one more scaling run | metrics-server is away for five minutes, once when the load starts and once when it ends | The number of Pods doesn't change meanwhile. The autoscaler's condition `ScalingActive` and the platform's status name the reason. Scaling goes on once the metrics are back. |
| **Scale-down,** after every scaling run | The load ends, and the requests to `/` go on for ten more minutes | Back to two Pods, the minimum in this spec, and never fewer. No request fails while Pods stop. The time is reported. Kubernetes [waits five minutes](https://kubernetes.io/docs/concepts/workloads/autoscaling/horizontal-pod-autoscale/#default-behavior) before it removes the first Pod. |

## 5. Eight hours in one night

| Probe | How often | Good answer | Limit |
| --- | --- | --- | --- |
| Status read | Every second | Correct within 1 s | 99.9% of 28,800, so at most 28 are bad |
| Test service | Every second | Correct within 1 s | 99.9% of 28,800, so at most 28 are bad |
| Durable acceptance | Every minute, withdrawn at once | Accepted within 5 s | 99.9% of 480, so none is bad |

One approved update runs every hour. The probe times are fixed in advance, and a missed probe counts as bad.

## 6. Resources

Every 15 seconds, read the CPU time and the working set of every container and Pod from its cgroup. The platform's six processes have no cgroup of their own, so `/proc` tells their CPU time and their share of the memory. Every hour, read the size of every volume and of the recovery store. Do this for ten minutes without load, during the load of section 3, and during the eight hours.

| Budget | Limit | Why |
| --- | --- | --- |
| Memory that stays free in Linux | At least 2 GB at any time | Less than that makes the lab unstable. At the beginning, 7.8 GB stayed free before monitoring and the platform's own processes existed. |
| The six platform processes together | 512 MB, and 0.2 cores without load | They are small Go programs |
| Prometheus and Grafana together | 1 GB | Leaves 6 GB for everything else |
| Forge, database, registry, Keycloak | 1 GB, 512 MB, 256 MB, 1 GB | Their container limits. At the beginning they used 159, 32, 40 and 506 MB without load. |
| Growth on disk | 5 GB in 24 hours, of which the journal's archive takes at most 1 GB. That is 1.7 GB and 0.33 GB in eight hours. | With one new row a second, a minute of the archive took 0.2 MB |

## 7. Cases that have to succeed every time

| Case | How often | Passed when |
| --- | --- | --- |
| Clean installation, from the documented requirements to the signed test service in two separated tenants | 1 | It succeeds without a repair by hand |
| Races and repeated calls: a merge against a withdrawal, two merges at once, and a request sent twice | 100 each | No forbidden effect, no duplicate operation, and no wrong `Ready` |
| Loss of the platform, into a new lab. The time starts before the new lab is created and ends when a new approved change is `Ready`. `tests/m4/m4_05_recover.py` has the five cases in which only one store is lost. | 1 | Restored within 60 minutes, and at most 15 minutes lie between the recovery point and the failure |
| Upgrade from the version before, with running apps and with open and finished operations | 1 | No Pod restarts, the test service answers every second, every ID and state is kept, and a new approved change becomes `Ready` afterwards. Writes are paused for at most 10 minutes. A change that was merged just before the pause then still has time for its rollout, which has to end within 15 minutes. |
| Every critical alert, and what it does when its data is missing | 1 each | It fires and names the cause. The delay is recorded. |

## 8. What counts

- **Every attempt counts from the moment it starts.** Nobody drops or repeats a single one.
- **A whole run is invalid** only if the computer slept or restarted, the measuring process crashed, or another program used more than 10% of the processor. It is kept with the reason and repeated completely.
- **Percentiles** use the nearest rank: the p95 of 100 values is the 95th smallest. Next to it stand the median, the maximum, the number of failures, and a 95% interval from 10,000 bootstrap samples.
- **Raw data** is stored as one CSV file for each cohort, with one line for each attempt. Scripts in this repository compute every published number from these files, so anybody can repeat that.
- **Purpose.** Every `run.json` says whether it belongs to a trial or to the campaign. Only the campaign counts.
- **Wording.** A result is reported as what was observed on this computer in this time, not as an availability promise.
