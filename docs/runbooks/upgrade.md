# Upgrade the platform

Use this page to bring another version of the platform into force. The apps go on, and none of their Pods restarts. For a few minutes nobody can send a request, and nothing merges.

You need the folder of the project, the terminal of `make platform`, and the rights of an administrator.

## Before

1. See that nothing is wrong now. Only Watchdog may be at <http://127.0.0.1:9093>.

2. Make fresh copies. They are your way back.

   ~~~bash
   make backup
   ~~~

3. Pause new work, and wait until nothing from before the pause is left.

   ~~~bash
   sanad admin restrict --comment "A new version of the platform" --watch
   ~~~

   Requests that wait for an approval stay where they are. A release that has merged goes on in the cluster, also while the platform is away.

## Exchange the programs

1. Press Ctrl-C in the terminal of `make platform`.

2. Get the new version, for example with `git pull`.

3. Bring it into force around the platform:

   ~~~bash
   make services
   make contracts
   make controller
   ~~~

   `make services` replaces only a service whose version or settings have changed. The two Pods of the controller are replaced one after the other.

   If `versions.lock` has another version of Argo CD or metrics-server now, run `make argocd` or `make metrics` as well. For another version of Kubernetes, make a [new cluster](start-and-stop.md#after-the-computer-was-off) instead.

4. Start the platform again. If the new version needs that, it first changes the journal.

   ~~~bash
   make platform
   ~~~

5. Give every tenant the rights that the new version wants, and start the monitoring again:

   ~~~bash
   make tenant FILE=deploy/local/team-alpha.yaml
   make tenant FILE=deploy/local/team-beta.yaml
   make monitoring
   ~~~

## After

1. Open the platform.

   ~~~bash
   sanad admin open --comment "The new version runs"
   ~~~

2. See that the requests that waited go on.

   ~~~bash
   make trace
   ~~~

3. Take one small change from the request to Ready.

## If the new version does not work

The apps do not need the platform, so there is time. The reason is in the logs in `lab/platform`, and a corrected version comes in the same way.

The old version does not start again once the new one has changed the journal. It says "a newer version of the platform has changed this journal". The only way back is then the copy that you made before: get the old version, and follow [Restore](restore.md) for the database and the forge. Every merge since the copy comes back from the ledger. Nobody has tried this way back with two real versions.
