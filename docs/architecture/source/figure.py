"""Sanad System Architecture. Every label and position of the figure is in this file."""
from drawing import HERE, Figure, line, wrap

INK, BODY, MUTED = "#182230", "#3C475A", "#626F84"
WHITE = "#FFFFFF"
SANAD, SANAD_TINT, SANAD_ZONE, SANAD_EDGE, SANAD_LINE = "#7A1A3A", "#F7EAEF", "#FCF8F9", "#C58A9F", "#B4637F"
GREY_EDGE, GREY_TINT, GREY_ICON = "#BFC7D3", "#EDF0F4", "#475569"
KUBE_ZONE, KUBE_EDGE, KUBE_LABEL = "#F3F6FA", "#A9B8CA", "#3A556F"
READ = "#5B7690"                 # arrows that read or report back
W, H = 780, 565
D = 18                            # how much lower everything stands below the services, since the backups have a card

f = Figure("sanad-architecture", W, H, "Sanad System Architecture",
           "A developer asks for a change through the command line or the portal. The API stores the request in the PostgreSQL "
           "journal. The Git worker proposes it in the tenant's Forgejo repository, a maintainer approves it, and the merge "
           "service merges and records it. Argo CD syncs the merged change into Kubernetes, where admission rules check it and "
           "the application controller runs it. The status observer proves which release every Pod runs.")


def label(id, x, y, text, color, align="left"):
    f.text(id, x, y, line(text, 6.2, color, 600, 8, tracking=0.055, upper=True), align)


def card(id, x, y, w, h, title, body="", icon=None, own=False, solid=False, sub=None, size=6.3, badge=15, room=None):
    """A part of the platform. own = built for Sanad, solid = the one part that may change main."""
    f.box(id, x, y, w, h, SANAD if solid else WHITE, None if solid else SANAD_LINE if own else GREY_EDGE, 0.9 if own else 0.7, 4.5, layer=2)
    left, top = x + 7.5, y + 7
    if icon:
        fill = ("#94405C" if solid else SANAD) if own else GREY_TINT
        f.icon(f"{id}-icon", left, top, icon, badge * 0.62, WHITE if own else GREY_ICON, fill, badge, sw=2)
        left += badge + 5.5
    ink, text = (WHITE, "#F8E9EE") if solid else (INK, BODY)
    lines = [line(title, 7.6, ink, 600, 9.4)]
    if sub:
        lines += [line(sub, 6.1, text if solid else MUTED, 400, 7.8)]
    y_title = top + (badge - sum(l.height for l in lines)) / 2 if icon else top
    bottom = f.text(f"{id}-title", left, y_title, lines, room=x + w - left - 4)
    if body:
        f.text(f"{id}-text", x + 7.5, max(bottom, top + (badge if icon else 0)) + 3.4,
               wrap(body, (room or w - 15), size, color=text, height=8.1, strong=WHITE if solid else INK))


def chips(id, x, y, names, own=False, code=False, gap=3.6, h=11):
    for i, name in enumerate(names):
        text = line(f"`{name}`" if code else name, 6.0, SANAD if own else "#34435A", 500 if not code else 400, h)
        w = round(text.width + 8, 1)
        f.box(f"{id}-{i}", x, y, w, h, SANAD_TINT if own else "#F1F4F8", None, 0, 3, layer=2)
        f.text(f"{id}-{i}-text", x + w / 2, y, text, "center")
        x += w + gap
    return x - gap


def flow(id, number, x, y, text, align="left", detail="", size=6.4):
    """A numbered step of the main path: circle, verb and detail on one line. x is its left or right end."""
    text = line(f"**{text}**" + (f" {detail}" if detail else ""), size, INK, 400, 9)
    left = x if align == "left" else x - text.width - 11.8
    if align == "center":
        left = x - (text.width + 11.8) / 2
    f.step(f"{id}-number", left + 4.6, y + 4.5, number, INK)
    f.text(f"{id}-label", left + 11.8, y, text)


def main_path(id, *points, **more):
    f.arrow(id, points, INK, 1.15, **more)


def reads(id, *points, **more):
    f.arrow(id, points, READ, 0.95, dash=(3, 2), **more)


def note(id, x, y, text, align="center", color=READ, size=6.1, weight=500):
    f.text(id, x, y, line(text, size, color, weight, 8), align)


# --- header -----------------------------------------------------------------------
f.group = "header"
f.box("logo", 10, 9, 34, 34, SANAD, r=8, layer=2)
f.path("logo-word", (HERE / "sanad_ar.txt").read_text(), 14.2, 9, 25.6, 25.6, fill=WHITE, view=(1661, 1661), layer=3)
f.shapes[-1].y = 26 + 568 / 1661 * 25.6 / 2 - 0.4           # the word sits on its own baseline
f.text("title", 53, 9, line("Sanad System Architecture", 17, INK, 700, 21, tracking=-0.008))
f.text("subtitle", 53.4, 31, line("From a developer’s request to a verified running release, with a record of every step", 8, BODY, 400, 11))
f.box("header-rule", 10, 51.6, 760, 0.6, "#DDE2E9", r=0)

f.box("key-own", 580, 12, 15, 10, SANAD_TINT, SANAD_LINE, 0.9, 2.6, layer=2)
f.text("key-own-text", 600, 12.5, line("Built for Sanad", 6.5, INK, 500, 9))
f.box("key-product", 580, 29, 15, 10, WHITE, GREY_EDGE, 0.8, 2.6, layer=2)
f.text("key-product-text", 600, 29.5, line("Existing product", 6.5, INK, 500, 9))
f.step("key-main-number", 671.5, 17, "1", INK)
f.arrow("key-main", [(678, 17), (700, 17)], INK, 1.15, says="Key: path of a change")
f.text("key-main-text", 705, 12.5, line("Path of a change", 6.5, INK, 500, 9))
f.arrow("key-reads", [(667, 34), (700, 34)], READ, 0.95, dash=(3, 2), says="Key: reads or reports back")
f.text("key-reads-text", 705, 29.5, line("Reads or reports back", 6.5, INK, 500, 9))

# --- people and clients -----------------------------------------------------------
f.group = "people"
label("people-label", 10, 59, "People and clients", MUTED)
for i, (name, does, icon) in enumerate([("Developer", "asks for a change", "user-round"), ("Administrator", "runs the platform", "wrench"),
                                        ("Auditor", "reads the record", "book-open")]):
    y = 72 + i * 22
    f.icon(f"person-{name}", 10, y + 1.5, icon, 9.5, GREY_ICON, "#E6EAF0", 16, round_=True)
    f.text(f"person-{name}-text", 31, y, [line(name, 6.9, INK, 600, 9.6), line(does, 6.1, MUTED, 400, 8)])
main_path("people-to-clients", (89, 104), (107, 104),
          says="Developers, administrators and auditors use the command line or the web portal")

f.box("clients", 108, 71, 302, 66, WHITE, SANAD_LINE, 0.9, 4.5, layer=2)
f.box("clients-divider", 263, 78, 0.6, 52, "#E3D3DA", r=0, layer=2)
f.icon("cli-icon", 115.5, 78, "square-terminal", 9.3, WHITE, SANAD, 15)
f.text("cli-title", 136, 80.8, line("Command line `sanad`", 7.6, INK, 600, 9.4))
chips("cli-a", 115.5, 100, ["app plan", "app update", "app status"], own=True, code=True)
chips("cli-b", 115.5, 115, ["app rollback", "audit list", "admin"], own=True, code=True)
f.icon("portal-icon", 271, 78, "layout-dashboard", 9.3, WHITE, SANAD, 15)
f.text("portal-title", 291.5, 80.8, line("Web portal", 7.6, INK, 600, 9.4))
chips("portal-a", 271, 100, ["Apps and releases", "Requests"], own=True)
chips("portal-b", 271, 115, ["Audit trail", "Administration"], own=True)

main_path("sign-in", (410, 104), (470, 104), tail=True,
          says="Clients sign people in at Keycloak")
flow("sign-in", 1, 440, 92.5, "sign in", "center")
card("keycloak", 471, 71, 100, 66, "Keycloak", "OpenID Connect sign-in. Issues the access tokens that the API checks.", "key-round")

f.icon("maintainer-icon", 681.5, 70, "user-round-check", 10.5, WHITE, INK, 17, round_=True)
f.text("maintainer-title", 690, 88.5, line("Maintainer", 6.9, INK, 600, 9.4), "center")
f.text("maintainer-text", 690, 98, [line("reviews the exact change in Forgejo,", 6.1, MUTED, 400, 7.9),
                                    line("never their own, and never merges", 6.1, MUTED, 400, 7.9)], "center")
main_path("approve", (690, 116), (690, 159),
          says="A maintainer approves the exact commit in Forgejo")
flow("approve", 5, 684, 134, "approve", "right", "this exact commit")

# --- Sanad services ---------------------------------------------------------------
f.group = "services"
f.box("services", 10, 160, 520, 178 + D, SANAD_ZONE, SANAD_EDGE, 0.9, 7)
label("services-label", 20, 166.5, "Sanad services", SANAD)
f.text("services-note", 520, 166.5, line("Go · each process has its own credentials", 6.1, MUTED, 400, 8), "right")

main_path("request", (140, 137), (140, 182),
          says="Clients send the request to the API")
flow("request", 2, 147, 143.5, "request", detail="with access token and unique key")
reads("status-to-client", (124, 182), (124, 137),
          says="The API reports state, reason and next action to the clients")
note("status-label", 118, 144, "state, reason, next action", "right")

card("api", 20, 182, 152, 66, "API", "Checks token and tenant role, then stores the request in one transaction. A retry with the same key returns the same operation.",
     "webhook", own=True)
card("observer", 20, 262 + D, 152, 66, "Status observer", "Compares Git, Argo CD and all Pods every 5 seconds and enforces the deadlines. Evidence older than 30 seconds does not count.",
     "eye", own=True)
card("worker", 370, 182, 150, 43, "Git worker", "", "git-pull-request-arrow", own=True)
f.text("worker-text", 377.5, 206.3, [line(t, 6.3, BODY, 400, 8.1) for t in ("One proposal per request.", "A retry pushes the same commit.")])
card("merge", 370, 231, 150, 79, "Merge service", "", "git-merge", own=True, solid=True)
f.text("merge-text", 377.5, 255.4, wrap("**The only identity that can change** `main`", 135, 6.5, color=WHITE, height=8.8, strong=WHITE)
       + wrap("Checks approval, base and policy at the moment of the merge, one merge at a time. Verifies each new image. "
              "Writes decisions to the ledger first, then to the cluster.", 135, 6.3, color="#F8E9EE", height=8.1))

card("backups", 370, 317, 122, 29, "Backups", "", "archive", own=True, sub="of the journal and the forge")

f.box("journal", 204, 182, 134, 146 + D, WHITE, GREY_EDGE, 0.8, 4.5, layer=2)
f.icon("journal-icon", 211.5, 189, "database", 9.3, GREY_ICON, GREY_TINT, 15)
f.text("journal-title", 232, 186.8, [line("PostgreSQL", 7.6, INK, 600, 9.4), line("the operation journal", 6.1, MUTED, 400, 7.8)])
for i, item in enumerate(["operations and their states", "audit events, append-only", "jobs for the Git worker", "observations with their time",
                          "apps and their lifecycles", "tenants, members and roles", "quotas, and who changed them"]):
    y = 211.5 + i * 11.8
    f.box(f"journal-dot-{i}", 212.5, y + 3, 3, 3, "#9AA8BA", r=0.8, layer=3)
    f.text(f"journal-item-{i}", 220, y, line(item, 6.4, INK, 400, 9))
f.box("journal-rule", 211.5, 299, 119, 0.6, "#DDE2E9", r=0, layer=3)
f.text("journal-note", 211.5, 305.5, wrap("Refuses a step that comes out of order or belongs to another process.", 119, 6.3, color=BODY, height=8.1))

main_path("store", (172, 205), (204, 205),
          says="The API stores the request in PostgreSQL")
flow("store", 3, 188, 193.5, "store", "center")
reads("status-to-api", (204, 233), (172, 233),
          says="The API reads the status from PostgreSQL")
note("status-to-api-label", 188, 223, "status")
main_path("jobs", (338, 205), (370, 205),
          says="PostgreSQL hands a job to the Git worker")
note("jobs-label", 354, 194.6, "job", color=INK)
reads("evidence", (172, 295 + D), (204, 295 + D),
          says="The status observer writes its evidence to PostgreSQL")
note("evidence-label", 188, 284.8 + D, "evidence")
main_path("claim", (338, 288), (370, 288), tail=True,
          says="The merge service claims the operation in PostgreSQL")
note("claim-label", 354, 277.6, "claim", color=INK)
reads("log", (338, 331.5), (370, 331.5),
      says="The backup process takes the finished files of the log of PostgreSQL")
note("log-label", 354, 321.3, "log")

# --- systems of record ------------------------------------------------------------
f.group = "records"
f.box("forgejo", 590, 160, 180, 98, WHITE, GREY_EDGE, 0.8, 4.5, layer=2)
f.icon("forgejo-icon", 597.5, 167, "git-branch", 9.3, GREY_ICON, GREY_TINT, 15)
f.text("forgejo-title", 618, 164.8, [line("Forgejo", 7.6, INK, 600, 9.4), line("a protected repository per tenant, a file per app", 6.1, MUTED, 400, 7.8)])
BRANCH, MAIN = 205, 244
f.path("git-main", "M0 0H164", 598, MAIN, 164, 1, stroke=INK, sw=1.5, view=(164, 1))
f.path("git-branch", f"M0 {MAIN - BRANCH}C10 {MAIN - BRANCH} 8 0 20 0H88C102 0 100 {MAIN - BRANCH} 112 {MAIN - BRANCH}", 618, BRANCH, 112, MAIN - BRANCH,
       stroke=SANAD, sw=1.5, view=(112, MAIN - BRANCH))
for i, (x, y, color) in enumerate([(618, MAIN, INK), (654, BRANCH, SANAD), (690, BRANCH, SANAD), (730, MAIN, INK)]):
    f.box(f"git-commit-{i}", x - 3.4, y - 3.4, 6.8, 6.8, WHITE, color, 1.5, 3.4, layer=4)
f.text("git-topic", 648, BRANCH + 5.5, line("proposal `op-7f3a…`", 6.1, SANAD, 500, 8))
f.text("git-approved", 697, BRANCH - 10.5, line("approved", 6.1, SANAD, 500, 8))
f.text("git-main-label", 634, MAIN + 3.4, line("`main`", 6.3, INK, 500, 8))
f.text("git-merge-label", 730, MAIN + 3.4, line("merge", 6.1, INK, 500, 8), "center")

card("registry", 590, 265, 148, 28, "Registry", "", "container", sub="signed images, pulled by digest")
card("recovery", 590, 300, 148, 47, "Recovery store", "", "archive", own=True, sub="on a second computer")
f.text("recovery-text", 597.5, 325.4, [line(t, 6.2, BODY, 400, 8.2) for t in ("ledger of all merges, mirrors, images,", "backups of the journal and the forge")], room=136)

main_path("propose", (520, 205), (590, 205),
          says="The Git worker proposes the change in Forgejo")
flow("propose", 4, 560, 193.5, "propose", "center")
main_path("merge-arrow", (520, 244), (590, 244),
          says="The merge service merges into main in Forgejo")
flow("merge-arrow", 6, 560, 232.5, "merge", "center")
reads("verify", (520, 279), (590, 279),
          says="The merge service verifies the image signature in the registry")
note("verify-label", 560, 268.8, "signature")
main_path("record", (520, 306), (590, 306),
          says="The merge service records the merge in the recovery store")
flow("record", 7, 560, 294.5, "record", "center")
reads("copies", (492, 331.5), (590, 331.5), may_cross=("list",),
      says="The backup process brings its copies to the recovery store")
note("copies-label", 560, 321.3, "copies")

# --- Kubernetes -------------------------------------------------------------------
f.group = "cluster"
f.box("cluster", 10, 361 + D, 760, 95, KUBE_ZONE, KUBE_EDGE, 0.9, 7)
label("cluster-label", 20, 367 + D, "Kubernetes cluster", KUBE_LABEL)
card("argocd", 654, 380 + D, 106, 67, "Argo CD", "Syncs each tenant with that tenant’s own account. Retries without limit.", "refresh-cw")
card("admission", 484, 380 + D, 142, 67, "Admission rules", "", "shield-check", own=True)
f.text("admission-text", 491.5, 405.2 + D, line("Refuses what these lists do not allow:", 6.3, BODY, 400, 8.1), room=130)
for i, (name, values) in enumerate([("app-lifecycles", "active, retired, archived"), ("image-decisions", "approved, revoked")]):
    right = chips(f"admission-{name}", 491.5, 416.5 + D + i * 13.6, [name], own=True, code=True)
    f.text(f"admission-{name}-values", right + 4.5, 417.5 + D + i * 13.6, line(values, 6.1, BODY, 400, 9), room=622 - right)
card("controller", 320, 380 + D, 136, 67, "Application controller",
     "Turns each `Application` into running resources, with the release ID on every Pod. Two replicas, one leader.", "boxes", own=True)

f.box("tenant", 104, 380 + D, 188, 67, WHITE, KUBE_EDGE, 0.8, 4.5, layer=2)
f.text("tenant-title", 111, 384 + D, line("Tenant `team-alpha`, app `payments-demo`", 6.7, INK, 600, 9))
for i in range(3):
    x = 111 + i * 59
    f.box(f"pod-{i}", x, 396.2 + D, 56, 22, KUBE_ZONE, KUBE_EDGE, 0.7, 3.5, layer=2)
    f.icon(f"pod-{i}-icon", x + 4, 402.4 + D, "box", 9.6, KUBE_LABEL)
    f.text(f"pod-{i}-text", x + 17, 399 + D, [line("Pod", 6.2, INK, 600, 8), line("`rel-7f3a…`", 6.1, SANAD, 500, 8)])
f.text("tenant-text", 111, 423 + D, [line("Deployment, Service, autoscaler, disruption budget", 6.2, BODY, 400, 8.4),
                                 line("Own quota, network rules and restricted Pods", 6.2, BODY, 400, 8.4)], room=178)
f.box("neighbour", 20, 380 + D, 76, 67, None, KUBE_EDGE, 0.8, 4.5, dash=(3, 2), layer=2)
f.text("neighbour-text", 58, 400.2 + D, [line("Another tenant", 6.7, KUBE_LABEL, 600, 9.4)] + [line(t, 6.2, BODY, 400, 8.4) for t in
                                     ("no access and no", "traffic between them")], "center")

main_path("sync", (752, 258), (752, 380 + D),
          says="Argo CD reads main from Forgejo and syncs it")
flow("sync", 8, 746, 345 + D, "sync", "right", "from `main`, read every 10 s")
main_path("to-admission", (654, 415 + D), (626, 415 + D),
          says="Argo CD's sync passes the admission rules")
main_path("to-controller", (484, 415 + D), (456, 415 + D),
          says="The application controller receives the admitted application")
main_path("run", (320, 415 + D), (292, 415 + D),
          says="The application controller runs the application in the tenant's namespace")
flow("run", 9, 306, 403.5 + D, "run", "center")
main_path("list", (506, 310), (506, 380 + D),
          says="The merge service lists the decision for the admission rules")
flow("list", 7, 500, 345 + D, "then list", "right", "it for admission")
reads("prove", (60, 361 + D), (60, 328 + D),
          says="The status observer reads Argo CD, the application and every Pod")
flow("prove", 10, 66, 345 + D, "prove", detail="that every Pod runs the approved release")

# --- monitoring -------------------------------------------------------------------
f.group = "monitoring"
f.box("monitoring", 10, 465 + D, 760, 15.5, WHITE, GREY_EDGE, 0.7, 4, layer=2)
f.icon("monitoring-icon", 17, 468.4 + D, "activity", 8.6, GREY_ICON)
f.text("monitoring-text", 31, 468.2 + D, line("**Monitoring**   Prometheus, Alertmanager and Grafana: two dashboards, and 26 alerts that each say who has to do what. `make trace` shows everything that happened to one operation.",
                                        6.3, BODY, 400, 9, strong=INK))

# --- the chain --------------------------------------------------------------------
f.group = "chain"
label("chain-label", 10, 490.5 + D, "The sanad of one running version", SANAD)
f.text("chain-note", 770, 490.5 + D, line("The portal shows it like this on the page of every app. Each ring is a record, and any Pod leads back to the person who asked for it. "
                                          "Example IDs.", 6.1, MUTED, 400, 8), "right")
RINGS = [([2], "Requested", "`7f3a…`", "who asked, and for what"),
         ([4, 5], "Approved", "`op-7f3a…`", "by another person"),
         ([6], "Merged", "`b7d2…`", "the only way into `main`"),
         ([7, 8], "Rolled out", "`rel-7f3a…`", "its ID is on every Pod"),
         ([10], "Running", "`rel-7f3a…`", "proven Pod by Pod")]
OVERLAP, TOP, HIGH = 14, 501.5 + D, 37
WIDE = (760 + 4 * OVERLAP) / 5
for i, (middle, (steps, name, code, text)) in enumerate(zip(f.rings("ring", 10, TOP, WIDE, HIGH, 5, OVERLAP, SANAD, 2.4, 1.3, proof=SANAD), RINGS)):
    last = i == 4
    texts = [line(f"**{name}** {code}", 7, "#F8E9EE" if last else SANAD, 400, 9.8, strong=WHITE if last else INK),
             line(text, 6.1, "#F8E9EE" if last else BODY, 400, 8.4)]
    wide, numbers = max(l.width for l in texts), 10.6 * len(steps)
    left = middle - (wide + numbers + 2.5) / 2
    for k, number in enumerate(steps):
        f.step(f"ring-{i}-number-{k}", left + 4.6 + 10.6 * k, TOP + HIGH / 2, number, "#94405C" if last else INK)
    f.text(f"ring-{i}-text", left + numbers + 2.5 + wide / 2, TOP + 9.6, texts, "center")
