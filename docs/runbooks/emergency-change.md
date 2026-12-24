# Emergency change

This is the way past the merge service. One named person changes `main` of one tenant directly, for a short time. Afterwards the last approved content comes back, and the wanted change goes the normal way.

## Is this the right page?

**As long as the platform works, a normal request is faster.** `sanad app rollback` with one approval takes about a minute. Use this page only if an app does harm now and the merge service, the journal or the API cannot help.

Come here as well when `main` was changed by somebody already, for example because MainChangedOutside fires. Then do step 1, and go on with step 5.

**Nobody is above the rules of the cluster, on this way either:**

- An image has to be approved, and must not be revoked.
- A retired app does not come back, and neither does an archived one. That holds for every administrator.
- The Pods have to fit into the tenant's quota.

## The steps

1. **Pause the platform.** [Stop and reopen](stop-and-reopen.md) says what that means for everybody else, and how to do it when the API is down.

   ~~~bash
   sanad admin restrict --comment "web writes wrong invoices, and the merge service is down" --watch
   ~~~

2. **Give one person access.** The person needs an account in the forge that the platform knows. Take the shortest time that is enough. The limit is 240 minutes.

   ~~~bash
   make emergency TENANT=team-alpha PERSON=mona MINUTES=30 REASON="web writes wrong invoices"
   ~~~

   The command shows the address of the repository. It stays open until somebody presses Enter or the time is over, and then takes the right back.

3. **Make the change.** The person does this in another window, with the address from step 2 and their own password. The file of an app is `apps/NAME.yaml`. Every change of it needs a new release ID, or the cluster refuses it. The message says why, because it stays in the history.

   ~~~bash
   git clone http://mona@127.0.0.1:3000/OWNER/apps.git emergency && cd emergency
   sed -i "s/^    id: rel-.*/    id: rel-$(cat /proc/sys/kernel/random/uuid)/; s/^    replicas: .*/    replicas: 3/" apps/web.yaml
   git commit -am "Give web three Pods, because it writes wrong invoices with two"
   git push
   ~~~

   Argo CD brings it to the cluster within a minute. `sanad app status` shows the app as Degraded with the reason `outside_change`, because the platform does not know this release.

4. **Take the access back.** Press Enter in the window of step 2. If that window is gone, use this:

   ~~~bash
   make emergency-end TENANT=team-alpha
   ~~~

5. **Put `main` back.** The app then gets its last approved release again, until the normal request has merged. So have that request ready, and a maintainer who can approve it.

   ~~~bash
   make put-back TENANT=team-alpha
   ~~~

   This adds a commit with the content of the last recorded merge. The history keeps the emergency change. The command also ends an access that is still open.

6. **Open the platform.** The merge service looks at `main` every five seconds. If the answer still names the change, wait for that long and repeat the command.

   ~~~bash
   sanad admin open --comment "main is as it was"
   ~~~

7. **Submit the wanted change as a normal request.**

   ~~~bash
   sanad app update --tenant team-alpha --file web.yaml --watch
   ~~~

8. **See that the record is complete.** It shows who paused the platform, who had access from when to when, when `main` was changed and when it was back, and all the reasons.

   ~~~bash
   sanad admin changes --limit 20
   ~~~

   Then [write down what happened](alerts.md#write-down-what-happened).

## When something goes wrong

- **The computer stopped during step 2 or 3.** The right is still there, and nobody can open the platform. `make platform` takes it back as soon as its time is over, and `make emergency-end` does it at once. The alert EmergencyAccessOverdue fires if nobody does either.
- **`make put-back` says that the merge service is still finding out about a merge.** Then the outcome of a merge is not clear yet. Wait until `sanad admin status` shows nothing unfinished.
- **`make put-back` says that `main` no longer has the last merge.** Somebody has replaced the history of `main` instead of adding to it. The copy of the repository on the recovery store still has every merge. [Restore](restore.md) says how to bring it back.
