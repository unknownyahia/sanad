# Known holes in the parts of the platform

The platform's programs use parts that other people have written. Holes in such parts become public, often after a program was built. This page says what was found in them, and what was decided about it.

`make scan` looks again. It lists the parts of every program and of the controller's image, compares the lists with the public databases, and looks which holes the code can reach. It fails if a finding is High or Critical, or can be reached, and has no decision here.

| Finding | Part | How serious | Decision | Why |
| --- | --- | --- | --- | --- |
| `GO-2026-6603`, `CVE-2026-78659` | golang.org/x/net 0.57.0 | High. The code could reach it. | Fixed on 23 December 2026 | 0.65.0 has the correction |
| `GO-2026-6610`, `CVE-2026-78660` | golang.org/x/net 0.57.0 | High. The code could reach it. | Fixed on 23 December 2026 | 0.65.0 has the correction |
| `GO-2026-6611`, `CVE-2026-78669` | golang.org/x/net 0.57.0 | High. The code could reach it. | Fixed on 23 December 2026 | 0.65.0 has the correction |
| `GO-2026-6612`, `CVE-2026-78663` | golang.org/x/net 0.57.0 | Critical. The code could reach it. | Fixed on 23 December 2026 | 0.65.0 has the correction |
| `GO-2026-6617`, `CVE-2026-97032` | golang.org/x/net 0.57.0 | High. The code could reach it. | Fixed on 23 December 2026 | 0.65.0 has the correction |
| `GO-2026-7051`, `CVE-2026-97044` | golang.org/x/net 0.57.0 | High. The code could reach it. | Fixed on 23 December 2026 | 0.65.0 has the correction |
| `GO-2026-6860`, `CVE-2026-78661` | golang.org/x/net 0.57.0 | High. No way from the code to it. | Fixed on 23 December 2026 | 0.65.0 has the correction |
| `GO-2026-7052`, `CVE-2026-97047` | golang.org/x/net 0.57.0 | High. No way from the code to it. | Fixed on 23 December 2026 | 0.65.0 has the correction |
| `GO-2026-6866`, `CVE-2026-97045` | golang.org/x/net 0.57.0 | Medium. No way from the code to it. | Fixed on 23 December 2026 | 0.65.0 has the correction |

## What this does not cover

- **The programs of others.** The forge, PostgreSQL, Keycloak, the registry, Argo CD, Kubernetes and the monitoring are used as their projects publish them, with the fixed versions in `versions.lock`. Nobody has scanned them here.
- **Holes that nobody has published yet.** A scan is as old as its day. Whoever runs the platform repeats it, and builds the programs again after an update.
- **Who has built a program.** Neither the programs nor the lists are signed.
