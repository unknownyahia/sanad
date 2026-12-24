package portal

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"sanad.internal/internal/answers"
)

// ready is a request that went all the way: dana has asked, mona has approved, and every Pod came up.
var ready = operationIn("Ready", true, `,"releaseId":"`+release+`","reviewedBy":"mona","reviewUrl":"http://127.0.0.1:3000/alpha/apps/pulls/7","mergeCommit":"b7d2c4c40123456789abcdef0123456789abcdef","events":[
	{"toState":"Accepted","actor":"dana","occurredAt":"2026-12-23T01:00:00Z"},{"toState":"AwaitingApproval","actor":"git-worker","occurredAt":"2026-12-23T01:00:02Z"},
	{"toState":"Merging","actor":"merge-service","occurredAt":"2026-12-23T01:04:05Z"},{"toState":"Approved","actor":"merge-service","occurredAt":"2026-12-23T01:04:07Z"},
	{"toState":"Syncing","actor":"status-observer","occurredAt":"2026-12-23T01:04:09Z"},{"toState":"Progressing","actor":"status-observer","occurredAt":"2026-12-23T01:04:11Z"},
	{"toState":"Progressing","actor":"status-observer","occurredAt":"2026-12-23T01:04:15Z"},{"toState":"Ready","actor":"status-observer","occurredAt":"2026-12-24T02:00:00Z"}]`)

var (
	chains = regexp.MustCompile(`(?s)<ol class="chain ([a-z]*)">(.*?)</ol>`)
	rings  = regexp.MustCompile(`(?s)<li class="([a-z]+)"[^>]*>(.*?)</li>`)
	links  = regexp.MustCompile(`href="([^"]*)"`)
)

// chain reads the only chain of a page: its tone, and of each ring the state, the text and the address behind it.
func (b *browser) chain() (tone string, out [][3]string) {
	b.Helper()
	found := chains.FindAllStringSubmatch(b.page, -1)
	if len(found) != 1 {
		b.Fatalf("%s has %d chains\n%s", b.at, len(found), main(b.page))
	}
	for _, one := range rings.FindAllStringSubmatch(found[0][2], -1) {
		to := ""
		if link := links.FindStringSubmatch(one[2]); link != nil {
			to = link[1]
		}
		out = append(out, [3]string{one[1], strings.Join(strings.Fields(tags.ReplaceAllString(one[2], " ")), " "), to})
	}
	return found[0][1], out
}

func TestTheChainOfAnAppNamesEverybodyWhoHasPassedItOn(t *testing.T) {
	a := platform(t, "developer")
	a.set("GET /v1/operations/"+id, ok(ready)...)
	b := open(t, a)
	b.get("/tenants/alpha/apps/web")
	b.has("All 2 Pods run the release that mona approved.", "The sanad of this version", "23 December 2026, times in UTC")
	front, back := id[:len(id)-8], id[len(id)-8:]
	want := [][3]string{
		{"done", "Requested dana 01:00:00 Request " + front + " " + back + " (done)", "/operations/" + id},
		{"done", "Approved mona 01:04:05 Proposal 7 (done)", "http://127.0.0.1:3000/alpha/apps/pulls/7"},
		{"done", "Merged into main 01:04:07 Commit b7d2c4c4 (done)", "http://127.0.0.1:3000/alpha/apps/commit/b7d2c4c40123456789abcdef0123456789abcdef"},
		{"done", "Rolled out to the cluster 01:04:11 Release rel-" + front + " " + back + " (done)", "/tenants/alpha/apps/web/history"},
		{"done", "Running 2 of 2 Pods verified 24 Dec, 02:00:00 (done)", ""},
	}
	if tone, got := b.chain(); tone != "good" || !slices.Equal(got, want) {
		t.Errorf("the %s chain is\n%q\ninstead of\n%q", tone, got, want)
	}
	// The page of the request has the same one. Only there, it ends with what was proven at that time.
	b.get("/operations/" + id)
	want[0][2], want[3][2], want[4][1] = "", "", "Ready every Pod 24 Dec, 02:00:00 (done)"
	if tone, got := b.chain(); tone != "good" || !slices.Equal(got, want) {
		t.Errorf("the %s chain is\n%q\ninstead of\n%q", tone, got, want)
	}
	// Whoever cannot see the forge's address of a commit in it still gets its number.
	a.set("GET /v1/operations/"+id, ok(strings.Replace(ready, "/pulls/7", "/7?x=1", 1))...)
	b.get("/tenants/alpha/apps/web")
	if _, got := b.chain(); got[2][1] != "Merged into main 01:04:07 Commit b7d2c4c4 (done)" || got[2][2] != "" {
		t.Errorf("the merge is %q", got[2])
	}
}

// The full ring and the sentence above it say that somebody has looked, and that all of it is there.
func TestNothingLooksProvenThatIsNot(t *testing.T) {
	a := platform(t, "developer")
	a.set("GET /v1/operations/"+id, ok(ready)...)
	b := open(t, a)
	const all = `,"replicas":{"desired":2,"available":2}`
	served := appIn("Ready", all)
	for name, c := range map[string]struct {
		app, tone, last, small string
		says                   []string
	}{
		"nobody has looked lately": {appIn("Unknown", `,"reason":"observation_stale","lastKnown":"Ready"`+all), "unknown", "Running nobody knows Reason observation_stale (here it is now)", "nothing is proven", []string{"There is no current evidence of the app"}},
		"new Pods are starting":    {appIn("Progressing", `,"replicas":{"desired":2,"available":1}`), "busy", "Running 1 of 2 Pods (here it is now)", "at the rollout", nil},
		"new Pods do not come up":  {appIn("Blocked", `,"reason":"not_healthy"`+all), "bad", "Running 2 of 2 Pods Reason not_healthy (here it is now)", "at the rollout", []string{"The new Pods do not become ready."}},
		"a Pod is lost":            {appIn("Degraded", `,"replicas":{"desired":2,"available":1}`), "bad", "Running 1 of 2 Pods (here it is now)", "broken at its Pods", nil},
		"another release serves":   {strings.Replace(served, `"servingRelease":"`+release, `"servingRelease":"`+older, 1), "busy", "Running 2 of 2 Pods (here it is now)", "", []string{"The sanad of the wanted version", "This is not the wanted one."}},
	} {
		a.set("GET "+apps+"/web", ok(c.app)...)
		a.set("GET "+apps, ok(`{"items":[`+c.app+`]}`)...)
		b.get("/tenants/alpha/apps/web")
		b.has(c.says...)
		b.hasNot("Pods run the", "verified 24 Dec")
		tone, got := b.chain()
		if tone != c.tone || len(got) != 5 || got[4] != [3]string{"now", c.last, ""} || got[3][0] != "done" {
			t.Errorf("%s: the %s chain is %q", name, tone, got)
		}
		b.get("/tenants/alpha")
		if c.small != "" && (strings.Contains(b.page, `class="proven"`) || !strings.Contains(b.page, `aria-label="`+c.small+`"`)) {
			t.Errorf("%s: the list does not show %s\n%s", name, c.small, main(b.page))
		}
	}
	// While the release is on its way, or if it has not arrived, the last ring stays open.
	for state, c := range map[string]struct {
		final     bool
		app, tone string
		ring      [3]string
	}{
		"Progressing": {false, appIn("Progressing", `,"replicas":{"desired":2,"available":1}`), "busy", [3]string{"now", "Rollout Pod by Pod since 24 Dec, 02:00:00 (here it is now)", ""}},
		"Blocked":     {false, appIn("Blocked", `,"reason":"not_healthy"`+all), "bad", [3]string{"now", "Rollout has stopped since 24 Dec, 02:00:00 (here it is now)", ""}},
		"Degraded":    {true, appIn("Degraded", `,"reason":"not_healthy"`+all), "bad", [3]string{"ended", "Rollout is not complete 24 Dec, 02:00:00 (here it has ended)", ""}},
	} {
		a.set("GET /v1/operations/"+id, ok(strings.Replace(strings.ReplaceAll(ready, `"Ready"`, `"`+state+`"`), `"final":true`, fmt.Sprintf(`"final":%t`, c.final), 1))...)
		a.set("GET "+apps+"/web", ok(c.app)...)
		b.get("/tenants/alpha/apps/web")
		b.hasNot("Pods run the", "verified 24 Dec")
		if tone, got := b.chain(); tone != c.tone || len(got) != 5 || got[3] != c.ring || got[4] != [3]string{"later", "Ready when every Pod is checked (not yet)", ""} {
			t.Errorf("%s: the %s chain is %q", state, tone, got)
		}
	}
	// It can also come up after somebody has stopped waiting for it. The journal never says that, but the cluster does.
	a.set("GET /v1/operations/"+id, ok(strings.ReplaceAll(ready, `"Ready"`, `"Degraded"`))...)
	a.set("GET "+apps+"/web", ok(served)...)
	b.get("/tenants/alpha/apps/web")
	if tone, got := b.chain(); tone != "good" || got[3][0] != "done" || got[4] != [3]string{"done", "Running 2 of 2 Pods later than expected (done)", ""} {
		t.Errorf("the %s chain of a late release is %q", tone, got)
	}
	// And this is how it looks if it is.
	a.set("GET "+apps, ok(`{"items":[`+served+`]}`)...)
	b.get("/tenants/alpha")
	b.has(`role="img" aria-label="proven"`, `class="proven"`)
}

func TestTheSentenceAboutThePodsSaysOnlyWhatIsTrue(t *testing.T) {
	for _, c := range []struct {
		desired, available int
		status, serving    string
		reviewer, want     string
	}{
		{3, 3, "Ready", release, "mona", "All 3 Pods run the release that mona approved."},
		{3, 3, "Ready", release, "", "All 3 Pods run the approved release."},
		{1, 1, "Ready", release, "mona", "Its only Pod runs the release that mona approved."},
		{3, 2, "Ready", release, "mona", "2 of 3 Pods run the release that mona approved."},
		{0, 0, "Ready", release, "mona", ""},
		{3, 3, "Ready", older, "mona", ""},
		{3, 3, "Unknown", release, "mona", ""},
		{3, 3, "Degraded", release, "mona", ""},
	} {
		app := answers.Application{Lifecycle: "active", Desired: release, Serving: c.serving}
		app.Health.Status = c.status
		app.Health.Replicas = &struct {
			Desired   int `json:"desired"`
			Available int `json:"available"`
		}{c.desired, c.available}
		if got := verdict(app, c.reviewer); got != c.want {
			t.Errorf("%+v gets %q", c, got)
		}
	}
	if got := verdict(answers.Application{Desired: release, Serving: release, Health: answers.Health{Status: "Ready"}}, "mona"); got != "" {
		t.Errorf("nobody has counted the Pods, and the page says %q", got)
	}
}

// How a request goes on or has ended, for every kind of it.
func TestTheChainOfARequestSaysHowItIs(t *testing.T) {
	at := func(states ...string) string {
		out := ""
		for i, state := range states {
			out += fmt.Sprintf(`,{"toState":%q,"actor":"x","occurredAt":"2026-12-23T01:00:%02dZ"}`, state, i)
		}
		return `,"events":[` + strings.TrimPrefix(out, ",") + `]`
	}
	const review = `,"reviewUrl":"http://127.0.0.1:3000/alpha/apps/pulls/7"`
	a := platform(t, "developer")
	b := open(t, a)
	for name, c := range map[string]struct {
		kind, state string
		final       bool
		more        string
		tone        string
		at          int
		ring, last  string
	}{
		"it waits for a person":            {"update", "AwaitingApproval", false, review + at("Accepted", "AwaitingApproval"), "wait", 1, "Review waits for a person since 01:00:01 Proposal 7 (here it is now)", "Ready when every Pod is checked (not yet)"},
		"it waits for something else":      {"update", "AwaitingApproval", false, review + `,"reason":"image_unverified"` + at("Accepted", "AwaitingApproval"), "wait", 1, "Review waits since 01:00:01 Proposal 7 (here it is now)", "Ready when every Pod is checked (not yet)"},
		"nobody has noted when":            {"update", "Accepted", false, "", "busy", 0, "Proposal is being prepared since 01:00:05 (here it is now)", "Ready when every Pod is checked (not yet)"},
		"its Pods do not come up":          {"update", "Blocked", false, `,"reason":"not_healthy"` + at("Accepted", "Syncing", "Progressing", "Blocked"), "bad", 3, "Rollout has stopped since 01:00:03 Reason not_healthy (here it is now)", "Ready when every Pod is checked (not yet)"},
		"a maintainer has refused it":      {"update", "Rejected", true, at("Accepted", "AwaitingApproval", "Rejected"), "bad", 1, "Review was refused 01:00:02 (here it has ended)", "Ready when every Pod is checked (not yet)"},
		"its requester has withdrawn it":   {"update", "Cancelled", true, at("Accepted", "Cancelled"), "over", 0, "Proposal was withdrawn 01:00:01 (here it has ended)", "Ready when every Pod is checked (not yet)"},
		"an app goes away":                 {"decommission", "Merging", false, at("Accepted", "AwaitingApproval", "Merging"), "busy", 2, "Merge is running since 01:00:02 (here it is now)", "Removed when nothing is left (not yet)"},
		"an app has gone away":             {"decommission", "Deleted", true, at("Accepted", "Merging", "Approved", "Progressing", "Deleted"), "over", 4, "Removed from the cluster 01:00:04 (done)", "Removed from the cluster 01:00:04 (done)"},
		"a name becomes free":              {"archive", "Accepted", false, at("Accepted"), "busy", 0, "Proposal is being prepared since 01:00:00 (here it is now)", "Archived then its name is free (not yet)"},
		"a name has become free":           {"archive", "Archived", true, at("Accepted", "Merging", "Approved", "Archived"), "over", 4, "Archived its name is free 01:00:03 (done)", "Archived its name is free 01:00:03 (done)"},
		"nobody has noted who approved it": {"update", "Ready", true, at("Accepted", "Ready"), "good", 1, "Approved a maintainer (done)", "Ready every Pod 01:00:01 (done)"},
	} {
		a.set("GET /v1/operations/"+id, ok(strings.Replace(operationIn(c.state, c.final, c.more), `"type":"update"`, `"type":"`+c.kind+`"`, 1))...)
		b.get("/operations/" + id)
		if tone, got := b.chain(); tone != c.tone || len(got) != 5 || got[c.at][1] != c.ring || got[4][1] != c.last {
			t.Errorf("%s: the %s chain is %q", name, tone, got)
		}
	}
}

// The chain is an addition. Without it, the page still has everything that the platform knows about the app.
func TestAnAppWhoseRequestIsGoneStillHasItsPage(t *testing.T) {
	a := platform(t, "developer")
	b := open(t, a)
	a.set("GET /v1/operations/"+id, refused(404, "not_found", ""))
	b.get("/tenants/alpha/apps/web")
	if b.status != 200 || chains.MatchString(b.page) {
		t.Errorf("%d for an app without its request", b.status)
	}
	b.has("2 of 2 available", "Change it", release)
	// But if nobody can answer at the moment, the page says so, as for everything else.
	a.set("GET /v1/operations/"+id, refused(503, "dependency_unavailable", ""))
	b.get("/tenants/alpha/apps/web")
	if b.status != 503 {
		t.Errorf("%d although a part of the page is missing", b.status)
	}
	// Before the first approval and after the end, there is nothing to prove.
	for _, life := range []string{"pending", "retired", "archived"} {
		a.set("GET "+apps+"/web", ok(strings.Replace(appIn("Unknown", ""), `"lifecycleState":"active"`, `"lifecycleState":"`+life+`"`, 1))...)
		b.get("/tenants/alpha/apps/web")
		if b.status != 200 || chains.MatchString(b.page) {
			t.Errorf("%d for a %s app", b.status, life)
		}
	}
}

// A maintainer can end the waiting only as long as somebody waits.
func TestAFailedReleaseSaysWhatIsPossibleNow(t *testing.T) {
	a := platform(t, "developer")
	a.set("GET "+apps+"/web", ok(appIn("Blocked", `,"reason":"not_healthy","replicas":{"desired":2,"available":1}`))...)
	a.set("GET /v1/tenants/alpha/operations", ok(`{"items":[`+operationIn("Blocked", false, "")+`]}`)...)
	b := open(t, a)
	const waits, cause = "While the request is open, a maintainer can stop waiting for it.", "The developer looks for the cause in the image, the port, the variables and the health paths."
	b.get("/tenants/alpha/apps/web")
	b.has(cause, waits)
	b.hasNot("Change it", "possible now")
	a.set("GET /v1/tenants/alpha/operations", ok(`{"items":[`+operationIn("Degraded", true, "")+`]}`)...)
	b.get("/tenants/alpha/apps/web")
	b.has(cause+" A fix or a rollback is possible now.", "Change it", "Roll it back")
	b.hasNot(waits)
}

// The API would refuse the request, but only after somebody has checked everything and sent it.
func TestANameThatIsTakenIsSaidBeforeTheRequest(t *testing.T) {
	a := platform(t, "developer")
	b := open(t, a)
	form := with(b.formAt("/tenants/alpha/new"), "name", "web", "image", image)
	life := func(state string) []answer {
		return ok(strings.Replace(appIn("Ready", ""), `"lifecycleState":"active"`, `"lifecycleState":"`+state+`"`, 1))
	}
	for state, says := range map[string]string{
		"pending": "Name: There is an app with the name web already.", "active": "Name: There is an app with the name web already.",
		"retired": "Name: The app web was removed, and its name stays reserved until a maintainer archives it.",
	} {
		a.set("GET "+apps+"/web", life(state)...)
		b.post("/tenants/alpha/new", form)
		if b.status != 422 {
			t.Errorf("%d for the name of a %s app", b.status, state)
		}
		b.has("There is one mistake", says)
	}
	a.set("GET "+apps+"/web", life("archived")...)
	b.post("/tenants/alpha/new", form)
	if b.status != 200 {
		t.Errorf("%d for a name that is free again", b.status)
	}
	b.has("Request this app")
	a.set("GET "+apps+"/web", refused(503, "dependency_unavailable", ""))
	b.post("/tenants/alpha/new", form)
	if b.status != 503 {
		t.Errorf("%d although nobody could say whether the name is free", b.status)
	}
	// A change is about an app that is there.
	a.set("GET "+apps+"/web", life("active")...)
	b.post("/tenants/alpha/apps/web/change", b.formAt("/tenants/alpha/apps/web/change"))
	if b.status != 200 || len(a.wrote()) != 0 {
		t.Errorf("%d for a change", b.status)
	}
}

// A list shows the end of an ID and the beginning of a digest. Whoever copies or hears one gets all of it.
func TestWhatIsCutIsStillThere(t *testing.T) {
	b := open(t, platform(t, "developer"))
	b.get("/tenants/alpha/apps/web")
	text := tags.ReplaceAllString(b.page, "")
	for _, whole := range []string{release, older, image} {
		if !strings.Contains(text, whole) {
			t.Errorf("nobody can copy %s", whole)
		}
	}
	for value, want := range map[string]halves{id: {id[:28], id[28:]}, release: {release[:32], release[32:]}, "short": {"", "short"}, "": {"", ""}} {
		if got := byTail(value); got != want || got.Front+got.Back != value {
			t.Errorf("%q becomes %q", value, got)
		}
	}
	for value, want := range map[string]halves{image: {"localhost:5001/approved/demo@sha256:" + digest[:12], digest[12:]}, "8080": {"8080", ""}, "x@sha256:12": {"x@sha256:12", ""}, "": {"", ""}} {
		if got := byDigest(value); got != want || got.Front+got.Back != value {
			t.Errorf("%q becomes %q", value, got)
		}
	}
}

func TestAListCountsOnlyWhatItKnows(t *testing.T) {
	for want, got := range map[string]string{
		"One app, and no request is open.":             tally(1, 0, false),
		"7 apps, and one request is open.":             tally(7, 1, false),
		"2 apps, and 3 requests are open.":             tally(2, 3, false),
		"30 apps, and more than 20 requests are open.": tally(30, 20, true),
	} {
		if got != want {
			t.Errorf("%q instead of %q", got, want)
		}
	}
	a := platform(t, "developer")
	b := open(t, a)
	b.get("/tenants/alpha")
	b.has("One app, and no request is open.")
	a.set("GET "+apps, ok(`{"items":[`+appIn("Ready", "")+`],"nextCursor":"n1"}`)...)
	b.get("/tenants/alpha")
	b.hasNot("One app, and") // there are more on the next page
}

func TestATimeInAListIsAsShortAsItCanBe(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	for want, got := range map[string]string{
		"24 Dec, 08:39":      minute(now.Add(-81*time.Minute), now),
		"31 Dec 2025, 08:00": minute(time.Date(2025, 12, 31, 11, 0, 0, 0, time.FixedZone("", 3*3600)), now),
		"09:59:59":           clock(now.Add(-time.Second), now),
		"23 Dec, 23:59:59":   clock(now.Add(-10*time.Hour-time.Second), now),
		"":                   clock(time.Time{}, now),
	} {
		if got != want {
			t.Errorf("%q instead of %q", got, want)
		}
	}
}

// Whoever has one tenant needs no list of them.
func TestTheWayToAnotherTenant(t *testing.T) {
	a := platform(t, "developer")
	b := open(t, a)
	b.get("/tenants/alpha")
	b.has(`<a class="tenant" href="/tenants/alpha">alpha</a>`)
	b.hasNot("<details>")
	a.set("GET /v1/tenants", ok(`{"items":[{"name":"alpha","roles":["developer"]},{"name":"gamma","roles":["auditor"]}]}`)...)
	b.get("/tenants/alpha")
	b.has(`<li><a href="/tenants/alpha" aria-current="true">alpha</a></li>`, `<li><a href="/tenants/gamma">gamma</a></li>`)
}
