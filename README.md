# Sanad

**A self-service platform that deploys HTTP services to Kubernetes through reviewed pull requests. Every running version leads back to who asked for it, who approved it, and what exactly it is.**

![The page of an app. Below its name and state stand five joined rings: Requested by dana, Approved by mona, Merged into main, Rolled out to the cluster, and Running](docs/pictures/app.png)

This is the page of an app. *Sanad* (سند) is the Arabic word for the chain that leads a statement back to its source. Here it has five rings, from the request to the Pods that run now, and the links below them lead to the records. The last ring is filled only while every Pod of the approved release is ready.

It is a personal project, built and tested in a lab on one laptop.

## The problem

Kubernetes runs whatever somebody has applied. Months later, it is often hard to say who wanted the version that runs now, who agreed to it, and whether it is the one that was reviewed. Rules like "always open a pull request" get skipped when there is no time.

With Sanad, a change has to pass the review to get into the cluster, so the record writes itself:

1. A developer fills in a form, or writes a small YAML file, and sees exactly what will change.
2. Sanad opens a pull request, which its pages call a proposal, and a maintainer who did not ask for the change approves it.
3. A merge service checks everything again, such as the approval and the signature of the image, and merges. Outside of an [emergency](docs/runbooks/emergency-change.md), nobody else can change the branch `main`.
4. Argo CD brings the change into the cluster. An admission rule there refuses it from anybody else, even from an administrator with `kubectl apply`. The app is called **Ready** only when the platform has seen every Pod ready with the new version.
5. If something goes wrong, the page says what kind of problem it is, and who has to act.

Sanad builds on Argo CD and a protected branch, and adds three things to them. Everything is checked once more right before the merge, and not only when somebody last looked. Every Pod carries the ID of its release, so **Ready** is proven for exactly this version. And a second record of every decision, the ledger, outlives the loss of the Git server.

## A change, a failure, and the way back

![dana asks for a new version of the app hello, mona approves exactly this commit, and five rings close one after the other until every Pod is proven. Then a bad version breaks the chain while the old Pods go on serving, and a rollback, approved like every other request, closes it again](docs/pictures/demo.gif)

All pages, answers and times in it come from the lab. The waiting is cut, and the bar says how long it really took.

## How it is built

<a href="docs/architecture/README.md">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/architecture/sanad-overview-dark.svg">
    <img alt="Five rings, and under each one the parts that close it: requested by a developer in the portal or with the command line, approved by a maintainer in Forgejo, merged by the merge service, rolled out by Argo CD into the Kubernetes cluster, and running, which the status observer proves on every Pod" src="docs/architecture/sanad-overview-light.svg">
  </picture>
</a>

Sanad itself is seven programs in Go: the API, the portal, a Git worker, the merge service, a status observer, a backup process, and a Kubernetes controller, which turns each approved app into Pods. They work with these products:

- **PostgreSQL** holds the journal: every request and its history.
- **Forgejo** is the Git server, or forge. Its branch `main` says what should run.
- **Argo CD** brings the changes from Git into the cluster.
- **Keycloak** does the sign-in, **cosign** checks the signatures of the images, and **Prometheus** and **Grafana** show how the platform is doing.

[The design](docs/design.md) explains the decisions, and what each one costs.

## More pictures

| **A release that fails.** The page says what is wrong and who has to act. The two old Pods go on serving. | **A request,** with everything that has happened to it. |
| --- | --- |
| ![The page of an app whose new release is blocked. The fourth ring is broken: Rollout has stopped, reason not_healthy](docs/pictures/failed.png) | ![The page of a request](docs/pictures/request.png) |
| **Is the platform healthy?** In the two gaps it was off, for the tests of the restore and of the upgrade. | **Do the changes arrive, and are the backups new enough?** |
| ![Dashboard: Platform health](docs/pictures/dashboard-platform-health.png) | ![Dashboard: Release and recovery](docs/pictures/dashboard-release-recovery.png) |

## The most important numbers

Everything ran on one laptop with 16 GB of memory, except the backups and the ledger, which were on another computer. A script computes each number from the raw data, and [the rules](docs/measurement-protocol.md) were fixed before these runs. [The results](docs/results.md) have the rest. Only the web pages of the platform have changed since.

| What was tried | How often | What came out |
| --- | --- | --- |
| From the merge of a change until the new version is proven on all three Pods, with the image already on the workers | 30 times | 27.8 s in the median, 32.6 s at most. With plain `kubectl apply`, the same change takes 8.0 s. Most of the difference is waiting until Argo CD looks into Git again. |
| Requests to an app while it is updated | 60 updates | 0 of 15,633 were lost. |
| Faults caused on purpose, from a crashed worker node to a frozen database | 28 kinds, at least once each | Each ended [as it should](docs/results.md#28-faults). |
| A worker node crashes | 3 times | All Pods of the app run again after at most 5.9 min. Until Kubernetes notices the loss, some requests fail: 1,135 of 14,127, and at worst there was no good answer for 30.2 s. |
| The cluster, the database, the Git server and the registry are lost | once | After 5.9 min, a new cluster runs with the data of the backups, and a new change is Ready there. The last 45.4 s of work were lost. The laptop and the sign-in service were still there. |
| The platform is upgraded while apps run | once | No Pod of an app was replaced. For 29.9 s, nobody could ask for a change. |
| One request a second to the API, and one to an app | for 8 hours | 28,800 of 28,800 good answers from the API, and 28,800 of 28,800 from the app. |

## Known limits

- It is a lab: there is no TLS, six of the seven programs run in a terminal beside the cluster, and nobody is called when an alert fires.
- It runs one kind of app: an HTTP service that keeps no data, and that only the other apps of its team can reach.
- It checks who has built an image, but does not build any. Its own programs are not signed.
- One way past the independent approval is known. In the few seconds between the last check and the merge, the approver would have to take the approval back, and the requester would have to be a maintainer too and approve instead.

[All known limits](docs/known-limits.md), and what the tests cannot show.

## Start it

You need Ubuntu 24.04 on an Intel or AMD processor, for example in WSL 2 on Windows, with 11 GB of memory for Linux and 50 GB of free disk space. A second computer is not necessary, because the backups can stay in a folder. Clone this repository and run the commands there. A downloaded ZIP file does not work, because the platform needs the Git commit. Everything listens on 127.0.0.1 only.

~~~bash
bash setup.sh        # installs Docker, Go, kubectl, kind and cosign. Then restart Ubuntu
make lab             # a Kubernetes cluster with three workers and Argo CD, in about five minutes
make services        # the Git server, the database, the registry and the sign-in
make controller      # the platform's own controller, which runs in the cluster
make platform        # its other six programs, until Ctrl-C, so give it a terminal of its own
~~~

[Start and stop](docs/runbooks/start-and-stop.md#the-first-time) goes on from here with its step 4. It sets up two teams, which the pages call tenants, and has the addresses, the passwords, and the way to remove everything. The [quickstart](docs/quickstart.md) then leads through a new app, a change, a failed release, a rollback and the removal, in about an hour.

## What to read next

| You want to | Read |
| --- | --- |
| know why it works, and what was given up | [The design](docs/design.md), and [internals](docs/internals.md) with the steps of each program |
| change the code | [Development](docs/development.md) and [the tests](tests/README.md) |
| use it | [What an app needs, and what its states mean](docs/apps.md), [the command line](docs/cli.md), [the API](contracts/openapi.yaml) |
| look after it | [The runbooks](docs/runbooks/), from [an alert](docs/runbooks/alerts.md) to [the loss of everything](docs/runbooks/restore.md) |
| know what was measured, and which vulnerabilities its parts had | [Results](docs/results.md), [known holes](docs/known-holes.md) |

## How it was made

I built Sanad with Claude Code, an AI coding tool from Anthropic. I set the goal and made the decisions.

## License

Sanad is under the [MIT License](LICENSE). Two things in it are by others and keep their own licenses: the typeface IBM Plex ([SIL Open Font License](internal/portal/static/LICENSE-IBM-Plex.txt)), and the Lucide icons in the architecture figures ([ISC License](docs/architecture/source/icons/LICENSE-lucide.txt)).
