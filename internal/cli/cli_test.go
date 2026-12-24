package cli

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"golang.org/x/oauth2"

	"sanad.internal/internal/identity/identitytest"
)

const (
	id      = "0198c0de-0000-7000-8000-000000000001"
	release = "rel-" + id
	epoch   = "1-0123456789abcdef0123456789abcdef"
	file    = "name: web\nspec:\n  image: localhost:5001/approved/demo@sha256:" + "1111111111111111111111111111111111111111111111111111111111111111" + "\n  port: 8080\n"
)

// platform stands in for the API. It answers each route with the next of its answers, and
// keeps the last one.
type platform struct {
	*httptest.Server
	turn    sync.Mutex
	answers map[string][]answer
	got     []request
}

type answer struct {
	status int
	body   string
	cut    bool // the request arrives, and the answer does not
}

type request struct {
	route, key, epoch, token, body string
}

func fake(t *testing.T, answers map[string][]answer) *platform {
	p := &platform{answers: answers}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		route := r.Method + " " + r.URL.RequestURI()
		p.turn.Lock()
		p.got = append(p.got, request{route, r.Header.Get("Idempotency-Key"), r.Header.Get("Recovery-Epoch"), r.Header.Get("Authorization"), string(body)})
		list := p.answers[route]
		if len(list) > 1 {
			p.answers[route] = list[1:]
		}
		p.turn.Unlock()
		if len(list) == 0 {
			list = []answer{{404, `{"type":"/problems/not_found","title":"There is no such thing, or you may not see it","status":404,"code":"not_found","correlationId":"c1"}`, false}}
		}
		if list[0].cut {
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(list[0].status)
		fmt.Fprint(w, list[0].body)
	}))
	t.Cleanup(p.Close)
	return p
}

// sanad runs the program once, as somebody who has a token.
func (p *platform) sanad(t *testing.T, in string, args ...string) (code int, out, err string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	env := Env{In: strings.NewReader(in), Out: &stdout, Err: &stderr, Folder: t.TempDir(), HTTP: p.Client(), Patience: 5 * time.Second, Pause: 10 * time.Millisecond,
		Getenv: func(name string) string {
			return map[string]string{"SANAD_TOKEN": "the-token", "SANAD_API": p.URL, "SANAD_TENANT": "alpha"}[name]
		}}
	code = Run(t.Context(), env, args)
	return code, stdout.String(), stderr.String()
}

func operationIn(state string, final bool, more string) string {
	return fmt.Sprintf(`{"id":%q,"tenant":"alpha","application":"web","type":"create","state":%q,"final":%t,"releaseId":%q,"requestedBy":"dana",
		"createdAt":"2026-12-23T01:00:00Z","updatedAt":"2026-12-23T01:00:05Z","deadlineAt":"2026-12-24T01:00:00Z","message":"This is %s.","nextAction":"Somebody does something."%s}`,
		id, state, final, release, state, more)
}

func refusal(status int, code string) string {
	return fmt.Sprintf(`{"type":"/problems/%s","title":"This is %s","status":%d,"code":%q,"correlationId":"c1","detail":"Do something else.","later":"new"}`, code, code, status, code)
}

var settings = []answer{{200, `{"apiVersion":"v1","recoveryEpoch":"` + epoch + `","writeMode":"open"}`, false}}

const (
	apps    = "/v1/tenants/alpha/applications"
	follows = "GET /v1/operations/" + id
)

func TestACreatedAppIsFollowedToItsEnd(t *testing.T) {
	p := fake(t, map[string][]answer{"GET /v1/platform": settings, "POST " + apps: {{202, operationIn("Accepted", false, ""), false}},
		follows: {{200, operationIn("Accepted", false, ""), false}, {200, operationIn("AwaitingApproval", false, `,"reviewUrl":"http://forge/1"`), false},
			{503, refusal(503, "dependency_unavailable"), false}, {200, operationIn("Ready", true, ""), false}}})
	code, out, _ := p.sanad(t, file, "app", "create", "--file", "-", "--watch", "--output", "json")
	if code != worked {
		t.Fatalf("exit code %d", code)
	}
	var states []string
	for line := range strings.Lines(out) {
		var op operation
		if err := json.Unmarshal([]byte(line), &op); err != nil {
			t.Fatalf("%q is no JSON document of its own: %v", line, err)
		}
		states = append(states, op.State)
	}
	if want := []string{"Accepted", "AwaitingApproval", "Ready"}; !slices.Equal(states, want) {
		t.Errorf("the output shows %v instead of %v", states, want)
	}
	sent := p.got[1]
	if sent.epoch != epoch || !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7`).MatchString(sent.key) || sent.token != "Bearer the-token" {
		t.Errorf("the request has the wrong headers: %+v", sent)
	}
	if want := `{"name":"web","spec":{"image":"localhost:5001/approved/demo@sha256:1111111111111111111111111111111111111111111111111111111111111111","port":8080}}`; sent.body != want {
		t.Errorf("sent %s", sent.body)
	}
}

// The operation goes on while the platform is away, so the watch does too.
func TestTheWatchOutlivesAnOutage(t *testing.T) {
	answers := []answer{{200, operationIn("Syncing", false, ""), false}}
	for range 8 {
		answers = append(answers, answer{503, refusal(503, "dependency_unavailable"), false})
	}
	p := fake(t, map[string][]answer{follows: append(answers, answer{200, operationIn("Ready", true, ""), false})})
	var out, err bytes.Buffer
	env := Env{Out: &out, Err: &err, Folder: t.TempDir(), HTTP: p.Client(), Patience: 20 * time.Millisecond, Pause: time.Millisecond, Getenv: func(name string) string {
		return map[string]string{"SANAD_TOKEN": "x", "SANAD_API": p.URL}[name]
	}}
	if code := Run(t.Context(), env, []string{"operation", "get", id, "--watch"}); code != worked || !strings.Contains(out.String(), "This is Ready.") {
		t.Errorf("exit code %d: %s", code, out.String())
	}
	if strings.Count(err.String(), "sanad keeps asking") != 1 {
		t.Errorf("nobody was told: %q", err.String())
	}
}

// A lost answer must never lead to a second request, whoever repeats it.
func TestALostAnswerIsAskedForAgainWithTheSameKey(t *testing.T) {
	p := fake(t, map[string][]answer{"GET /v1/platform": settings,
		"POST " + apps: {{cut: true}, {500, refusal(500, "internal_error"), false}, {429, refusal(429, "throttled"), false}, {200, operationIn("Accepted", false, ""), false}}})
	code, _, _ := p.sanad(t, file, "app", "create", "--file=-")
	if code != worked || len(p.got) != 5 {
		t.Fatalf("exit code %d after %d requests", code, len(p.got))
	}
	for _, r := range p.got[2:] {
		if r != p.got[1] {
			t.Errorf("a repetition differs:\n%+v\n%+v", p.got[1], r)
		}
	}
}

func TestARequestWithoutAnAnswerCanBeRepeatedByHand(t *testing.T) {
	p := fake(t, map[string][]answer{"GET /v1/platform": settings, "GET " + apps + "/web": {{200, `{"name":"web","desiredRelease":"` + release + `"}`, false}},
		"POST " + apps + "/web/changes": {{cut: true}}})
	ctx, stop := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer stop()
	c := &call{Env: Env{HTTP: p.Client(), Patience: time.Second}, session: &session{API: p.URL, Access: "x"}}
	_, err := c.request(ctx, apps+"/web/changes", map[string]string{"baseRelease": release}, "", "")
	lost, ok := err.(*problem)
	if !ok || lost.exit != unavailable || lost.Key == "" || lost.Epoch != epoch {
		t.Fatalf("%#v does not say how to repeat the request", err)
	}
	p.answers["POST "+apps+"/web/changes"] = []answer{{200, operationIn("Accepted", false, ""), false}}
	code, _, _ := p.sanad(t, file, "app", "update", "--file=-", "--idempotency-key", lost.Key, "--recovery-epoch", lost.Epoch, "--base", release)
	last := p.got[len(p.got)-1]
	if code != worked || last.key != lost.Key || last.epoch != lost.Epoch || !strings.Contains(last.body, release) {
		t.Errorf("exit code %d, sent %+v", code, last)
	}
	if code, _, _ := p.sanad(t, file, "app", "update", "--file=-", "--idempotency-key", lost.Key, "--recovery-epoch", lost.Epoch); code != misused {
		t.Errorf("a repetition without its base ends with %d", code)
	}
}

func TestExitCodes(t *testing.T) {
	get := []string{"operation", "get", id}
	watch := append(slices.Clone(get), "--watch")
	for _, c := range []struct {
		name   string
		answer answer
		args   []string
		want   int
		code   string
	}{
		{"an operation that has failed is still an answer", answer{200, operationIn("Failed", true, ""), false}, get, worked, ""},
		{"with --watch it is a failure", answer{200, operationIn("Failed", true, ""), false}, watch, unsuccessful, ""},
		{"a removal that has ended well", answer{200, operationIn("Deleted", true, ""), false}, watch, worked, ""},
		{"a decommissioned app that was archived", answer{200, operationIn("Archived", true, ""), false}, watch, worked, ""},
		{"a release that an administrator has replaced", answer{200, operationIn("Superseded", true, ""), false}, watch, unsuccessful, ""},
		{"the time is over", answer{200, operationIn("Blocked", false, `,"reason":"quota_exceeded"`), false}, append(slices.Clone(watch), "--timeout=100ms"), stillOpen, ""},
		{"no session at the API", answer{401, refusal(401, "unauthenticated"), false}, get, notAllowed, "unauthenticated"},
		{"the role is missing", answer{403, refusal(403, "forbidden"), false}, get, notAllowed, "forbidden"},
		{"no such operation", answer{404, refusal(404, "not_found"), false}, watch, missing, "not_found"},
		{"a wrong spec", answer{422, refusal(422, "invalid_spec"), false}, get, refused, "invalid_spec"},
		{"another operation is open", answer{409, refusal(409, "app_operation_in_progress"), false}, get, conflicts, "app_operation_in_progress"},
		{"new work is paused", answer{503, refusal(503, "restricted_mode"), false}, get, unavailable, "restricted_mode"},
		{"a page of a proxy", answer{404, "<html>", false}, get, unexpected, "no_answer"},
		{"no word after the command", answer{}, []string{"operation", "get"}, misused, "usage"},
		{"a flag that does not exist", answer{}, append(slices.Clone(get), "--colour"), misused, "usage"},
		{"a command that does not exist", answer{}, []string{"app", "destroy"}, misused, "usage"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := fake(t, map[string][]answer{follows: {c.answer}})
			if c.answer.status == 0 {
				p.answers = nil
			}
			code, out, err := p.sanad(t, "", append(slices.Clone(c.args), "--output", "json")...)
			if code != c.want {
				t.Errorf("exit code %d instead of %d; %s %s", code, c.want, out, err)
			}
			var said struct {
				Code  string `json:"code"`
				State string `json:"state"`
				Later string `json:"later"`
			}
			if e := json.Unmarshal([]byte(out), &said); e != nil {
				t.Fatalf("%q is not one JSON document: %v", out, e)
			}
			if said.Code != c.code || c.code == "" && said.State == "" {
				t.Errorf("the output is %s", out)
			}
			if c.answer.status > 400 && c.code != "no_answer" && said.Later != "new" {
				t.Errorf("a field that this version does not know is lost: %s", out)
			}
			code, out, err = p.sanad(t, "", c.args...)
			if code != c.want || (c.code != "") != (out == "" && err != "") {
				t.Errorf("as text: exit code %d, output %q, error %q", code, out, err)
			}
		})
	}
}

func TestAnInterruptedCommandEnds(t *testing.T) {
	p := fake(t, map[string][]answer{follows: {{200, operationIn("Syncing", false, ""), false}}})
	ctx, stop := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer stop()
	env := Env{Out: io.Discard, Err: io.Discard, HTTP: p.Client(), Patience: time.Second, Pause: time.Millisecond, Getenv: func(name string) string { return map[string]string{"SANAD_TOKEN": "x", "SANAD_API": p.URL}[name] }}
	if code := Run(ctx, env, []string{"operation", "get", id, "--watch"}); code != interrupted {
		t.Errorf("exit code %d", code)
	}
}

func TestTheFileOfAnApp(t *testing.T) {
	for _, c := range []struct{ name, text, flag, says string }{
		{"no YAML", "name: [", "", "has to be a YAML or JSON file"},
		{"a key that is there twice", "name: web\nname: other\nspec: {}\n", "", "already set in map"},
		{"a whole Kubernetes object", "apiVersion: v1\nname: web\nspec: {}\n", "", "apiVersion"},
		{"another name", file, "other", "--name says other, and - says web"},
		{"no name at all", "spec: {port: 8080}\n", "", "has no name"},
		{"too large", "name: web\nspec: {image: " + strings.Repeat("x", largestFile) + "}\n", "", "larger than 64 KiB"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := fake(t, nil)
			code, _, err := p.sanad(t, c.text, "app", "create", "--file", "-", "--name", c.flag)
			if code != misused || !strings.Contains(err, c.says) || len(p.got) != 0 {
				t.Errorf("exit code %d, %d requests: %s", code, len(p.got), err)
			}
		})
	}
	if code, _, err := fake(t, nil).sanad(t, "", "app", "plan", "--file", filepath.Join(t.TempDir(), "missing.yaml")); code != misused || !strings.Contains(err, "no such file") {
		t.Errorf("exit code %d: %s", code, err)
	}
}

func TestARemovalHasToBeConfirmed(t *testing.T) {
	answers := func() map[string][]answer {
		return map[string][]answer{"GET /v1/platform": settings, "GET " + apps + "/web": {{200, `{"name":"web","desiredRelease":"` + release + `"}`, false}},
			"POST " + apps + "/web/decommission": {{202, operationIn("Accepted", false, ""), false}}}
	}
	for _, c := range []struct {
		name, in string
		args     []string
		sent     bool
	}{
		{"typed by a person", "web\n", nil, true},
		{"a wrong name", "wed\n", nil, false},
		{"only Enter", "\n", nil, false},
		{"nobody is there", "", nil, false},
		{"a script says it", "", []string{"--confirm=web", "--output=json"}, true},
		{"a script says nothing", "web\n", []string{"--output=json"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := fake(t, answers())
			code, _, err := p.sanad(t, c.in, append([]string{"app", "decommission", "--name", "web"}, c.args...)...)
			last := p.got[len(p.got)-1]
			if sent := strings.HasPrefix(last.route, "POST"); sent != c.sent || (code == worked) != c.sent {
				t.Errorf("exit code %d, last request %+v, said %s", code, last, err)
			}
			if c.sent && last.body != `{"baseRelease":"`+release+`","confirmName":"web"}` && last.body != `{"confirmName":"web","baseRelease":"`+release+`"}` {
				t.Errorf("sent %s", last.body)
			}
		})
	}
}

func TestAClosedOperationWhoseAnswerWasLost(t *testing.T) {
	p := fake(t, map[string][]answer{"POST /v1/operations/" + id + "/close": {{cut: true}, {409, refusal(409, "operation_closed"), false}},
		follows: {{200, operationIn("Cancelled", true, ""), false}}})
	if code, out, err := p.sanad(t, "", "operation", "close", id, "--comment", "wrong app"); code != worked || !strings.Contains(out, "Cancelled (final)") {
		t.Errorf("exit code %d: %s %s", code, out, err)
	}
	// Without a lost answer, somebody else has closed it.
	p.answers["POST /v1/operations/"+id+"/close"] = []answer{{409, refusal(409, "operation_closed"), false}}
	if code, _, _ := p.sanad(t, "", "operation", "close", id, "--comment", "wrong app"); code != conflicts {
		t.Errorf("exit code %d", code)
	}
}

// Whoever reads only the text has to see at once what is certain and what is not.
func TestTheTextTellsTheStatesApart(t *testing.T) {
	app := func(health string) []answer {
		return []answer{{200, `{"name":"web","tenant":"alpha","lifecycleState":"active","desiredRelease":"` + release + `","servingRelease":"rel-old","health":` + health + `}`, false}}
	}
	for health, says := range map[string]string{
		`{"status":"Ready","replicas":{"desired":2,"available":2}}`:                        "web in alpha is Ready\n",
		`{"status":"Unknown","reason":"observation_stale","lastKnown":"Ready"}`:            "is Unknown: There is no current evidence of the app's state. It was Ready when it was last seen.\n",
		`{"status":"Blocked","reason":"quota_exceeded","replicas":{"desired":2}}`:          "is Blocked: The tenant's quota has no room for the new Pods.\n",
		`{"status":"Progressing","replicas":{"desired":2,"available":1}}`:                  "is Progressing: New Pods are starting. The ones that are ready go on serving.\n",
		`{"status":"Degraded","reason":"not_healthy","observedAt":"2026-12-23T01:00Z"}`:    "",
		`{"status":"Degraded","reason":"not_healthy","observedAt":"2026-12-23T01:00:00Z"}`: "is Degraded: The new Pods do not become ready.\n",
	} {
		p := fake(t, map[string][]answer{"GET " + apps + "/web": app(health)})
		code, out, _ := p.sanad(t, "", "app", "status", "--name=web")
		if says == "" {
			if code != unexpected {
				t.Errorf("a wrong time ends with %d", code)
			}
			continue
		}
		if code != worked || !strings.Contains(out, says) || !strings.Contains(out, "rel-old (not the desired one)") {
			t.Errorf("%s gives %d:\n%s", health, code, out)
		}
		if strings.Contains(out, "  Next ") != strings.Contains(health, "reason") {
			t.Errorf("%s: with a reason, and only then, the text says who has to act:\n%s", health, out)
		}
	}
	// Nobody has to repair anything because an app waits for its first approval.
	p := fake(t, map[string][]answer{"GET " + apps + "/web": {{200, `{"name":"web","tenant":"alpha","lifecycleState":"pending","health":{"status":"Unknown","reason":"observation_stale"}}`, false}}})
	if _, out, _ := p.sanad(t, "", "app", "status", "--name=web"); !strings.Contains(out, "web in alpha is Unknown: This app does not run yet. It starts after its first request is approved.\n") || strings.Contains(out, "operator") {
		t.Errorf("an app that waits for its first approval looks like a broken one:\n%s", out)
	}
	p = fake(t, map[string][]answer{"GET /v1/platform": settings, "POST " + apps: {{202, operationIn("Accepted", false, ""), false}}})
	if _, out, _ := p.sanad(t, file, "app", "create", "--file=-"); !strings.Contains(out, "Nothing has changed in the cluster yet.") {
		t.Errorf("an accepted request looks like a finished one:\n%s", out)
	}
}

func TestAPlanThatWouldBeRefused(t *testing.T) {
	plan := func(findings string) map[string][]answer {
		return map[string][]answer{"POST /v1/tenants/alpha/previews": {{200, `{"normalizedSpec":{"port":8080},"specFingerprint":"v1:0","requested":{"pods":3,"cpuMillicores":300,"memoryMebibytes":384,"withinQuota":true},"findings":[` + findings + `]}`, false}}}
	}
	code, out, _ := fake(t, plan("")).sanad(t, file, "app", "plan", "--file=-")
	if code != worked || !strings.Contains(out, "Nothing was requested.") || !strings.Contains(out, "3 Pods, 300 millicores and 384 MiB. That fits into") {
		t.Errorf("exit code %d:\n%s", code, out)
	}
	code, out, _ = fake(t, plan(`{"field":"spec.image","message":"it was revoked","blocking":true}`)).sanad(t, file, "app", "plan", "--file=-")
	if code != refused || !strings.Contains(out, "Not allowed: spec.image: it was revoked") {
		t.Errorf("exit code %d:\n%s", code, out)
	}
	if code, _, _ = fake(t, plan(`{"field":"spec.scaling","message":"only one replica","blocking":false}`)).sanad(t, file, "app", "plan", "--file=-", "--output=json"); code != worked {
		t.Errorf("a note ends with %d", code)
	}
}

const (
	mode     = "/v1/admin/write-mode"
	quotas   = "/v1/admin/tenants/alpha/quota"
	digest   = "1111111111111111111111111111111111111111111111111111111111111111"
	inWay    = `{"kind":"outside_change","tenant":"beta","since":"2026-12-23T01:00:00Z","message":"Put the content of its last merge back."}`
	revoking = "/v1/admin/revocations"
)

func modeIs(mode string, merges int, obstacles string) string {
	return fmt.Sprintf(`{"mode":%q,"comment":"a new database","changedBy":"vera","changedAt":"2026-12-23T01:00:00Z","unfinished":{"merges":%d,"jobs":0},"obstacles":[%s]}`, mode, merges, obstacles)
}

func alphaWith(pods int, inForce bool) string {
	return fmt.Sprintf(`{"name":"alpha","status":"Active","quota":{"pods":%d,"cpuMillicores":1500,"memoryMebibytes":2048},"quotaInForce":%t}`, pods, inForce)
}

func revoked(inForce bool) string {
	return fmt.Sprintf(`{"image":"sha256:%s","inForce":%t,"comment":"a leak","revokedBy":"vera","revokedAt":"2026-12-23T01:00:00Z","applications":[{"tenant":"alpha","application":"web"}]}`, digest, inForce)
}

func TestAPauseWaitsForTheWorkFromBefore(t *testing.T) {
	p := fake(t, map[string][]answer{"PUT " + mode: {{200, modeIs("restricted", 2, ""), false}},
		"GET " + mode: {{200, modeIs("restricted", 2, ""), false}, {503, refusal(503, "dependency_unavailable"), false}, {200, modeIs("restricted", 0, inWay), false}}})
	code, out, _ := p.sanad(t, "", "admin", "restrict", "--comment", "a new database", "--watch")
	if code != worked || p.got[0].body != `{"comment":"a new database","mode":"restricted"}` {
		t.Fatalf("exit code %d after %+v", code, p.got)
	}
	for _, part := range []string{"by vera", "2 merges and 0 proposals", "nothing from before the pause", "Put the content of its last merge back."} {
		if strings.Count(out, part) != 1 && part != "by vera" {
			t.Errorf("%q is not once in:\n%s", part, out)
		}
	}
	if code, _, said := p.sanad(t, "", "admin", "restrict"); code != misused || !strings.Contains(said, "--comment is missing") {
		t.Errorf("without a reason: %d, %s", code, said)
	}
	p.answers["GET "+mode] = []answer{{200, modeIs("restricted", 1, ""), false}}
	if code, _, _ := p.sanad(t, "", "admin", "restrict", "--comment", "x", "--watch", "--timeout", "60ms"); code != stillOpen {
		t.Errorf("exit code %d when the time was over", code)
	}
}

func TestThePlatformStaysClosedWhileSomethingIsInTheWay(t *testing.T) {
	p := fake(t, map[string][]answer{"PUT " + mode: {{409, refusal(409, "write_mode_conflict"), false}, {200, modeIs("open", 0, ""), false}}})
	if code, _, said := p.sanad(t, "", "admin", "open", "--comment", "done"); code != conflicts || !strings.Contains(said, "Do something else.") {
		t.Errorf("exit code %d, %s", code, said)
	}
	if code, out, _ := p.sanad(t, "", "admin", "open", "--comment", "done"); code != worked || !strings.HasPrefix(out, "Open:") || p.got[1].body != `{"comment":"done","mode":"open"}` {
		t.Errorf("exit code %d, %s", code, out)
	}
}

func TestAQuotaIsWrittenLikeInTheFileOfATenant(t *testing.T) {
	all := func(alpha string) string {
		return `{"items":[{"name":"aaa","status":"Active","quota":{"pods":1,"cpuMillicores":100,"memoryMebibytes":128},"quotaInForce":true},` + alpha + `]}`
	}
	p := fake(t, map[string][]answer{"PUT " + quotas: {{200, alphaWith(7, false), false}},
		"GET /v1/admin/tenants": {{200, all(alphaWith(7, false)), false}, {200, all(alphaWith(9, true)), false}}})
	code, out, said := p.sanad(t, "", "admin", "quota", "alpha", "--pods", "7", "--cpu", "1.5", "--memory", "2Gi", "--watch", "--output", "json")
	if want := alphaWith(7, false) + "\n" + alphaWith(9, true) + "\n"; code != worked || out != want {
		t.Errorf("exit code %d, %s%s", code, out, said)
	}
	if len(p.got) != 3 || p.got[0].body != `{"pods":7,"cpuMillicores":1500,"memoryMebibytes":2048}` {
		t.Errorf("sent %+v", p.got) // a second PUT would undo what somebody else has set since
	}
	for _, wrong := range [][]string{{"--pods", "7", "--cpu", "1"}, {"--cpu", "1", "--memory", "1Gi"}, {"--pods", "7", "--cpu", "much", "--memory", "1Gi"}, {"--pods", "7", "--cpu", "1", "--memory", "1 GB"}} {
		if code, _, _ := p.sanad(t, "", append([]string{"admin", "quota", "alpha"}, wrong...)...); code != misused {
			t.Errorf("exit code %d for %v", code, wrong)
		}
	}
}

func TestARevocationHasToBeConfirmed(t *testing.T) {
	p := fake(t, map[string][]answer{"POST " + revoking: {{202, revoked(false), false}, {202, revoked(true), false}}})
	revoke := []string{"admin", "revoke", "localhost:5001/approved/demo@sha256:" + digest, "--comment", "a leak"}
	for _, typed := range []string{"", "yes\n", digest[:11] + "\n"} {
		if code, _, said := p.sanad(t, typed, revoke...); code != misused || !strings.Contains(said, "nothing was revoked") {
			t.Errorf("exit code %d after %q: %s", code, typed, said)
		}
	}
	if code, _, _ := p.sanad(t, "", append(revoke, "--output", "json")...); code != misused {
		t.Errorf("exit code %d for a script that confirms nothing", code)
	}
	for _, image := range []string{"localhost:5001/approved/demo:1", "sha256:1111"} {
		if code, _, said := p.sanad(t, "", "admin", "revoke", image, "--comment", "x"); code != misused || !strings.Contains(said, "digest") {
			t.Errorf("exit code %d for %s: %s", code, image, said)
		}
	}
	if len(p.got) != 0 {
		t.Fatalf("sent %+v", p.got)
	}
	code, out, _ := p.sanad(t, digest[:12]+"\n", append(revoke, "--watch")...)
	if code != worked || !strings.Contains(out, "within seconds") || !strings.Contains(out, "These apps need a release with another image: alpha/web") || len(p.got) != 2 ||
		p.got[0].body != `{"comment":"a leak","image":"localhost:5001/approved/demo@sha256:`+digest+`"}` {
		t.Errorf("exit code %d after %+v:\n%s", code, p.got, out)
	}
}

func TestTheListsOfAnAdministrator(t *testing.T) {
	p := fake(t, map[string][]answer{
		"GET " + mode:                   {{200, modeIs("open", 0, ""), false}},
		"GET /v1/admin/tenants":         {{200, `{"items":[` + alphaWith(7, false) + `]}`, false}},
		"POST /v1/admin/tenants":        {{202, `{"name":"gamma","status":"Provisioning","reason":"It waits for the command make tenant.","quota":{"pods":7,"cpuMillicores":1000,"memoryMebibytes":1024},"quotaInForce":true}`, false}},
		"GET " + revoking + "?limit=50": {{200, `{"items":[` + revoked(true) + `],"nextCursor":"n1"}`, false}},
		"GET /v1/admin/events?limit=2&since=2026-12-23T00%3A00%3A00Z": {{200, `{"items":[
			{"number":9,"kind":"tenant","change":"changed","tenant":"alpha","before":{"quotaPods":30},"after":{"quotaPods":7},"actor":"vera","occurredAt":"2026-12-23T01:00:00Z"},
			{"number":8,"kind":"role","change":"added","tenant":"alpha","person":"dana","before":{},"after":{"role":"developer"},"actor":"operator","occurredAt":"2026-12-23T01:00:00Z"}]}`, false}},
	})
	for _, test := range []struct {
		says []string
		args []string
	}{
		{[]string{"Open: the platform takes new requests.", "a new database"}, []string{"admin", "status"}},
		{[]string{"alpha", "not yet"}, []string{"admin", "tenants"}},
		{[]string{"gamma is Provisioning", "It waits for the command make tenant."}, []string{"admin", "add-tenant", "gamma", "--pods", "7", "--cpu", "1", "--memory", "1Gi"}},
		{[]string{"sha256:" + digest, "alpha/web", "--cursor n1"}, []string{"admin", "revocations"}},
		{[]string{"quotaPods 30 -> 7", "role added", "role developer", "operator"}, []string{"admin", "changes", "--limit", "2", "--since", "2026-12-23T00:00:00Z"}},
	} {
		code, out, said := p.sanad(t, "", test.args...)
		for _, part := range test.says {
			if code != worked || !strings.Contains(out, part) {
				t.Errorf("%v: exit code %d, and %q is missing in\n%s%s", test.args, code, part, out, said)
			}
		}
	}
}

// docs/cli.md is what people and scripts rely on.
func TestTheReferenceIsComplete(t *testing.T) {
	text, err := os.ReadFile("../../docs/cli.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, known := range commands {
		if !bytes.Contains(text, []byte("| `sanad "+known.name+"` |")) {
			t.Errorf("sanad %s is missing", known.name)
		}
	}
	if lines := bytes.Count(text, []byte("\n| `sanad ")); lines != len(commands) {
		t.Errorf("the table has %d commands, and the program %d", lines, len(commands))
	}
	var documented []int
	for _, row := range regexp.MustCompile(`(?m)^\| (\d+) \|`).FindAllSubmatch(text, -1) {
		code, _ := strconv.Atoi(string(row[1]))
		documented = append(documented, code)
	}
	if want := []int{worked, unexpected, misused, notAllowed, missing, refused, conflicts, unavailable, unsuccessful, stillOpen, interrupted}; !slices.Equal(documented, want) {
		t.Errorf("the documented exit codes are %v, and the real ones %v", documented, want)
	}
}

// --- signing in ------------------------------------------------------------------

// provider is an identity provider that signs everybody in as dana.
type provider struct {
	*httptest.Server
	lifetime         time.Duration
	refuses          string           // the error for every request for a token
	change           func(url.Values) // what the browser brings back
	nonce, challenge string
	tokens           int
	revoked          []string
}

func signs(t *testing.T) *provider {
	p, issuer := &provider{lifetime: 5 * time.Minute, change: func(url.Values) {}}, identitytest.New(t)
	routes := http.NewServeMux()
	p.Server = httptest.NewServer(routes)
	t.Cleanup(p.Close)
	reply := func(w http.ResponseWriter, status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.MarshalWrite(w, body)
	}
	routes.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 200, map[string]any{"issuer": p.URL, "authorization_endpoint": p.URL + "/auth", "token_endpoint": p.URL + "/token",
			"jwks_uri": issuer.URL + "/keys", "revocation_endpoint": p.URL + "/revoke"})
	})
	routes.HandleFunc("GET /auth", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		p.nonce, p.challenge = q.Get("nonce"), q.Get("code_challenge")
		back := url.Values{"state": {q.Get("state")}, "code": {"the-code"}, "iss": {p.URL}}
		p.change(back)
		http.Redirect(w, r, q.Get("redirect_uri")+"?"+back.Encode(), http.StatusFound)
	})
	routes.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		first := r.PostFormValue("grant_type") == "authorization_code"
		if p.refuses != "" || first && (r.PostFormValue("code") != "the-code" || oauth2.S256ChallengeFromVerifier(r.PostFormValue("code_verifier")) != p.challenge) {
			reply(w, 400, map[string]string{"error": or(p.refuses, "invalid_request")})
			return
		}
		p.tokens++
		written := identitytest.Sign(t, jose.RS256, issuer.Key, nil, issuer.Claims(map[string]any{"iss": p.URL, "aud": clientID, "nonce": p.nonce, "preferred_username": "dana"}))
		reply(w, 200, map[string]any{"access_token": fmt.Sprint("access-", p.tokens), "refresh_token": fmt.Sprint("refresh-", p.tokens), "token_type": "Bearer",
			"expires_in": int(p.lifetime.Seconds()), "id_token": written})
	})
	routes.HandleFunc("POST /revoke", func(_ http.ResponseWriter, r *http.Request) { p.revoked = append(p.revoked, r.PostFormValue("token")) })
	return p
}

// person runs sanad with a folder and a browser of their own.
type person struct {
	folder  string
	at      *provider
	browser func(address string) error
}

func (p *person) sanad(t *testing.T, args ...string) (code int, out, err string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	env := Env{In: strings.NewReader(""), Out: &stdout, Err: &stderr, Folder: p.folder, HTTP: http.DefaultClient, Getenv: func(string) string { return "" }, Browse: p.browser, Patience: time.Second}
	code = Run(t.Context(), env, args)
	if text := stdout.String() + stderr.String(); strings.Contains(text, "access-") || strings.Contains(text, "refresh-") {
		t.Errorf("a token is in the output: %s", text)
	}
	return code, stdout.String(), stderr.String()
}

// visit is a browser. Like a real one, it works beside the program that has opened it.
func visit(address string) error {
	go func() {
		if answer, err := http.Get(address); err == nil {
			_ = answer.Body.Close()
		}
	}()
	return nil
}

func TestASessionFromItsBeginningToItsEnd(t *testing.T) {
	idp := signs(t)
	idp.lifetime = 20 * time.Second // too short for the next command, so it has to be renewed
	api := fake(t, map[string][]answer{"GET /v1/tenants": {{200, `{"items":[{"name":"alpha","roles":["developer","maintainer"]}]}`, false}}})
	dana := &person{filepath.Join(t.TempDir(), "sanad"), idp, visit}
	if code, _, err := dana.sanad(t, "auth", "status"); code != notAllowed || !strings.Contains(err, "sanad auth login") {
		t.Errorf("before the sign-in: exit code %d: %s", code, err)
	}
	code, out, err := dana.sanad(t, "auth", "login", "--issuer", idp.URL, "--api", api.URL+"/")
	if code != worked || !strings.Contains(out, "Signed in as dana at "+api.URL) || !strings.Contains(out, "alpha: developer, maintainer") {
		t.Fatalf("exit code %d: %s %s", code, out, err)
	}
	info, e := os.Stat(filepath.Join(dana.folder, "session.json"))
	if e != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("others can read the session: %v %v", info, e)
	}
	if code, _, _ := dana.sanad(t, "tenant", "list"); code != worked {
		t.Errorf("exit code %d", code)
	}
	if last := api.got[len(api.got)-1]; last.token != "Bearer access-3" || idp.tokens != 3 { // the sign-in and one renewal for each request
		t.Errorf("the token was not renewed: %+v, %d", last, idp.tokens)
	}
	if left, _ := os.ReadDir(dana.folder); len(left) != 1 {
		t.Errorf("files are left over: %v", left)
	}

	idp.refuses = "invalid_grant"
	if code, out, _ := dana.sanad(t, "tenant", "list", "--output=json"); code != notAllowed || !strings.Contains(out, `"code":"unauthenticated"`) {
		t.Errorf("after the end of the session: exit code %d: %s", code, out)
	}
	idp.refuses = "temporarily_unavailable"
	if code, _, err := dana.sanad(t, "tenant", "list"); code != unavailable || !strings.Contains(err, "The identity provider does not answer") {
		t.Errorf("without an identity provider: exit code %d: %s", code, err)
	}
	if code, _, err := dana.sanad(t, "auth", "logout"); code != worked || !slices.Equal(idp.revoked, []string{"refresh-3"}) {
		t.Errorf("exit code %d, ended %v: %s", code, idp.revoked, err)
	}
	if code, _, _ := dana.sanad(t, "auth", "logout"); code != worked {
		t.Errorf("a second sign-out ends with %d", code)
	}
	if code, _, _ := dana.sanad(t, "tenant", "list"); code != notAllowed {
		t.Errorf("after the sign-out: exit code %d", code)
	}
}

func TestASignInThatIsNotRight(t *testing.T) {
	for _, c := range []struct {
		name    string
		change  func(url.Values)
		refuses string
		says    string
	}{
		{"the person says no", func(v url.Values) { v.Del("code"); v.Set("error", "access_denied") }, "", "access_denied"},
		{"another provider answers", func(v url.Values) { v.Set("iss", "http://elsewhere") }, "", "did not work"},
		{"the code is wrong", func(v url.Values) { v.Set("code", "another") }, "", "did not work"},
		{"no code", func(v url.Values) { v.Del("code") }, "", "did not work"},
		{"the code was used before", func(url.Values) {}, "invalid_grant", "invalid_grant"},
	} {
		t.Run(c.name, func(t *testing.T) {
			idp := signs(t)
			idp.change, idp.refuses = c.change, c.refuses
			dana := &person{t.TempDir(), idp, visit}
			code, _, err := dana.sanad(t, "auth", "login", "--issuer", idp.URL)
			if _, e := os.Stat(filepath.Join(dana.folder, "session.json")); code != notAllowed || !strings.Contains(err, c.says) || e == nil {
				t.Errorf("exit code %d, session %v: %s", code, e == nil, err)
			}
		})
	}
	t.Run("the identity token is for another sign-in", func(t *testing.T) {
		idp := signs(t)
		idp.change = func(url.Values) { idp.nonce = "another" }
		if code, _, err := (&person{t.TempDir(), idp, visit}).sanad(t, "auth", "login", "--issuer", idp.URL); code != notAllowed {
			t.Errorf("exit code %d: %s", code, err)
		}
	})
	t.Run("a stranger finds the port first", func(t *testing.T) {
		idp, api := signs(t), fake(t, map[string][]answer{"GET /v1/tenants": {{200, `{"items":[]}`, false}}})
		browser := func(address string) error {
			to, _ := url.Parse(address)
			go func() {
				for _, tries := range []string{"/callback?state=guess&code=mine", "/callback?code=mine", "/?" + to.Query().Encode()} {
					answer, err := http.Get(strings.TrimSuffix(to.Query().Get("redirect_uri"), "/callback") + tries)
					if err != nil || answer.StatusCode != http.StatusNotFound {
						t.Errorf("%s got %v, %v", tries, answer, err)
					}
				}
				_ = visit(address)
			}()
			return nil
		}
		if code, _, err := (&person{t.TempDir(), idp, browser}).sanad(t, "auth", "login", "--issuer", idp.URL, "--api", api.URL); code != worked {
			t.Errorf("exit code %d: %s", code, err)
		}
	})
	t.Run("nobody comes", func(t *testing.T) {
		idp := signs(t)
		code, _, err := (&person{t.TempDir(), idp, nil}).sanad(t, "auth", "login", "--issuer", idp.URL, "--no-browser", "--timeout=300ms")
		if code != notAllowed || !strings.Contains(err, idp.URL+"/auth?") || !strings.Contains(err, "Nobody has signed in") {
			t.Errorf("exit code %d: %s", code, err)
		}
	})
	t.Run("no identity provider", func(t *testing.T) {
		if code, _, _ := (&person{t.TempDir(), nil, visit}).sanad(t, "auth", "login", "--issuer", "http://127.0.0.1:9"); code != unavailable {
			t.Errorf("exit code %d", code)
		}
	})
}
