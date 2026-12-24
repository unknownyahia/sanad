package api_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"sanad.internal/internal/journal"
	"sanad.internal/internal/journal/journaltest"
)

// administrator signs somebody in who is on the operator's list, and has no role in any tenant.
func (p *platform) administrator(name string) person {
	p.t.Helper()
	who := p.person(name)
	p.lab.Exec(`INSERT INTO platform.administrators VALUES ($1::uuid)`, who.id)
	return who
}

func items(a answer) (out []map[string]any) {
	for _, item := range a.Body["items"].([]any) {
		out = append(out, item.(map[string]any))
	}
	return out
}

func adminCalls() map[string]any {
	out := calls("alpha", someUUID)
	for call := range out {
		if !strings.Contains(call, " /v1/admin/") {
			delete(out, call)
		}
	}
	return out
}

func TestOnlyAnAdministratorMayUseTheirRoutes(t *testing.T) {
	p := start(t)
	others := []person{p.person("dana", "alpha:developer", "alpha:maintainer", "alpha:auditor"), {p, "", p.issuer.Token(t, "stranger", "Stranger")}}
	vera := p.administrator("vera")
	before := journaltest.One[int](p.lab, `SELECT count(*) FROM platform.operator_events`)
	if n := len(adminCalls()); n != 8 {
		t.Fatalf("there are %d routes", n)
	}
	for call, body := range adminCalls() {
		method, path, _ := strings.Cut(call, " ")
		for _, who := range others {
			who.must(method, path, body, "403 forbidden")
		}
	}
	if n := journaltest.One[int](p.lab, `SELECT count(*) FROM platform.operator_events`); n != before {
		t.Errorf("a refused call has changed %d things", n-before)
	}
	// The rights of an administrator open no tenant, and end with the next request.
	vera.must("GET", "/v1/admin/tenants", nil, "200")
	vera.must("GET", "/v1/tenants/alpha/applications", nil, "404 not_found")
	p.lab.Exec(`DELETE FROM platform.administrators`)
	vera.must("GET", "/v1/admin/tenants", nil, "403 forbidden")
}

func TestNewWorkCanBePausedAndOpenedAgain(t *testing.T) {
	p := start(t)
	dana, vera := p.person("dana", "alpha:developer"), p.administrator("vera")
	const mode = "/v1/admin/write-mode"
	if got := vera.must("GET", mode, nil, "200"); got.text("mode") != "open" {
		t.Errorf("the mode is %s", got.Raw)
	}
	vera.must("PUT", mode, map[string]any{"mode": "recovery", "comment": "x"}, "400 invalid_request")
	vera.must("PUT", mode, map[string]any{"mode": "restricted"}, "400 invalid_request")
	paused := vera.must("PUT", mode, map[string]any{"mode": "restricted", "comment": "a new database"}, "200")
	if paused.text("mode") != "restricted" || paused.text("comment") != "a new database" || paused.text("changedBy") != "vera" || paused.text("changedAt") == "" {
		t.Errorf("the answer is %s", paused.Raw)
	}
	dana.request("/v1/tenants/alpha/applications", app("web"), "503 restricted_mode")
	if got := dana.must("GET", "/v1/platform", nil, "200"); got.text("writeMode") != "restricted" {
		t.Errorf("a developer sees %s", got.Raw)
	}

	// Both things that are in the way are named, with what to do about them.
	p.lab.Exec(`UPDATE platform.tenants SET outside_commit = repeat('a', 40), outside_since = now() WHERE name = 'beta'`)
	p.lab.Exec(`INSERT INTO platform.emergency_access (tenant_id, principal_id, reason, expires_at) VALUES ($1::uuid, $2::uuid, 'x', now() + interval '1 hour')`, p.alpha.ID, dana.id)
	open := map[string]any{"mode": "open", "comment": "it is there"}
	refused := vera.must("PUT", mode, open, "409 write_mode_conflict").text("detail")
	for _, part := range []string{"main of beta", "dana has emergency access to main of alpha", "make emergency-end"} {
		if !strings.Contains(refused, part) {
			t.Errorf("%q does not say %q", refused, part)
		}
	}
	if got := vera.must("GET", mode, nil, "200").Body["obstacles"].([]any); len(got) != 2 {
		t.Errorf("the obstacles are %v", got)
	}
	p.lab.Exec(`UPDATE platform.tenants SET outside_commit = NULL, outside_since = NULL`)
	p.lab.Exec(`UPDATE platform.emergency_access SET ended_at = now()`)
	vera.must("PUT", mode, open, "200")
	dana.request("/v1/tenants/alpha/applications", app("web"), "202")

	p.lab.Exec(`UPDATE platform.platform_state SET write_mode = 'recovery'`)
	vera.must("PUT", mode, open, "409 write_mode_conflict")
	vera.must("POST", "/v1/admin/tenants", map[string]any{"name": "gamma", "quota": someQuota(5)}, "503 restricted_mode")
	vera.must("PUT", "/v1/admin/tenants/alpha/quota", someQuota(5), "503 restricted_mode")
	vera.must("POST", "/v1/admin/revocations", map[string]any{"image": "sha256:" + strings.Repeat("e", 64), "comment": "it cannot wait"}, "202")
}

func TestWorkFromBeforeThePauseIsCounted(t *testing.T) {
	p := start(t)
	dana, vera := p.person("dana", "alpha:developer"), p.administrator("vera")
	counted := func() string {
		return fmt.Sprint(vera.must("GET", "/v1/admin/write-mode", nil, "200").Body["unfinished"])
	}
	op := dana.request("/v1/tenants/alpha/applications", app("web"), "202").text("id")
	seen := []string{counted()}
	job, found, err := p.lab.GitWorker.ClaimJob(t.Context(), "w", 60e9)
	if err != nil || !found {
		t.Fatal(found, err)
	}
	seen = append(seen, counted())
	move := func(by *journal.Journal, from, to string, e journal.Evidence) {
		t.Helper()
		if moved, err := by.Move(t.Context(), op, from, to, "", e); err != nil || !moved {
			t.Fatal(moved, err)
		}
	}
	move(p.lab.GitWorker, "Accepted", "PreparingChange", nil)
	move(p.lab.GitWorker, "PreparingChange", "AwaitingApproval", journal.Evidence{"proposal_number": 1, "proposal_head": "h"})
	if _, err := p.lab.GitWorker.FinishJob(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	seen = append(seen, counted())
	if got, err := p.lab.MergeService.StartMerge(t.Context(), op, "h", "b", p.alpha.Maintainer, "p"); err != nil || got != "started" {
		t.Fatal(got, err)
	}
	seen = append(seen, counted())
	move(p.lab.MergeService, "Merging", "Approved", journal.Evidence{"merge_commit": "m", "merge_tree": "t"})
	seen = append(seen, counted())
	move(p.lab.MergeService, "Approved", "Syncing", journal.Evidence{"ledger_commit": "l"})
	seen = append(seen, counted())
	want := []string{"map[jobs:0 merges:0]", "map[jobs:1 merges:0]", "map[jobs:0 merges:0]", "map[jobs:0 merges:1]", "map[jobs:0 merges:1]", "map[jobs:0 merges:0]"}
	if !slices.Equal(seen, want) {
		t.Errorf("counted %v, want %v", seen, want)
	}
}

func TestATenantIsWantedOnce(t *testing.T) {
	p := start(t)
	vera := p.administrator("vera")
	const tenants = "/v1/admin/tenants"
	want := map[string]any{"name": "gamma", "quota": someQuota(5)}
	first := vera.must("POST", tenants, want, "202")
	if first.text("status") != "Provisioning" || !strings.Contains(first.text("reason"), "make tenant") {
		t.Errorf("the answer is %s", first.Raw)
	}
	if again := vera.must("POST", tenants, want, "202"); string(again.Raw) != string(first.Raw) {
		t.Errorf("the second answer is %s", again.Raw)
	}
	vera.must("POST", tenants, map[string]any{"name": "gamma", "quota": someQuota(6)}, "422 policy_denied")
	for _, name := range []string{"argocd", "platform-system", "kube-system", "default"} {
		vera.must("POST", tenants, map[string]any{"name": name, "quota": someQuota(5)}, "422 policy_denied")
	}
	vera.must("POST", tenants, map[string]any{"name": "Gamma", "quota": someQuota(5)}, "400 invalid_request")
	vera.must("POST", tenants, map[string]any{"name": "delta", "quota": someQuota(0)}, "400 invalid_request")
	vera.must("POST", tenants, map[string]any{"name": "delta", "quota": someQuota(1 << 40)}, "400 invalid_request")
	var names []string
	for _, tenant := range items(vera.must("GET", tenants, nil, "200")) {
		names = append(names, fmt.Sprint(tenant["name"], " ", tenant["status"]))
	}
	if !slices.Equal(names, []string{"alpha Active", "beta Active", "gamma Provisioning"}) {
		t.Errorf("the tenants are %v", names)
	}
	// Nobody can work for it yet, and its repository has a name that nobody can guess.
	if n := journaltest.One[int](p.lab, `SELECT count(*) FROM platform.tenants WHERE name = 'gamma' AND repository ~ '^gamma-[a-z2-7]{8}/apps$'`); n != 1 {
		t.Error("the repository's name can be guessed")
	}
}

func TestANewQuotaCountsAtOnce(t *testing.T) {
	p := start(t)
	dana, vera := p.person("dana", "alpha:developer"), p.administrator("vera")
	within := func() any {
		return dana.must("POST", "/v1/tenants/alpha/previews", app("web"), "200").Body["requested"].(map[string]any)["withinQuota"]
	}
	if within() != true {
		t.Fatal("the app does not fit into the usual quota")
	}
	got := vera.must("PUT", "/v1/admin/tenants/alpha/quota", someQuota(1), "200")
	if got.Body["quotaInForce"] != false || within() != false {
		t.Errorf("after the change: %s", got.Raw)
	}
	_, waiting, err := p.lab.MergeService.Orders(t.Context())
	if err != nil || len(waiting) != 1 || waiting[0].Pods != 1 {
		t.Fatal(waiting, err)
	}
	if _, err := p.lab.MergeService.QuotaReached(t.Context(), waiting[0]); err != nil {
		t.Fatal(err)
	}
	if got := items(vera.must("GET", "/v1/admin/tenants", nil, "200"))[0]; got["quotaInForce"] != true {
		t.Errorf("the tenant is %v", got)
	}
	vera.must("PUT", "/v1/admin/tenants/nobody/quota", someQuota(1), "404 not_found")
	vera.must("PUT", "/v1/admin/tenants/Alpha/quota", someQuota(1), "404 not_found")
	vera.must("PUT", "/v1/admin/tenants/alpha/quota", map[string]any{"pods": 1}, "400 invalid_request")
}

func TestARevocationNamesTheAppsThatNeedTheImage(t *testing.T) {
	p := start(t)
	dana, vera := p.person("dana", "alpha:developer"), p.administrator("vera")
	const revocations = "/v1/admin/revocations"
	digest := strings.Repeat("1", 64) // of the app below
	op := dana.request("/v1/tenants/alpha/applications", app("web"), "202").text("id")
	p.lab.Exec(`UPDATE platform.applications SET lifecycle_state = 'active', approved_release = 'rel-' || $1`, op)

	got := vera.must("POST", revocations, map[string]any{"image": registry + "fixture@sha256:" + digest, "comment": "a leak"}, "202")
	if got.text("image") != "sha256:"+digest || got.Body["inForce"] != false || got.text("revokedBy") != "vera" || got.text("comment") != "a leak" ||
		fmt.Sprint(got.Body["applications"]) != "[map[application:web tenant:alpha]]" {
		t.Errorf("the answer is %s", got.Raw)
	}
	dana.request("/v1/tenants/alpha/applications", app("api"), "422 policy_denied")
	if again := vera.must("POST", revocations, map[string]any{"image": "sha256:" + digest, "comment": "another reason"}, "202"); string(again.Raw) != string(got.Raw) {
		t.Errorf("the second answer is %s", again.Raw)
	}
	waiting, _, err := p.lab.MergeService.Orders(t.Context())
	if err != nil || !slices.Equal(waiting, []journal.Order{{Digest: digest, Reason: "a leak", By: vera.id}}) {
		t.Fatal(waiting, err)
	}
	other := strings.Repeat("2", 64)
	if _, err := p.lab.MergeService.NoteRevoked(t.Context(), []string{digest, other}); err != nil { // the ledger has a second one
		t.Fatal(err)
	}
	one := vera.must("GET", revocations+"?limit=1", nil, "200")
	two := vera.must("GET", revocations+"?limit=1&cursor="+one.text("nextCursor"), nil, "200")
	if a, b := items(one)[0], items(two)[0]; a["image"] != "sha256:"+other || a["inForce"] != true || a["revokedBy"] != nil || b["image"] != "sha256:"+digest || b["inForce"] != true || two.text("nextCursor") != "" {
		t.Errorf("the list is %v, %v", a, b)
	}
	for _, image := range []string{registry + "fixture:latest", "sha256:abc", digest, "sha256:" + strings.ToUpper(strings.Repeat("a", 64)), " sha256:" + digest} {
		vera.must("POST", revocations, map[string]any{"image": image, "comment": "x"}, "400 invalid_request")
	}
}

func TestEveryChangeCanBeReadAgain(t *testing.T) {
	p := start(t)
	vera := p.administrator("vera")
	const events = "/v1/admin/events"
	newest := func() int64 {
		return int64(items(vera.must("GET", events+"?limit=1", nil, "200"))[0]["number"].(float64))
	}
	before := newest()
	vera.must("PUT", "/v1/admin/write-mode", map[string]any{"mode": "restricted", "comment": "a new database"}, "200")
	vera.must("PUT", "/v1/admin/tenants/alpha/quota", someQuota(7), "200")
	p.lab.Exec(`DELETE FROM platform.memberships WHERE tenant_id = $1::uuid AND role = 'maintainer'`, p.beta.ID)
	var all []map[string]any
	for next := events + "?limit=2"; len(all) == 0 || int64(all[len(all)-1]["number"].(float64)) > before+1; {
		page := vera.must("GET", next, nil, "200")
		all = append(all, items(page)...)
		next = events + "?limit=2&cursor=" + page.text("nextCursor")
	}
	var said []string
	for _, e := range all {
		if int64(e["number"].(float64)) > before {
			said = append(said, fmt.Sprint(e["actor"], " ", e["kind"], " ", e["change"], " ", e["tenant"], " ", e["person"], " ", e["before"], " ", e["after"], " ", e["comment"]))
		}
	}
	want := []string{
		"postgres role removed beta mona map[role:maintainer] map[] <nil>",
		"vera tenant changed alpha <nil> map[quotaCpuMillicores:4000 quotaInForce:true quotaMemoryMebibytes:8192 quotaPods:30] map[quotaCpuMillicores:2000 quotaInForce:false quotaMemoryMebibytes:4096 quotaPods:7] <nil>",
		"vera platform changed <nil> <nil> map[writeMode:open] map[modeReason:a new database writeMode:restricted] a new database",
	}
	if !slices.Equal(said, want) {
		t.Errorf("the events are\n%s\nwant\n%s", strings.Join(said, "\n"), strings.Join(want, "\n"))
	}
	if got := items(vera.must("GET", events+"?until=2020-01-01T00:00:00Z", nil, "200")); len(got) != 0 {
		t.Errorf("before the platform there were %v", got)
	}
	vera.must("GET", events+"?since=yesterday", nil, "400 invalid_request")
	vera.must("GET", events+"?cursor=x", nil, "400 invalid_request")
}
