# Known limits

This page says what Sanad does not do, what to know before you rely on it, and what its tests cannot show.

## What it does not do

- It runs one kind of app: an HTTP service that keeps no data, and that only the other apps of the same team can reach.
- It has one cluster, one forge, one sign-in, and one registry.
- It does not build images. It checks who has built them.
- It has no backup of the data of an app, because an app may not keep any.

## What to know before you rely on it

1. **One case can still merge without an independent approval.** Between the merge service's last look and the forge's own check, the maintainer has to withdraw the approval, and the requester has to approve and be a maintainer as well. Both must happen during one merge call, which usually takes less than four seconds and is cut after 60. The forge cannot prevent this, because it does not know who made the request.
2. **An administrator with all rights in the cluster can delete the admission rule itself.** The rule refuses a direct change of an app from everybody, also from such an administrator. But Kubernetes lets them remove the rule first, and no alert says so.
3. **A changed port number on the Service of an app is not taken back automatically.** The server then sees two ports with one name and refuses the controller's request. The app reports `Refused` until an administrator corrects the port. Only administrators can cause this.
4. **An app can find out the names of other tenants and of their apps.** The cluster's DNS answers every Pod about every service. The names open nothing, because every connection to another tenant is refused.
5. **The platform's key for the recovery store can still do some harm.** Somebody who steals it can add wrong records to the ledger and fill the disk. They cannot change or remove what is there, and the history shows every record that was added.
6. **Nobody is called when an alert fires.** The alerts stand on two pages, the one of Alertmanager and the one of Grafana, and somebody has to look there. An address for a webhook can be set. [Who hears of an alert](runbooks/alerts.md#who-hears-of-an-alert) describes it.
7. **Keycloak's data and the folder `lab/secrets` are in no copy.** If the computer is lost, everybody gets a new account, and every key is made again. The merges and the images are not affected. The runbook says [what else no copy holds](runbooks/restore.md#what-no-copy-holds). For real use, the company's own sign-in service takes Keycloak's place, and the keys belong into a password store.
8. **The lab speaks plain HTTP, on 127.0.0.1 only.** Before anybody uses the platform from another computer, it needs certificates.
9. **While the worker with Argo CD's only controller is lost, the platform says `Unknown` about every app.** The lab runs one controller of Argo CD, and Kubernetes does not replace it while its worker is only silent. The apps go on, and Kubernetes starts their lost Pods on the other workers after about five minutes. But the platform cannot prove anything about them, and no change gets into the cluster until the worker is back. If the lost worker had only another part of Argo CD, the same holds for about six minutes, until Kubernetes has started that part on another worker.
10. **The portal does not say which check of a release has failed.** It says `not_healthy` and who has to act, but not the path that was asked and what the app has answered. The cluster knows both, and [this page](apps.md#when-a-release-does-not-become-ready) says how to see them. Four smaller gaps: while a request is open, the list of releases still offers "Roll back", and only the last step says that the other request has to end first. The page of a rollback shows the release and its image, but not the other values that change. The portal says "Wanted release" and "Release that serves" where `sanad` says "Desired release" and "Serving release". And when the platform starts, a line with the word `stopped` stands just above "The platform runs." It belongs to a preparation that has ended as it should.
11. **When a worker is lost without a word, an app loses requests for about 50 seconds.** Kubernetes needs that long to notice it, and sends requests to the dead Pods until then. If the worker also had one of the two Pods of the cluster's DNS, nobody can look up a name for a part of that time. Then there were up to half a minute without a single good answer. [Results](results.md#when-something-breaks) has the numbers. In a new lab, both Pods of the DNS run on the node of the control plane, because it is the first one that is there. If that node is lost, the apps go on, but nobody can look up their names until it is back. The lab uses the settings with which Kubernetes comes.

## What the tests cannot show

- Everything ran on one laptop: the cluster, the services beside it, and the measurements. Nothing here says how the platform behaves with hundreds of apps or on several real machines.
- Each fault, the restore and the upgrade were tried once with the final code. That shows that they work, and says little about how often they would fail.
- The restore kept the data of the sign-in service and the folder `lab/secrets`, because they are in no copy. For a full disk, only the alert about too little room was tried. And the version from which the upgrade began had no pause and no copies yet, so nobody has measured how long an upgrade takes with them.
- The long run took eight hours of one night. It is no promise about months.
- No person has tried the documents. An AI agent that knew only these pages installed everything on an empty computer, which was a container with Ubuntu on the same laptop, and did nine tasks there without help. That says little about how well a person finds the way.
- The platform's own programs have a list of their parts and a scan for known holes, but no signatures. The images of the apps do need one.
