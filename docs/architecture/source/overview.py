"""The architecture on one screen, for the README. Under each ring of the chain stand the parts that close it.

Every label and position is in this file. The colors are the ones of the portal, in light and in dark.
figure.py has the detailed figure."""
from drawing import Figure, line, wrap

LIGHT = dict(paper="#FFFFFF", card="#FFFFFF", ink="#182230", body="#4A566B", edge="#B9C2CF", back="#EDF0F4", icon="#475569",
             own="#B4637F", mark="#7A1A3A", ring="#7A1A3A", proof="#7A1A3A", on_proof="#F8E3EA", zone="#F1F5FA", zone_edge="#A9B8CA", zone_text="#3A556F",
             read="#5B7690", branch="#7A1A3A")
DARK = dict(paper="#0D1117", card="#161D27", ink="#E9EDF3", body="#AEB9C8", edge="#414D5E", back="#28313E", icon="#C6CFDB",
            own="#A8607A", mark="#8B2146", ring="#CC7793", proof="#7A1A3A", on_proof="#F5DEE6", zone="#121B27", zone_edge="#3B5068", zone_text="#9DB4CC",
            read="#8FAECB", branch="#CC7793")

W, H = 1280, 766
SIDE, OVERLAP, RING = 18, 27, 108
WIDE = (W - 2 * SIDE + 4 * OVERLAP) / 5          # of a ring
STEP, CARD = WIDE - OVERLAP, 211                 # from one column to the next, and the width of a card
TITLE, TEXT, SMALL = 20, 16.6, 15.6              # GitHub shows the figure at about two thirds of its size


def build(name, c):
    f = Figure(f"sanad-overview-{name}", W, H, "How Sanad works",
               "Five rings: requested by a developer, approved by a maintainer, merged by one service, rolled out by Argo CD, running in every Pod. "
               "Under each ring stand the parts that close it. A developer asks in the portal or with the command line, and the API stores the request in the "
               "PostgreSQL journal. The Git worker proposes it in Forgejo, where a maintainer approves the exact commit. The merge service, the only one that "
               "can change main, merges it. Argo CD brings it into the Kubernetes cluster, where admission rules refuse what nobody has approved, and the "
               "application controller runs the Pods. The status observer looks at every Pod and reports to the journal.", paper=c["paper"], pixels=True)

    def text(id, x, y, words, size=TEXT, color="body", weight=400, height=None, align="left", room=None, strong="ink"):
        return f.text(id, x, y, line(words, size, c[color], weight, height or size * 1.32, strong=c[strong]), align, room)

    def card(id, x, y, w, h, title, body, icon, own=False, solid=False):
        f.box(id, x, y, w, h, c["proof"] if solid else c["card"], None if solid else c["own"] if own else c["edge"], 1.8 if own else 1.4, 11, layer=2)
        mark, fill = ("#FFFFFF", "#94405C" if solid else c["mark"]) if own else (c["icon"], c["back"])
        f.icon(f"{id}-icon", x + 14, y + 13, icon, 17, mark, fill, 28, sw=2)
        ink, soft = ("#FFFFFF", c["on_proof"]) if solid else (c["ink"], c["body"])
        f.text(f"{id}-title", x + 51, y + 14, line(title, TITLE, ink, 600, 26), room=w - 58)
        lines = wrap(body, w - 27, TEXT, even=0.3, color=soft, height=21.4, strong="#FFFFFF" if solid else c["ink"])
        f.text(f"{id}-text", x + 14, y + 49, lines, room=w - 26)
        if y + 49 + 21.4 * len(lines) > y + h - 8:
            f.problems.append(f"{id}: {len(lines)} lines of text are too many")

    def change(id, *points, **more):
        f.arrow(id, points, c["ink"], 2.1, bend=9, big=1.55, **more)

    def seen(id, *points, **more):
        f.arrow(id, points, c["read"], 1.9, dash=(6, 4.5), bend=9, big=1.6, **more)

    def verb(id, x, y, word, color="ink", align="left"):
        text(id, x, y - 10.3, word, SMALL, color, 600 if color == "ink" else 500, align=align)

    # --- the chain --------------------------------------------------------------------
    f.group, top = "chain", 16
    middle = f.rings("ring", SIDE, top, WIDE, RING, 5, OVERLAP, c["ring"], 5.5, 3, proof=c["proof"])
    for i, (step, who, record) in enumerate([("Requested", "by a developer", "request ID"), ("Approved", "by a maintainer", "reviewed commit"),
                                             ("Merged", "by one service", "ledger entry"), ("Rolled out", "by Argo CD", "release ID"),
                                             ("Running", "every Pod proven", "fresh evidence")]):
        last = i == 4
        f.text(f"ring-{i}-text", middle[i], top + 19, [line(step, TEXT, c["on_proof"] if last else c["body"], 400, 21),
                                                       line(who, 21, "#FFFFFF" if last else c["ink"], 600, 28),
                                                       line(record, SMALL, c["on_proof"] if last else c["body"], 400, 21)], "center")

    left = [m - CARD / 2 for m in middle]
    right = [m + CARD / 2 for m in middle]
    ONE, TALL = 173, 122                          # the first row of cards
    TWO, HIGH = ONE + TALL + 34, 144              # the second one
    THREE, LOW = TWO + HIGH + 34, 100             # the journal
    FOUR = THREE + LOW + 24

    # --- the cluster ------------------------------------------------------------------
    f.group = "cluster"
    f.box("cluster", left[3] - 13, ONE - 32, right[4] - left[3] + 26, TWO + HIGH - ONE + 45, c["zone"], c["zone_edge"], 1.5, 15)
    f.text("cluster-label", left[3] + 1, ONE - 25, line("Kubernetes cluster", SMALL, c["zone_text"], 600, 20))
    card("admission", left[3], ONE, CARD, TALL, "Admission rules", "Refuse an app or an image that nobody has approved.", "shield-check", own=True)
    card("argocd", left[3], TWO, CARD, HIGH, "Argo CD", "Reads `main` every 10 seconds, with a separate account for each team.", "refresh-cw")
    card("controller", left[4], ONE, CARD, TALL, "App controller", "Runs the app, and puts the release ID on every Pod.", "boxes", own=True)
    f.box("app", left[4], TWO, CARD, HIGH, c["card"], c["zone_edge"], 1.4, 11, layer=2)
    text("app-title", left[4] + 14, TWO + 12, "The app `hello`", 17, "ink", 600, 24, room=CARD - 22)
    for i in range(3):
        x = left[4] + 14 + i * 62
        f.box(f"pod-{i}", x, TWO + 45, 57, 47, c["zone"], c["zone_edge"], 1.3, 8, layer=2)
        f.icon(f"pod-{i}-icon", x + 19.5, TWO + 49, "box", 18, c["zone_text"], sw=1.8)
        text(f"pod-{i}-text", x + 28.5, TWO + 68.5, "Pod", SMALL, "ink", 600, align="center")
    text("app-text", left[4] + 14, TWO + 105, "release `rel-7f3a…`", TEXT, "branch", 400, room=CARD - 22, strong="branch")

    # --- Sanad and its forge ----------------------------------------------------------
    f.group = "services"
    card("clients", left[0], ONE, CARD, TALL, "Portal and CLI", "In the browser, or `sanad` on the command line.", "layout-dashboard", own=True)
    card("api", left[0], TWO, CARD, HIGH, "API", "Checks who asks, the quota and the rules. A repeated request counts once.", "webhook", own=True)
    card("worker", left[1], ONE, CARD, TALL, "Git worker", "Turns the request into one commit to review.", "git-pull-request-arrow", own=True)
    card("merge", left[2], ONE, CARD, TALL, "Merge service", "Nobody else can change `main`. It checks the approval and the image.", "git-merge", own=True, solid=True)

    x0, x1, main, branch = left[1], right[2], TWO + 113, TWO + 76
    f.box("forgejo", x0, TWO, x1 - x0, HIGH, c["card"], c["edge"], 1.4, 11, layer=2)
    f.icon("forgejo-icon", x0 + 14, TWO + 13, "git-branch", 17, c["icon"], c["back"], 28, sw=2)
    f.text("forgejo-title", x0 + 51, TWO + 14, line("Forgejo", TITLE, c["ink"], 600, 26))
    text("forgejo-text", x0 + 134, TWO + 17.5, "one protected repository for each team", TEXT, height=22)
    rise = main - branch
    f.path("git-main", f"M0 0H{x1 - x0 - 34:g}", x0 + 17, main, x1 - x0 - 34, 1, stroke=c["ink"], sw=2.6, view=(x1 - x0 - 34, 1))
    start, end = x0 + 76, middle[2]
    f.path("git-branch", f"M0 {rise}C18 {rise} 14 0 36 0H{end - start - 36:g}C{end - start - 14:g} 0 {end - start - 18:g} {rise} {end - start:g} {rise}", start, branch,
           end - start, rise, stroke=c["branch"], sw=2.6, view=(end - start, rise))
    for i, (x, y, color) in enumerate([(start, main, "ink"), (middle[1], branch, "branch"), (end, main, "ink")]):
        f.box(f"git-commit-{i}", x - 6, y - 6, 12, 12, c["card"], c[color], 2.6, 6, layer=4)
    f.icon("git-person", middle[1] + 87, branch - 13, "user-round-check", 15, "#FFFFFF" if name == "light" else c["paper"], c["ink"], 26, round_=True, layer=4, sw=2.2)
    text("git-approved", middle[1] + 100, branch + 12.5, "**approved** by another person", SMALL, align="center")
    text("git-main-label", x0 + 18, main + 5, "`main`", SMALL, "ink", 500)
    text("git-merge-label", end + 12, main + 5, "merge", SMALL, "ink", 500)

    f.group = "journal"
    f.box("journal", left[0], THREE, right[3] - left[0], LOW, c["card"], c["edge"], 1.4, 11, layer=2)
    f.icon("journal-icon", left[0] + 14, THREE + 13, "database", 17, c["icon"], c["back"], 28, sw=2)
    f.text("journal-title", left[0] + 51, THREE + 14, line("PostgreSQL, the journal", TITLE, c["ink"], 600, 26))
    f.text("journal-text", left[0] + 14, THREE + 49, wrap("Every step of every request, with its person, its time and its reason. Each service can write only its own steps, "
                                                       "the database refuses one that comes out of order, and no service can change an old one.", right[3] - left[0] - 28, TEXT, color=c["body"], height=21.4))
    card("observer", left[4], THREE, CARD, LOW, "Status observer", "Looks at every Pod, every 5 seconds.", "eye", own=True)

    # --- around it --------------------------------------------------------------------
    f.group, space = "around", 18
    wide = (right[4] - left[0] - 3 * space) / 4
    for i, (id, title, body, icon, own) in enumerate([
            ("keycloak", "Keycloak", "Signs people in, for the portal and the command line.", "key-round", False),
            ("registry", "Registry", "Only images with a trusted signature, each by its digest.", "container", False),
            ("recovery", "Recovery store", "On a second computer: the ledger and the backups.", "archive", True),
            ("monitoring", "Monitoring", "Prometheus, Alertmanager and Grafana, with 26 alerts.", "activity", False)]):
        card(id, left[0] + i * (wide + space), FOUR, wide, LOW, title, body, icon, own)

    # --- who hands what to whom -------------------------------------------------------
    f.group = "arrows"
    a, gutter = middle[0], (right[0] + left[1]) / 2
    change("request", (a, ONE + TALL), (a, TWO), says="The portal and the command line send the request to the API")
    verb("request-verb", a + 11, (ONE + TALL + TWO) / 2, "request")
    change("store", (a - 34, TWO + HIGH), (a - 34, THREE), says="The API stores the request in the journal")
    verb("store-verb", a - 45, (TWO + HIGH + THREE) / 2, "store", align="right")
    seen("status", (a + 34, THREE), (a + 34, TWO + HIGH), says="The API reads the status from the journal")
    verb("status-verb", a + 45, (TWO + HIGH + THREE) / 2, "status", "read")
    change("job", (gutter, THREE), (gutter, ONE + TALL / 2), (left[1], ONE + TALL / 2), says="The Git worker takes its job from the journal")
    verb("job-verb", gutter + 11, (TWO + HIGH + THREE) / 2, "job")
    change("propose", (middle[1], ONE + TALL), (middle[1], TWO), says="The Git worker proposes the change in Forgejo")
    verb("propose-verb", middle[1] + 11, (ONE + TALL + TWO) / 2, "propose")
    change("merge-arrow", (middle[2], ONE + TALL), (middle[2], TWO), says="The merge service merges the approved commit into main")
    verb("merge-verb", middle[2] + 11, (ONE + TALL + TWO) / 2, "merge")
    change("read-main", (right[2], main), (left[3], main), says="Argo CD reads main")
    change("sync", (middle[3], TWO), (middle[3], ONE + TALL), says="What Argo CD brings has to pass the admission rules")
    verb("sync-verb", middle[3] + 11, (ONE + TALL + TWO) / 2, "sync")
    change("admit", (right[3], ONE + TALL / 2), (left[4], ONE + TALL / 2), says="The application controller gets what was admitted")
    change("run", (middle[4], ONE + TALL), (middle[4], TWO), says="The application controller runs the Pods")
    verb("run-verb", middle[4] + 11, (ONE + TALL + TWO) / 2, "run")
    seen("look", (middle[4], TWO + HIGH), (middle[4], THREE), says="The status observer looks at every Pod")
    seen("evidence", (left[4], THREE + LOW / 2), (right[3], THREE + LOW / 2), says="The status observer reports to the journal")

    # --- key --------------------------------------------------------------------------
    f.group, y = "key", FOUR + LOW + 13
    f.box("key-own", left[0], y + 2, 22, 14, c["card"], c["own"], 1.8, 4, layer=2)
    text("key-own-text", left[0] + 30, y - 1.2, "Built for Sanad", SMALL)
    f.box("key-other", left[0] + 172, y + 2, 22, 14, c["card"], c["edge"], 1.4, 4, layer=2)
    text("key-other-text", left[0] + 202, y - 1.2, "Existing product", SMALL)
    f.arrow("key-change", [(left[0] + 350, y + 9), (left[0] + 386, y + 9)], c["ink"], 2.1, big=1.55, says="Key: the way of a change")
    text("key-change-text", left[0] + 395, y - 1.2, "The way of a change", SMALL)
    f.arrow("key-seen", [(left[0] + 570, y + 9), (left[0] + 606, y + 9)], c["read"], 1.9, dash=(6, 4.5), big=1.6, says="Key: what is seen and reported back")
    text("key-seen-text", left[0] + 615, y - 1.2, "What is seen and reported back", SMALL)
    return f


light, dark = build("light", LIGHT), build("dark", DARK)
