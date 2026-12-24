# What to do when an alert fires

Every alert has a section here with its own name. The alert itself says what is affected, who acts, and the first safe step. This page goes on from there.

- **The alerts of this moment:** <http://127.0.0.1:9093>
- **The dashboards:** <http://127.0.0.1:3001>, as `admin` with the password in `lab/secrets/grafana/admin`
- **All unfinished operations with their reasons:** `make trace`
- **Everything that happened to one operation:** `make trace ID=...`

Run the commands in the folder of the project. This one asks the journal, and the sections below use it:

~~~bash
journal() { docker exec -i sanad-database psql -U postgres -d platform "$@"; }
~~~

## Before you touch anything

1. **Apps that run go on.** No alert here means that you have to be quick for their sake, except AppDegraded. You have time to look first.
2. **Never merge, push, close or delete anything in the forge by hand.** The merge service finds out what has happened from what is there. [Emergency change](emergency-change.md) describes the one exception.
3. **Every process of the platform may be stopped and started at any moment.** `Ctrl-C` in the window of `make platform`, and `make platform` again.
4. **One fault can set off several alerts.** Alertmanager holds back the ones that follow from another: when a process or a service is down, it does not also tell you that its work fails. Begin with the alert that has been there for longest.

## Who hears of an alert

Nobody is called. The alerts stand on the page of Alertmanager and in Grafana, in the panel "What fires" of the dashboard "Platform health". So whoever looks after the platform has to look there, best at the beginning and at the end of each working day. V1 uses no service outside of this laptop for that. The page of Alertmanager calls this receiver `nobody`.

At a **critical** alert somebody has to act now: releases stop, an app is at risk, or a record can get lost. At a **warning** it is enough to look on the same day.

To be called later, you need the address of a webhook that takes the messages of Alertmanager. Write it into `lab/secrets/alertmanager/receiver`, on one line, and run `make monitoring`. From then on, every alert and its end go there too, and [Watchdog](#watchdog) says every five minutes that the way still works. Everything else stays as it is. To take the address back, delete the file and run `make monitoring` again.

## Silence an alert

Only silence what you cause yourself, for as long as the work takes. A silence needs an end, your name and the reason. This one covers a restart of the Git worker:

~~~bash
docker exec sanad-monitoring-alertmanager-1 amtool --alertmanager.url=http://127.0.0.1:9093 \
  silence add alertname=ProcessDown process=git-worker --duration=30m --author="your name" --comment="restart after an update"
~~~

Never silence MainChangedOutside, EmergencyAccessOverdue, MergeUnresolved, RecordsNotCompared, AuditTrailHeld or LogGap. They protect the record of who approved what, and no maintenance needs them to be quiet.

## Write down what happened

Whoever ends an incident with a critical alert writes a short record on the same day, without blame. It holds:

- when it began, when somebody noticed it, and when it was over. The panel "What has fired" on the dashboard "Release and recovery" shows the times,
- what people noticed, and which tenants and releases were affected,
- what was done, and by which sign you knew that it was over,
- the cause, or what is still unknown about it,
- what keeps it from happening again, who does that, and the test that shows it.

## Is the platform reachable?

### ProcessDown

One of the six processes beside the cluster does not answer. When one of them ends, `make platform` stops the others as well, so usually all six are missing.

**Look.** `tail -n 3 lab/platform/*.log` shows why. A process that cannot go on writes `"msg":"stops"` with the error.

**Repair.** Run `make platform`. If a process ends again at once, its error names what it cannot reach or read, usually a service that is not running or a file in `lab/secrets`.

**Over** when the row of the process on the dashboard "Platform health" is green again. All work that waited is done within a minute.

**Without figures.** A process that does not answer counts as down, so ProcessDown itself fires.

### ControllerDown

No replica of the application controller holds the lead. Releases wait, and nobody repairs what is deleted in the cluster.

**Look.** `kubectl --context kind-sanad -n platform-system get pods -o wide`, then `kubectl --context kind-sanad -n platform-system logs deploy/application-controller --tail=20`. If both Pods are healthy, only the monitoring cannot see them. Its token lasts for 24 hours, and `make monitoring` creates a new one.

**Repair.** A Pod that finds no room needs a worker: `kubectl --context kind-sanad get nodes`, and `docker start` for a worker that has stopped. After a restart of the whole computer the cluster has to be made anew with `make down` and `make lab`.

**Over** when one Pod says that it leads. It compares every app once, so nothing that happened meanwhile is lost.

**Without figures.** ControllerDown fires as well when nobody can ask the controller, and FiguresMissing follows a minute later.

### ControllerWithoutReserve

Only one of the two replicas has answered for ten minutes. Nothing is wrong yet.

**Look and repair** as for ControllerDown. There is no hurry.

**Over** when both Pods are ready.

**Without figures.** A replica that is missing counts like one that does not answer, so ControllerWithoutReserve itself fires.

### ServiceAway

The forge, the database, the registry, the sign-in, the cluster or the API does not answer.

**Look.** `docker compose -f deploy/local/compose.yaml ps -a` lists the four services, and `docker logs --tail 30 sanad-forge` shows the end of a log. The state `Exited (137)` means that the service took more memory than it may.

The forge also stands still once a day, for some seconds, while the backup process copies it. This alert stays quiet then, and [StandstillTooLong](#standstilltoolong) watches that it ends. If the process ended in the middle of it, `make platform` starts the forge again.

**Repair.** `make services` starts whatever is missing, and leaves alone what runs. If it is the API, go on with ProcessDown. If it is the API alone and the process runs, the journal's database gives no answer, because the API is ready only while it can read the journal. The row of the database can be green all the same. Its probe only sees that somebody takes the connection, and a database that hangs still does that. Then run `docker restart sanad-database`.

**Over** when the row of the service is green again. The processes go on by themselves, and nobody has to repeat a request. The pauses between two attempts become longer, up to five minutes. So a request that has waited for the forge can wait up to five minutes more.

**Without figures.** The probes ask the services. Without them, MonitoringPartDown and FiguresMissing fire.

### StandstillTooLong

The backup process stopped the forge for its daily copy, and 12 minutes later it still says so. It gives up the copy after ten minutes, so Docker does not finish the command that stops or starts the forge. ServiceAway stays quiet meanwhile, because the standstill was announced.

**Look.** `pgrep -a docker` shows the command that hangs, for example `docker start sanad-forge`. `docker ps -a --filter name=sanad-forge` shows whether the forge runs. If this one gives no answer either, Docker itself hangs.

**Repair.** End the command with `pkill -f 'docker (stop|start) .*sanad-forge'`, and then run `docker start sanad-forge`. If Docker itself hangs, `sudo systemctl restart docker` ends all containers, also the cluster. Go on as after a restart of this computer: `make down`, `make lab` and `make platform`.

**Over** when the row of the forge is green again. The copy is still missing. The process tries again after an hour, and `make backup` does it at once.

**Without figures.** The figure ends only together with the process. Then ProcessDown and FiguresMissing fire, and ServiceAway no longer leaves the forge out.

### ApiFailing

More than one request in twenty fails through a fault of the platform. A request that is refused for a reason does not count.

**Look.** `grep '"level":"ERROR"' lab/platform/platform-api.log | tail -n 5`. `dependency_unavailable` means that the database did not answer in time. `internal_error` is a fault in the program, and the line says which.

**Repair.** For the database, go on with ServiceAway. A fault in the program needs a developer. Keep the log line, because its correlation ID is also in the answer that the person got.

**Over** when the line "failed" on the dashboard has gone back to 0. Requests that failed can be repeated with the same key. None of them is carried out twice.

**Without figures.** When the API has ended, ProcessDown, ServiceAway and FiguresMissing fire.

## Does the work go on?

### WorkFails

A process runs, but one part of its work has not come to its end for three minutes. The alert names the process, the part and the tenant.

| Part | What it does | What usually stops it |
| --- | --- | --- |
| `jobs` | Makes and closes proposals | The database |
| `tenants` | Reads which tenants there are | The database |
| `repository` | Looks at the proposals and at `main` of one tenant | The forge, or a token that the forge refuses |
| `apps` | Looks at the apps of one tenant | The cluster, or a token that the cluster refuses |
| `orders` | Carries out the revocations and quotas that an administrator has asked for | The recovery store for a revocation, or the cluster |

**Look.** `grep '"level":"WARN"' lab/platform/merge-service.log | tail -n 3`, with the log of the process that the alert names.

**Repair.** Bring back what the warning names. If it is a token that the forge or the cluster refuses, start the platform again: `make platform` replaces every token that does not work any more.

**Over** when the bar of this work on the dashboard is short again.

**Without figures.** These figures end only together with their process, and then ProcessDown fires.

### OperationStuck

An operation stays in a state that it should leave within seconds.

**Look.** `make trace` shows the operation with its reason.

- `Accepted` or `PreparingChange`: the Git worker cannot make the proposal. Go on with WorkFails for `jobs`, or with ServiceAway for the forge.
- `Approved`: the merge is not in the recovery ledger. Go on with RecordsNotCompared.
- `Syncing`: Argo CD has not brought the change to the cluster. `kubectl --context kind-sanad -n argocd get pods,applications` shows whether it runs and what it reports.

**Repair** what you have found. The operation goes on by itself.

**Over** when `make trace` does not list it any more, or shows it in a later state.

**Without figures.** The observer shows the figures of the journal. If it cannot read the journal, FiguresMissing fires. If it has ended, ProcessDown fires as well.

### MergeUnresolved

The forge was asked to merge, and nobody knows whether it did. The tenant's other proposals wait, so that nothing can be merged twice.

**Look.** `make trace ID=...` with the operation. The merge service asks the forge again every few seconds and settles it within two minutes. If it has not, the forge or the merge service is away.

**Repair.** Bring that one back, as ServiceAway or ProcessDown describes. Do not look for a way around it: whatever you merge or push now hides what has happened.

**Over** when the operation is `Approved` or back in `AwaitingApproval`.

**Without figures.** The observer shows the figures of the journal. If it cannot read the journal, FiguresMissing fires. If it has ended, ProcessDown fires as well.

### ReleaseUnfinished

A merged release is not Ready after ten minutes. This belongs to the maintainers of the tenant. After 15 minutes the platform ends the operation itself, as `Failed` or `Degraded`.

**Look.** `sanad app status --name NAME --tenant TENANT` names the reason and who has to act. The usual ones are `not_healthy` (the new version does not start), `quota_exceeded` (its Pods find no room in the quota) and `image_revoked`.

**Repair.** A maintainer ends the wait with `sanad operation close`, and then a developer rolls back or asks for a corrected release. Until then, the Pods of the release before go on serving.

**Over** when the operation has ended.

**Without figures.** The observer shows the figures of the journal. If it cannot read the journal, FiguresMissing fires. If it has ended, ProcessDown fires as well.

### ReconcileErrors

The controller fails again and again while it brings an app to its approved state.

**Look.** `kubectl --context kind-sanad -n platform-system logs -l app.kubernetes.io/name=application-controller --tail=200 | grep '"level":"ERROR"' | tail -n 3`. The line names the app and what the cluster refused.

**Repair.** If a right is missing in one namespace, `make tenant` with the tenant's file puts all of them back. If admission refuses an object, the policies and the program do not fit together, and a developer has to look.

**Over** when the line "failed" in the panel "Rounds of the application controller" stays at 0.

**Without figures.** ControllerDown and FiguresMissing fire.

## Is the record safe?

### MainChangedOutside

`main` of a tenant holds a commit that the merge service did not make. Its content reaches the cluster if admission allows it, and nothing else merges for this tenant.

**Look.** `grep outside_change lab/platform/merge-service.log | tail -n 1` names the commit on `main` and the last recorded merge. The forge shows who pushed it: <http://127.0.0.1:3000>, in the tenant's repository under "Commits". Ask that person first. If nobody knows of it, treat the forge's administrator password as stolen: change it, and end all sessions before you go on.

**Repair.** Pause the platform with `sanad admin restrict`, and then `make put-back TENANT=...` gives `main` the content of the last recorded merge again. Submit the wanted change as a normal request after that. [Emergency change](emergency-change.md) has all the steps.

**Over** when the merge service writes `main holds the last merge again`.

**Without figures.** The observer shows the figures of the journal. If it cannot read the journal, FiguresMissing fires. If it has ended, ProcessDown fires as well.

### EmergencyAccessOverdue

Somebody had emergency access to `main` of a tenant. Its time is over, and they still have it. The command `make emergency` takes it back by itself, so it was probably ended by force.

**Look.** `sanad admin status` names the person and the tenant. `sanad admin changes` shows who gave the access and why.

**Repair.** `make emergency-end TENANT=...`. The next `make platform` does the same for every tenant. Then see whether `main` was changed: if MainChangedOutside fires, go on there.

**Over** when `sanad admin status` does not list the access any more.

**Without figures.** The observer shows the figures of the journal. If it cannot read the journal, FiguresMissing fires. If it has ended, ProcessDown fires as well.

### WritesStopped

The platform refuses new requests and merges nothing.

**Look.** `sanad admin status` shows the mode, who set it and why. `Restricted` was set by an administrator, or by the merge service itself when the ledger or `main` was not what it should be. `Recovery` means that the journal was restored and nobody has finished the restore. Without the API, `journal -c "SELECT write_mode, mode_reason FROM platform.platform_state"` shows the same.

**Repair.** First the reason, then the mode. [Stop and reopen](stop-and-reopen.md) has the steps. Never open the platform just to see whether the alert goes away.

**Over** when the mode is `open`. Requests that waited go on by themselves.

**Without figures.** The observer shows the figures of the journal. If it cannot read the journal, FiguresMissing fires. If it has ended, ProcessDown fires as well.

### RecordsNotCompared

The recovery store holds the ledger of all merges and decisions, copies of the repositories, and copies of the images. The merge service could not compare one of them for 15 minutes, or the copies for an hour.

**Look.** `grep '"level":"WARN"' lab/platform/merge-service.log | tail -n 3`. If the store is on another computer, see whether that one is awake and has room on its disk. `cat lab/platform/store` names it.

**Repair.** Wake the computer, or free some room. Do not choose another store in the meantime. An empty one knows no merge, so the merge service would refuse to work with it and stop all writes.

A release that was merged in the meantime goes on by itself. If it has waited for more than 15 minutes, its operation ends as `Failed` with the reason `rollout_deadline`, although the app serves it soon afterwards. Tell its developer. Only a release whose operation has ended as `Ready` can be the target of a rollback, so they should request the same configuration once more.

**Over** when the lines in the panel "Time since the last comparison with the recovery store" fall back to 0.

**Without figures.** These figures end only together with the merge service, and then ProcessDown fires.

### AuditTrailHeld

The audit trail shows an event only when every transaction that began before it has ended. So one transaction that somebody forgot hides everything newer, even if it is in another database of the same server. The events are there, and nothing is lost.

The server ends a transaction that does nothing for a minute. This alert is for the ones that get past that: a statement that runs on and on, or a session that has switched the limit off.

**Look.**

~~~bash
journal -c "SELECT pid, datname, usename, application_name, state, now() - xact_start AS open_for, left(query, 60) AS last_statement
            FROM pg_stat_activity WHERE backend_xid IS NOT NULL ORDER BY xact_start"
~~~

**Repair.** Ask the owner of the session to end it. If nobody knows it, end it yourself with `journal -c "SELECT pg_terminate_backend(PID)"`. Whatever it had written and not finished is taken back. The platform's own processes never keep a transaction open, so a long one with their name is a fault: keep the output of the query.

**Over** when the tile "Audit delay" is back at 0.

**Without figures.** The observer shows the figures of the journal. If it cannot read the journal, FiguresMissing fires. If it has ended, ProcessDown fires as well.

## Are the apps well?

### AppDegraded

An app has fewer Pods that serve than it should have, or none. This belongs to the maintainers of the tenant, and here time counts.

**Look.** `sanad app list --tenant TENANT` shows which app, and `sanad app status --name NAME --tenant TENANT` shows why.

**Repair.** If it began with a release, roll back with `sanad app rollback`. If the image was revoked, only a release with another image brings Pods back, because the cluster refuses every new Pod with the old one. If several apps have the same trouble, a worker is down: `kubectl --context kind-sanad get nodes`.

**Over** when the app is Ready.

**Without figures.** The observer shows the figures of the journal. If it cannot read the journal, FiguresMissing fires. If it has ended, ProcessDown fires as well.

### StatusUnknown

Nobody has seen for some time how an app is doing. That says nothing about the app itself.

**Look.** The status needs Argo CD, the cluster and the observer. `kubectl --context kind-sanad -n argocd get pods` answers for the first two, and ProcessDown or WorkFails for the third.

**Repair.** Start what is down. If Argo CD's Pods are missing altogether, `make argocd` installs it again.

**Over** when the app has a health again, usually within ten seconds.

**Without figures.** The observer shows the figures of the journal. If it cannot read the journal, FiguresMissing fires. If it has ended, ProcessDown fires as well.

### AutoscalerBlind

An app is Ready, but nobody measures its load, so its autoscaler leaves the number of Pods as it is.

**Look.** `kubectl --context kind-sanad -n kube-system get pods -l app.kubernetes.io/name=metrics-server`. One Pod has to be there, with the status Running. `No resources found` means that metrics-server is missing.

**Repair.** `make metrics` installs it again. Do not set the number of Pods by hand: the autoscaler owns that number, and the next round changes it.

**Over** when the reason has gone from the app's status, about a minute after metrics-server is back.

**Without figures.** The observer shows the figures of the journal. If it cannot read the journal, FiguresMissing fires. If it has ended, ProcessDown fires as well.

## Are there copies for the worst case?

The recovery store has a copy of all that nobody could make again. The log of the journal gets there about every minute, and a copy of the whole journal and of the whole forge once a day. The process `backup` brings them, and its log is `lab/platform/backup.log`. It can add copies there, but neither read nor delete one.

### JournalCopyLate

The journal's log gets to the store in two steps, and the alert names the place where it waits. The database puts a finished file into `lab/recovery/wal`, and the process `backup` brings it from there to the store.

**Look.**

- `database`: `docker logs --tail 20 sanad-database`. The line `archive command failed` stands beside the reason.
- `store`: `grep '"level":"WARN"' lab/platform/backup.log | tail -n 3`. `cat lab/platform/store` names the store.

**Repair.** For the store, wake the computer or free some room there. For the database, the usual reason is a full disk. If the log says that a file with this name is there already, somebody has put a new database beside the folder of an old one. Move the folder away and make an empty one, as `make services-down` does. Never delete the folder, because it may hold the only copy of the last minutes.

**Over** when the tile "Not copied yet" is back below a minute. Nothing has to be repeated.

**Without figures.** These figures end only together with the process, and then ProcessDown and FiguresMissing fire.

### CopyMissing

There is no daily copy of the journal or of the forge, or the newest one is more than 26 hours old. The process makes one after 24 hours and tries again every hour.

**Look.** `grep '"level":"WARN"' lab/platform/backup.log | tail -n 3` says why the last attempt failed.

**Repair.** Bring back what the warning names, usually the store or a container. Then `make backup` makes both copies at once. The forge does not answer for some seconds meanwhile, and the platform waits for it.

**Over** when the tiles with the newest copies show a short time again.

**Without figures.** These figures end only together with the process, and then ProcessDown and FiguresMissing fire.

### LogGap

A file of the journal's log is missing in the store, between two others. A database that is restored from there takes the gap for the end of the log.

**Look.** `grep log_gap lab/platform/backup.log | tail -n 1` names the first place that is missing. The process has already made a new copy of the whole journal, if it could, and that copy does not need the file.

**Repair.** If the alert stays, the new copy has failed: go on as for CopyMissing. Then find out who has deleted the file. The process cannot do that, and nobody should work in the folder of the store by hand.

**Over** when the tile "Gaps in the log" is 0.

**Without figures.** These figures end only together with the process, and then ProcessDown and FiguresMissing fire.

### RoomLow

Less than 5 GB are left on the disk of this computer, or on that of the recovery store.

**Look.** `df -h .` and `du -sh lab/* | sort -h | tail -n 5` here, or the same on the other computer.

**Repair.** Here, old images usually take the most: `docker image prune` deletes the ones that no container uses. On the store, the backups and the images grow for a week and then stay as they are, so look for something else first. Do not delete anything in the folder of the store. The process deletes what is old enough.

**Over** when there is more than 5 GB again.

**Without figures.** These figures end only together with the process, and then ProcessDown and FiguresMissing fire. If only the store is away, JournalCopyLate fires.

### MemoryLow

Less than 1 GB of memory has been left on this computer for five minutes.

**Look.** `docker stats --no-stream` and `top` show who has it.

**Repair.** End what is not needed. Every container has a limit of its own, so it is usually a build or a test beside the platform.

**Over** when more than 1 GB is free again.

**Without figures.** These figures end only together with the process, and then ProcessDown and FiguresMissing fire.

## Does the monitoring see everything?

### FiguresMissing

A whole group of figures is missing. The alerts that need them cannot fire, so look at these things by hand until the figures are back.

| Figures | Come from | Silent until they are back |
| --- | --- | --- |
| of the journal | the status observer, out of the journal | OperationStuck, MergeUnresolved, ReleaseUnfinished, MainChangedOutside, EmergencyAccessOverdue, WritesStopped, AuditTrailHeld, AppDegraded, StatusUnknown, AutoscalerBlind |
| of the processes | all processes | WorkFails, RecordsNotCompared |
| of the API | the API | ApiFailing |
| of the controller | its Pods, through the cluster | ReconcileErrors |
| of the probes | the container of the probes | ServiceAway |
| of the copies | the process `backup`, once the recovery store has answered it | JournalCopyLate, CopyMissing, LogGap, RoomLow, MemoryLow |

**Look.** <http://127.0.0.1:9090/targets> shows what Prometheus cannot ask, and the error.

**Repair.** Bring the process back that shows them. If the observer runs, it cannot read the journal: go on with ServiceAway for the database. If the process `backup` runs, the recovery store does not answer.

**Over** when the panels of the dashboards have values again.

**Without figures.** Missing figures are what sets off FiguresMissing. Only without Prometheus it is silent, and then the Watchdog is missing.

### MonitoringPartDown

One of the four containers of the monitoring has stopped.

**Look.** `docker compose -f deploy/monitoring/compose.yaml ps -a`.

**Repair.** `make monitoring`. All data is kept.

**Over** when all four are healthy.

**Without figures.** A part that does not answer counts as down, so MonitoringPartDown itself fires. It cannot say that Prometheus or Alertmanager is down, because it needs both.

### Watchdog

This alert always fires, and it asks for nothing. It shows that Prometheus, Alertmanager and the way to the receiver work. **If it is missing**, nobody hears of any other alert: run `docker compose -f deploy/monitoring/compose.yaml ps -a`, and then `make monitoring`.

**Without figures.** It needs none.
