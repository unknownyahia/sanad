# Sanad: system architecture

## On one screen

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="sanad-overview-dark.svg">
  <img alt="Five rings, and under each one the parts that close it: requested by a developer in the portal or with the command line, approved by a maintainer in Forgejo, merged by the merge service, rolled out by Argo CD into the Kubernetes cluster, and running, which the status observer proves on every Pod" src="sanad-overview-light.svg">
</picture>

The five rings are the ones that the portal shows on the page of every app. Each ring is closed by somebody else and leaves a record. Under it stand the parts that do that.

## In detail

![Sanad system architecture](sanad-architecture.svg)

Both figures show what runs in the lab. [The design](../design.md) says what each part guarantees, [Internals](../internals.md) how each process works, and [Results](../results.md) how it was tested.

## Which file to use

| Use | File |
| --- | --- |
| A README or a web page | `sanad-overview-light.svg` and `sanad-overview-dark.svg` |
| Word and slides | `sanad-architecture_600dpi.png` |
| LaTeX and printing | `sanad-architecture.pdf` |
| Further editing, and web pages with a lot of room | `sanad-architecture.svg` |

At 100% the detailed figure is 275 × 199 mm, which fits an A4 page in landscape. The smallest text is then 5.6 pt, so give the figure a full page. The other one can be read at two thirds of its size, as GitHub shows it.

## The path of a change

The numbers are the ones in the detailed figure. The state is the one that the operation has when the step is finished.

| Step | What happens | State |
| --- | --- | --- |
| 1 · Sign in | The command line or the portal signs the person in at Keycloak and receives an access token. | |
| 2 · Request | The client sends the change to the API, with the token and a unique key. | |
| 3 · Store | The API checks the token and the tenant role and writes out every default. One transaction stores the operation, its first audit event, a job, and the app's reservation. | `Accepted` |
| 4 · Propose | The Git worker claims the job and pushes one commit to the tenant's repository as the proposal `op-<operation ID>`. | `AwaitingApproval` |
| 5 · Approve | A maintainer who did not make the request approves that commit in Forgejo. A new commit needs a new approval. The merge service then claims the operation. | `Merging` |
| 6 · Merge | The merge service checks the approval, the base, and the policy again, and merges. If the image is new, it has already verified the signature, copied the image to the recovery store, and added it to `image-decisions`. | `Approved` |
| 7 · Record and list | The merge service copies `main` to its mirror and adds the merge to the ledger. It writes the lifecycle of a new or retired app to the ledger and then to `app-lifecycles`. | `Syncing` |
| 8 · Sync | Argo CD reads `main` every 10 seconds and applies the `Application` with the tenant's own account. Admission refuses it if its lifecycle or image is not allowed, and Argo CD tries again. | `Progressing` |
| 9 · Run | The application controller creates the Deployment, the Service, the autoscaler, and the disruption budget, and puts the release ID on every Pod. | |
| 10 · Prove | The status observer compares Argo CD, the `Application`, and every Pod. The operation succeeds only when all three show this release. | `Ready` |

## What the figures leave out

- Rollback, decommissioning, and archiving follow the same path with a different request.
- The backup process also copies the forge once a day, without an arrow of its own.
- Emergency changes by the operator bypass this path. [Internals](../internals.md#emergency-change) describes them.

## Change the figures

All text and positions of the detailed figure are in `source/figure.py`, and those of the other one in `source/overview.py`.

~~~sh
pip install fonttools brotli uharfbuzz playwright pikepdf pillow
python -m playwright install chromium
cd docs/architecture/source
python render.py preview     # checks the layouts and writes pictures into out/
python render.py all         # writes the SVG, PDF, and PNG files again
~~~

The layout check reports text that does not fit, text that touches something else, and arrows that cross a card or each other.

The typeface is IBM Plex, under the SIL Open Font License. The icons are from Lucide, under the ISC License. Both licenses are in `source/`.
