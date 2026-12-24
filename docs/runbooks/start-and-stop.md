# Start, stop and remove the lab

The lab is the whole platform on one computer: a Kubernetes cluster, the services that it needs, the platform's own processes, and the monitoring. Everything is on `127.0.0.1`, so nobody else on your network can reach it.

## The first time

1. Prepare the computer. [Development](../development.md#prepare-the-computer) goes from a Windows laptop to this folder. If you read this in the folder itself, in Ubuntu, begin there with "Install the tools". Then come back here. This command says that everything is ready:

   ~~~bash
   make doctor
   ~~~

2. Create the cluster, the services beside it, and the controller. That takes five to fifteen minutes, because the first time everything has to be downloaded.

   ~~~bash
   make lab
   make services
   make controller
   ~~~

3. Start the platform in a terminal of its own. It runs until you press Ctrl-C there. Wait until it says `The platform runs.`, and go on in another terminal.

   ~~~bash
   make platform
   ~~~

   The platform keeps copies of everything that nobody could make again. With this command they stay on this computer, in `lab/platform/recovery`. That is enough for a trial, and does not survive the loss of the computer. For anything else, name another computer that you reach with SSH, already at the first start: `make platform RECOVERY_STORE=you@computer:folder`. Every later start uses the same place. Do not simply name another one later: the platform does not work with a store that knows none of its merges. [Restore](restore.md#2-fill-the-lost-stores) has the way for that, in the row for a lost recovery store.

4. Set up both tenants with their people, name the administrator, and start the monitoring. `vera` looks after the platform in this lab, and nobody else may use the commands that begin with `sanad admin`.

   ~~~bash
   make tenant FILE=deploy/local/team-alpha.yaml
   make tenant FILE=deploy/local/team-beta.yaml
   make administrators NAMES="vera"
   make monitoring
   ~~~

5. See that it works. The [quickstart](../quickstart.md) is the best test.

   | Address | What it is | Who signs in |
   | --- | --- | --- |
   | <http://localhost:8082> | The portal | Everybody, with the passwords in `lab/secrets/keycloak` |
   | <http://127.0.0.1:3000> | The forge | Maintainers, with the passwords in `lab/secrets/forge` |
   | <http://127.0.0.1:9093> | The alerts. Only Watchdog may be there. It shows that alerts arrive. | Nobody |
   | <http://127.0.0.1:3001> | The dashboards | `admin`, with the password in `lab/secrets/grafana/admin` |

## After the computer was off

The cluster was cut off in the middle of its work, so make a new one. Nothing is lost by that. The services have kept their data, and every app comes back from there.

1. Make the new cluster:

   ~~~bash
   make down
   make lab
   make services
   make controller
   ~~~

2. Start the platform in a terminal of its own:

   ~~~bash
   make platform
   ~~~

3. Tell the new cluster about every tenant, and start the monitoring:

   ~~~bash
   make tenant FILE=deploy/local/team-alpha.yaml
   make tenant FILE=deploy/local/team-beta.yaml
   make monitoring
   ~~~

The apps are back after a minute or two, and count as Unknown until then. Only the old cluster had the [passwords of the apps](tenants.md#give-an-app-a-password), so put them in again.

## Stop for the night

1. Press Ctrl-C in the terminal of `make platform`. Whatever has begun goes on when you start it again.
2. Stop the rest:

   ~~~bash
   make monitoring-stop
   make services-stop
   ~~~

3. In PowerShell, `wsl --shutdown` gives the memory back to Windows.

Next time, go on with [After the computer was off](#after-the-computer-was-off).

## A second lab beside yours

Use this to try something from the very beginning. Both labs need the same ports and the same name for the cluster, so only one of them runs at a time. Yours keeps its data.

1. Stop yours as [for the night](#stop-for-the-night), and delete its cluster:

   ~~~bash
   make down
   ~~~

2. Put the project into another folder, and go on there:

   ~~~sh
   git clone . ../second
   cd ../second
   ~~~

3. Follow [The first time](#the-first-time). Give the second lab a name when you start its services. This folder remembers it.

   ~~~sh
   make services LAB=second
   ~~~

   If you forget the name, the command stops and says so. It never mixes the data of two labs.

4. When you are done, [remove everything](#remove-everything) in the second folder. Then go back to yours, and continue with [After the computer was off](#after-the-computer-was-off).

## Remove everything

This deletes every app, every repository, and the whole record of the lab in this folder. Only the copies in the recovery store are left, and [Restore](restore.md) can use them.

1. If somebody could still need something, make fresh copies with `make backup`.
2. Press Ctrl-C in the terminal of `make platform`.
3. Delete the monitoring, the services with their data, and the cluster:

   ~~~sh
   make monitoring-stop
   make services-down
   make down
   ~~~

4. The folder `lab` still has the passwords, the logs, and the figures. Keep `lab/secrets` as long as you keep the copies. Without the key in `lab/secrets/cosign`, no image from there is trusted. If you need nothing any more, delete the folder.
5. If the recovery store is on another computer, some things are left there: its folder, two lines in `~/.ssh/authorized_keys` that end with `sanad-platform:` or `sanad-backup:` and the name of the folder, and the scripts `sanad-recovery-gate.sh` and `sanad-backup-gate.sh` in `~/.ssh`. Nothing else uses them.
