# Development

This page goes from an empty computer to the folder with the code, and lists every command. [Start and stop](runbooks/start-and-stop.md) goes on from there to a running platform. [Design](design.md) and [Internals](internals.md) explain what the code does.

[Prepare the computer](#prepare-the-computer) · [Commands](#commands) · [Contracts](#contracts) · [Versions](#versions) · [If something goes wrong](#if-something-goes-wrong)

## Prepare the computer

The lab needs Ubuntu 24.04 on an Intel or AMD processor, 11 GB of memory for Linux alone, and 50 GB of free disk space. A laptop with 16 GB of memory is enough. `setup.sh` also has the downloads for arm64, but the Makefile builds the images only for amd64. On a computer that runs Ubuntu itself, begin with the second list.

**In Windows**

1. Check in Settings → System → Storage that drive C: has at least 50 GB free.
2. Set the computer to never sleep while it is plugged in. Some tests take hours, and sleep stops them. Closing the lid puts a laptop to sleep too.
3. Open Terminal as administrator and run `wsl --install -d Ubuntu-24.04`. Restart the computer, and open Ubuntu from the Start menu. If it is not there, run the same command again. Ubuntu asks you to choose a user name and a password.

**In Ubuntu**

1. Clone this repository into your home folder. A downloaded ZIP file is not enough, because the platform writes down which commit its rules come from. In WSL, Linux is [slow on files that are on the Windows drive](https://learn.microsoft.com/en-us/windows/wsl/filesystems#file-storage-and-performance-across-file-systems).

   ~~~sh
   sudo apt update && sudo apt install -y git
   cd ~
   git clone ADDRESS sanad    # the address of this repository
   cd sanad
   ~~~

2. Install the tools.

   ~~~sh
   bash setup.sh
   ~~~

   It installs Docker, Go, kubectl, kind and cosign, raises two kernel limits, and loads the network modules. In WSL, it also gives Linux 11 GB of memory and turns off Ubuntu's own time service. Windows already sets the clock, and with both at work it [runs too fast](https://github.com/microsoft/WSL/issues/42426). If it cannot write the setting for the memory, it shows the lines and says where to put them. Warnings that a module was not found matter only if `make doctor` misses the network modules later. All of this takes about three minutes with a fast connection. You can run the script again at any time.

3. In WSL, close Ubuntu, run `wsl --shutdown` in PowerShell, and open Ubuntu again. On any other Ubuntu, log out and in again. The new settings apply only after that.

4. Go back to the folder and run the tests that need no lab.

   ~~~sh
   make doctor
   make check
   make check-db
   make test
   ~~~

   Each of them should pass on an untouched copy. If one fails, find out why before you change anything.

Now the computer is ready for [the lab](runbooks/start-and-stop.md#the-first-time). While it runs, close browsers and other large programs. After a shutdown, [make a new cluster](runbooks/start-and-stop.md#after-the-computer-was-off). The services keep their data.

Everything that the lab generates goes into the folder `lab/`: programs, logs, passwords, keys and local copies. Git ignores it.

## Commands

`make help`, or `make` alone, lists them too.

**Tests without a lab**

| Command | What it does |
| --- | --- |
| `make doctor` | Checks that the computer is ready, and says how to fix what is not |
| `make check` | Compares the documents, the schema, the API, the Kubernetes files and the fixtures, and runs the tests that need no server, in under a minute |
| `make check-db` | Tests the journal on PostgreSQL 18, in a container that is deleted afterwards. `DSN=...` names another server. |
| `make test` | Runs the Go tests, and checks that they compare the code with the current [reference](#contracts). Tests that need the lab are skipped. |
| `make check-monitoring` | Tests the rules of the alerts on invented figures |

**The lab**

| Command | What it does |
| --- | --- |
| `make lab` | Creates the cluster with everything that belongs into it. This runs `make doctor`, `make cluster`, `make argocd` and `make metrics`. |
| `make cluster` | Creates the cluster and its network, and applies the platform's contracts |
| `make contracts` | Brings the platform's resource, rights and admission rules in a running cluster up to date. An [upgrade](runbooks/upgrade.md) needs that. |
| `make argocd` | Installs Argo CD, and takes away the rights that it does not need |
| `make metrics` | Installs metrics-server, which the autoscaler needs, or repairs it |
| `make services` | Starts the forge, the database, the registry and Keycloak beside the cluster. The first time, it also makes the lab's passwords and its key for images. `ONLY=database` takes only one of them. |
| `make services-stop` | Stops these services and keeps their data |
| `make services-down` | Deletes these services with everything stored in them. It keeps the archive of the journal in `lab/recovery/old`. |
| `make controller` | Builds the application controller, pushes it to the lab's registry, and runs two replicas |
| `make monitoring` | Starts Prometheus, the alerts and Grafana, or brings a changed file into force |
| `make monitoring-stop` | Stops them and keeps their data |
| `make down` | Deletes the cluster and everything in it |

**The platform**

| Command | What it does |
| --- | --- |
| `make platform` | Prepares the stores, and runs the platform's processes in this terminal until Ctrl-C. `RECOVERY_STORE=you@computer:folder` keeps the ledger and the copies on another computer, and the first choice is remembered. |
| `make database` | Prepares only the journal: runs the missing migrations, and gives each process its own login. `make platform` does that too. |
| `make tenant FILE=deploy/local/team-alpha.yaml` | Sets up the tenant that the file describes, or brings a changed file into force. Start `make platform` before that, because it prepares the stores. |
| `make administrators NAMES="vera"` | Says who may use `sanad admin`, and takes that right from everybody else |
| `make cli` | Builds the [command line](cli.md) as `lab/bin/sanad` |
| `make fixture` | Builds the test service as two images |
| `make images` | Plays the build service of a company: builds these two images, signs them, and shows their addresses. The [quickstart](quickstart.md) uses them. |
| `make trace ID=...` | Shows everything that happened to one operation, from the journal and from every log. Without an ID, it shows the open ones. |

**When something has happened**

| Command | What it does |
| --- | --- |
| `make emergency TENANT=... PERSON=... REASON="..."` | Lets one person push to `main` of a tenant, for 30 minutes or for `MINUTES=...`. The runbook for an [emergency change](runbooks/emergency-change.md) says when. |
| `make emergency-end TENANT=...` | Takes that right back, if the command above could not do it |
| `make put-back TENANT=...` | Gives `main` of a tenant the content of the last recorded merge again |
| `make revoke IMAGE=... REASON="..."` | [Revokes an image](runbooks/images.md#revoke-an-image) for good, also while the API is down |
| `make backup` | Copies the journal and the forge to the recovery store now, for example before an upgrade |
| `make restore` | Fills new volumes for the journal and the forge from these copies. The [runbook](runbooks/restore.md) has its options. |
| `make recover` | Compares all stores after a loss, and says what it would do. With `REASON="..."` it does that. |
| `make hold-syncs` | Tells Argo CD to stand still. `make restore` does that by itself, and `make recover` ends it. |

**Tests on the lab**

| Command | What it does |
| --- | --- |
| `make check-journal` | Runs the Go tests of the processes with the lab's database, in about a minute |
| `make check-controller` | Runs the tests of the controller's loop on the cluster, in under a minute |
| `make check-cluster` | Runs the tests of the Kubernetes files on the cluster, in about two minutes |
| `make check-argocd READ_URL=... PUSH_URL=...` | Tests how Argo CD signs in, retries and refuses, in 20 minutes. `tests/m0/m0_07_argocd.py` prepares the two repositories for it and runs it. |
| `make scan` | Lists the parts of the platform's programs, and looks for [known holes](known-holes.md) in them. It needs the internet. |

The larger tests, which stop processes, cut connections and delete stores, are scripts of their own. [The tests](../tests/README.md) lists them.

## Contracts

The platform is one Go module. `cmd/` has a folder for each program, and `internal/` has the packages. What the parts have to agree on stands in the files of [`contracts/`](../contracts/), [`migrations/`](../migrations/) and [`deploy/`](../deploy/), and each of these files has a test.

| File | What it settles | Test |
| --- | --- | --- |
| [`0001_journal.sql`](../migrations/0001_journal.sql) | The journal, every change of a state, which process makes it, and the evidence that it needs | `make check-db` |
| [`0002_revoked_images.sql`](../migrations/0002_revoked_images.sql), [`0003_fair_queue.sql`](../migrations/0003_fair_queue.sql), [`0004_one_claim_at_a_time.sql`](../migrations/0004_one_claim_at_a_time.sql) | The journal knows every revoked image, and one tenant cannot take all places of the Git worker | `make check-db` |
| [`0005_monitoring.sql`](../migrations/0005_monitoring.sql), [`0006_operators.sql`](../migrations/0006_operators.sql), [`0007_recovery.sql`](../migrations/0007_recovery.sql) | The figures for the alerts, what an administrator may do and its record, and the way back after a loss | `make check-db` |
| [`openapi.yaml`](../contracts/openapi.yaml) | Every route, header, error code and reason | `make check` |
| [`application-crd.yaml`](../deploy/base/application-crd.yaml) | The `Application` resource | `make check-cluster` |
| [`admission.yaml`](../deploy/base/admission.yaml) | Who may change a spec, and which lifecycles and images are admitted | `make check-cluster` |
| [`platform.yaml`](../deploy/base/platform.yaml), [`tenant.yaml`](../deploy/base/tenant.yaml) | Accounts, roles, quota, network rules, and each tenant's Argo CD objects | `make check-cluster` |
| [`application-controller.yaml`](../deploy/base/application-controller.yaml) | The two replicas of the application controller | `make controller` |
| [`forge-rule.json`](../contracts/forge-rule.json) | The rule on every tenant's `main`: who may merge, and whose approval counts | [`m0_03_protection.py`](../tests/m0/m0_03_protection.py), [`m0_04_reviews.py`](../tests/m0/m0_04_reviews.py) |
| [`argocd.yaml`](../deploy/base/argocd.yaml) | Argo CD's settings and its reduced role | `make check-argocd` |
| [`kind.yaml`](../deploy/local/kind.yaml), [`registry-hosts.toml`](../deploy/local/registry-hosts.toml), [`audit-policy.yaml`](../deploy/local/audit-policy.yaml) | The lab cluster, the way from its nodes to the registry, and its audit log | `make lab` |
| [`fixtures/`](../contracts/fixtures/) | Release A of an app, release B, A again, and one with automatic scaling, each with its exact output | `make check` |
| [`reference.py`](../contracts/tests/reference.py) | The normal form of a spec, its fingerprint, the rendered resources, and the rule for `Ready` | `make check`, `make check-cluster` |
| [`test_merge_rules.py`](../contracts/tests/test_merge_rules.py) | The commit of a proposal, the rule for reviews, and the check of a merge | `make check` |
| [`test_ledger.py`](../contracts/tests/test_ledger.py) | The recovery ledger and the recovery point | `make check` |
| [`check_merge_protocol.py`](../contracts/tests/check_merge_protocol.py) | Every order of a merge, a withdrawal, a late call and a crash | `make check` |
| [`check_contracts.py`](../contracts/tests/check_contracts.py) | That the documents in this folder and the files above agree | `make check` |

The Python files are the reference for the rules, and the Go code has to give the same answers. Two scripts with the name `generate.py`, in the `testdata` of [`internal/application`](../internal/application/) and of [`internal/mergerules`](../internal/mergerules/), write the answers of the reference into JSON files. The Go tests read these.

To change a contract, change the file, its test, and the tables in [Design](design.md) together. Then run `make check` and `make test`. If the reference gives other answers now, write its files again first:

~~~sh
lab/venv/bin/python -B contracts/tests/reference.py --write
lab/venv/bin/python -B internal/application/testdata/generate.py
lab/venv/bin/python -B internal/mergerules/testdata/generate.py
~~~

A migration that has been released never changes. A change of the journal is a new one with the next number, and `make platform` runs the ones that are missing.

## Versions

[`versions.lock`](../versions.lock) has every version and digest that the lab uses, also those of the tools that only the tests need. `make check` compares it with the other files.

| Part | Version | Reason |
| --- | --- | --- |
| Kubernetes | 1.37, through kind 0.33.0, with kubectl 1.37.4 | Argo CD 3.6 is [tested](https://argo-cd.readthedocs.io/en/stable/operator-manual/installation/#tested-versions) with 1.34 to 1.37 |
| Argo CD | 3.6.7, core install | It can sync as each tenant's own account, and the core install leaves out parts that this platform does not use |
| Network plugin | Calico 3.33.1 | It enforces NetworkPolicy and is [tested](https://docs.tigera.io/calico/latest/getting-started/kubernetes/requirements) with Kubernetes 1.37. The plugin built into kind 0.33.0 [drops waiting connections](https://github.com/kubernetes-sigs/kube-network-policies/pull/403) whenever a network rule changes. |
| Go | 1.27.5, with controller-runtime 0.25.3 | controller-runtime 0.25 is built for the libraries of Kubernetes 1.37 and needs Go 1.26 or newer |
| Forge | Forgejo 15 LTS, patch 15.0.14 | The line with long support, [until 15 July 2027](https://forgejo.org/docs/latest/admin/release-schedule/) |
| Database | PostgreSQL 18 | The tests of the journal run on it |
| Sign-in | Keycloak 26.8.4 | It can mark access tokens with the type `at+jwt`, and the API accepts no other token |
| Registry | Distribution 3.1.5 | One small container that keeps images as plain files, which are easy to copy to the recovery store |
| Signatures | cosign 3.1.7 | The merge service tells a no from a failure by [the answers of this version](internals.md#the-decision-about-an-image) |
| Metrics for autoscaling | metrics-server 0.9.2 | It supports Kubernetes 1.34 and newer |
| Monitoring | Prometheus 3.13.7, Alertmanager 0.35.1, blackbox exporter 0.30.0 and Grafana 13.3.4 | Prometheus 3.13 is the line with long support, until 31 July 2027 |

Three addresses of the lab are written into the files:

| Address | What it is |
| --- | --- |
| `localhost:5001/approved/` | The path in the registry that holds approved images. The name works in Ubuntu, and `registry-hosts.toml` makes it work on the nodes of the cluster. |
| `http://sanad-forge:3000/` | The forge, as Argo CD reaches it |
| `http://127.0.0.1:8081` | The API |

Another registry means another path in `admission.yaml`, in the option `-registry` of the API, the merge service and the portal, and in the fixtures. `git grep -l localhost:5001/approved` finds every place. After that, write the files of the reference again as described [above](#contracts).

## If something goes wrong

| What you see | What to do |
| --- | --- |
| Error `0x80370102` while Ubuntu installs | Virtualization is off. Turn it on in the BIOS. Save your BitLocker recovery key before that, because Windows can ask for it after a change there. |
| `make doctor` still misses network modules after `setup.sh` | Run `wsl --update` and then `wsl --shutdown` in PowerShell |
| `toomanyrequests` during a download | Docker Hub [limits downloads](https://docs.docker.com/docker-hub/usage/) for each internet address, and many people can share one. Run `docker login` with a free account. |
| Windows becomes very slow | Close other programs. If that is not enough, delete one worker from `kind.yaml`, and make the cluster again. The tests need at least two. |
| Nothing answers after the computer was off | [Make a new cluster](runbooks/start-and-stop.md#after-the-computer-was-off) |
| `make platform` ends by itself | It prints the last line of every log. The whole logs are in `lab/platform`. |
| A request does not go on | `make trace ID=...` shows what each process has done with it and why it waits. [The reasons](apps.md#the-reasons) says who has to act. |
| An alert fires | [Alerts](runbooks/alerts.md) has a part for each one |
| A store is lost or damaged | [Restore](runbooks/restore.md). Throw nothing away before you have read it. |
