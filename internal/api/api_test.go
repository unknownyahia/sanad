package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"sanad.internal/internal/api"
	"sanad.internal/internal/identity/identitytest"
	"sanad.internal/internal/journal"
	"sanad.internal/internal/journal/journaltest"
)

const registry = "localhost:5001/approved/"

// platform is the API with a real journal, two tenants, and an issuer that can do everything.
type platform struct {
	t           testing.TB
	lab         *journaltest.Lab
	issuer      *identitytest.Issuer
	server      *httptest.Server
	doc         *document
	seen        map[string]map[string]bool // problem codes and statuses by route
	alpha, beta journaltest.Tenant
	dropNext    atomic.Bool // the next answer gets lost after the API has done its work
}

func start(t testing.TB, change ...func(*api.Config)) *platform {
	t.Helper()
	p := &platform{t: t, lab: journaltest.New(t), issuer: identitytest.New(t), doc: readContract(t), seen: map[string]map[string]bool{}}
	p.alpha, p.beta = p.lab.Tenant("alpha"), p.lab.Tenant("beta")
	p.serve(change...)
	return p
}

// serve starts the API, or starts it again with another configuration.
func (p *platform) serve(change ...func(*api.Config)) {
	p.t.Helper()
	config := api.Config{Journal: p.lab.API, Identity: p.issuer.Checker(), Registry: registry, Policy: strings.Repeat("c", 40), Forge: "http://forge.test/"}
	for _, f := range change {
		f(&config)
	}
	handler, err := api.New(config)
	if err != nil {
		p.t.Fatal(err)
	}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p.dropNext.CompareAndSwap(true, false) {
			handler.ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler) // cuts the connection
		}
		handler.ServeHTTP(w, r)
	}))
	p.t.Cleanup(p.server.Close)
}

// person signs somebody in. The principal gets the roles, written as "alpha:developer".
type person struct {
	p     *platform
	id    string
	token string
}

func (p *platform) person(name string, roles ...string) person {
	p.t.Helper()
	subject := name + "-" + p.lab.Name
	id := journaltest.One[string](p.lab, `INSERT INTO platform.principals (issuer, subject, name) VALUES ($1, $2, $3) RETURNING id::text`, p.issuer.URL, subject, name)
	for _, role := range roles {
		tenant, role, _ := strings.Cut(role, ":")
		map[string]journaltest.Tenant{"alpha": p.alpha, "beta": p.beta}[tenant].Member(id, role)
	}
	return person{p, id, p.issuer.Token(p.t, subject, name)}
}

type answer struct {
	Status int
	Header http.Header
	Body   map[string]any
	Raw    []byte
}

func (a answer) text(name string) string { s, _ := a.Body[name].(string); return s }

// send makes one call. Every answer is compared with the contract on the way.
func (w person) send(method, path string, body any, header ...string) (answer, error) {
	var content io.Reader
	if body != nil {
		text, isText := body.(string)
		if !isText {
			encoded, err := json.Marshal(body)
			if err != nil {
				return answer{}, err
			}
			text = string(encoded)
		}
		content = strings.NewReader(text)
	}
	r, err := http.NewRequestWithContext(w.p.t.Context(), method, w.p.server.URL+path, content)
	if err != nil {
		return answer{}, err
	}
	r.Header.Set("Content-Type", "application/json")
	if w.token != "" {
		r.Header.Set("Authorization", "Bearer "+w.token)
	}
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
		if header[i+1] == "" {
			r.Header.Del(header[i])
		}
	}
	way := w.p.doc.client(w.p.t)
	way.seen = func(route string, status int, body []byte) {
		var problem struct{ Code string }
		_ = json.Unmarshal(body, &problem)
		if w.p.seen[route] == nil {
			w.p.seen[route] = map[string]bool{}
		}
		w.p.seen[route][strings.TrimSpace(fmt.Sprint(status, " ", problem.Code))] = true
	}
	result, err := (&http.Client{Transport: way}).Do(r)
	if err != nil {
		return answer{}, err
	}
	defer result.Body.Close()
	raw, err := io.ReadAll(result.Body)
	if err != nil {
		return answer{}, err
	}
	out := answer{Status: result.StatusCode, Header: result.Header, Raw: raw}
	_ = json.Unmarshal(raw, &out.Body)
	if out.Body["violations"] != nil && bytes.ContainsRune(raw, '^') {
		w.p.t.Errorf("%s %s explains a mistake with a pattern: %s", method, path, raw)
	}
	return out, nil
}

func (w person) must(method, path string, body any, want string, header ...string) answer {
	w.p.t.Helper()
	got, err := w.send(method, path, body, header...)
	if err != nil {
		w.p.t.Fatalf("%s %s: %v", method, path, err)
	}
	if is := strings.TrimSpace(fmt.Sprint(got.Status, " ", got.text("code"))); is != want {
		w.p.t.Fatalf("%s %s answered %s, want %s\n%s", method, path, is, want, got.Raw)
	}
	return got
}

// request sends something that starts an operation, with a new key.
func (w person) request(path string, body any, want string, header ...string) answer {
	w.p.t.Helper()
	return w.must("POST", path, body, want, append([]string{"Recovery-Epoch", journaltest.Epoch, "Idempotency-Key", journaltest.Key(time.Now())}, header...)...)
}

func spec(changes ...any) map[string]any {
	out := map[string]any{"image": registry + "fixture@sha256:" + strings.Repeat("1", 64), "port": 8080,
		"resources": map[string]any{"requests": map[string]any{"cpu": "0.1", "memory": "64Mi"}, "limits": map[string]any{"cpu": "500m", "memory": "128Mi"}}}
	for i := 0; i < len(changes); i += 2 {
		out[changes[i].(string)] = changes[i+1]
	}
	return out
}

func app(name string, changes ...any) map[string]any {
	return map[string]any{"name": name, "spec": spec(changes...)}
}

const someUUID = "11111111-1111-4111-8111-111111111111"

func someQuota(pods int) map[string]any {
	return map[string]any{"pods": pods, "cpuMillicores": 2000, "memoryMebibytes": 4096}
}

// calls is one valid call of every route that needs a signed-in person.
func calls(tenant, operation string) map[string]any {
	base, app := "/v1/tenants/"+tenant, "/v1/tenants/"+tenant+"/applications/web"
	release := "rel-" + someUUID
	return map[string]any{
		"GET /v1/platform": nil, "GET /v1/tenants": nil,
		"POST " + base + "/previews":                  map[string]any{"name": "web", "spec": spec()},
		"GET " + base + "/applications":               nil,
		"POST " + base + "/applications":              map[string]any{"name": "web", "spec": spec()},
		"GET " + app:                                  nil,
		"GET " + app + "/releases":                    nil,
		"POST " + app + "/changes":                    map[string]any{"baseRelease": release, "spec": spec()},
		"POST " + app + "/rollback":                   map[string]any{"baseRelease": release, "targetRelease": release},
		"POST " + app + "/decommission":               map[string]any{"baseRelease": release, "confirmName": "web"},
		"POST " + app + "/archive":                    map[string]any{"baseRelease": release, "confirmName": "web"},
		"GET " + base + "/operations":                 nil,
		"GET /v1/operations/" + operation:             nil,
		"POST /v1/operations/" + operation + "/close": map[string]any{"comment": "no longer needed"},
		"GET " + base + "/audit":                      nil,

		"GET /v1/admin/tenants": nil, "GET /v1/admin/write-mode": nil, "GET /v1/admin/revocations": nil, "GET /v1/admin/events": nil,
		"POST /v1/admin/tenants":                     map[string]any{"name": "gamma", "quota": someQuota(10)},
		"PUT /v1/admin/tenants/" + tenant + "/quota": someQuota(10),
		"PUT /v1/admin/write-mode":                   map[string]any{"mode": "open", "comment": "it was open before"},
		"POST /v1/admin/revocations":                 map[string]any{"image": "sha256:" + strings.Repeat("e", 64), "comment": "a leak"},
	}
}

func TestEveryRouteOfTheContractExists(t *testing.T) {
	p := start(t)
	d := p.doc.client(t)
	tried := map[string]bool{}
	for call := range calls("alpha", someUUID) {
		method, path, _ := strings.Cut(call, " ")
		r, _ := http.NewRequest(method, p.server.URL+path, nil)
		_, route := d.routes.Handler(r)
		tried[route] = true
	}
	for route, o := range d.all {
		if o.Security == nil && !tried[route] {
			t.Errorf("the tests never call %s", route)
		}
	}
	nobody := person{p: p}
	nobody.must("GET", "/healthz", nil, "200")
	nobody.must("GET", "/readyz", nil, "200")
}

func TestOnlyAValidAccessTokenGetsIn(t *testing.T) {
	p := start(t)
	i, access := p.issuer, map[string]any{"typ": "at+jwt"}
	other := identitytest.New(t)
	dana := p.person("dana", "alpha:developer", "alpha:maintainer", "alpha:auditor")
	subject := map[string]any{"sub": "dana-" + p.lab.Name}
	with := func(claims map[string]any) map[string]any { maps.Copy(claims, subject); return i.Claims(claims) }
	tokens := map[string]string{
		"no token at all":      "",
		"expired":              identitytest.Sign(t, jose.RS256, i.Key, access, with(map[string]any{"exp": time.Now().Add(-time.Second).Unix()})),
		"for another audience": identitytest.Sign(t, jose.RS256, i.Key, access, with(map[string]any{"aud": "account"})),
		"an ID token":          identitytest.Sign(t, jose.RS256, i.Key, map[string]any{"typ": "JWT"}, with(map[string]any{})),
		"of another issuer":    identitytest.Sign(t, jose.RS256, other.Key, access, with(map[string]any{"iss": other.URL})),
		"with a false key":     identitytest.Sign(t, jose.RS256, other.Key, access, with(map[string]any{})),
		"no token but a text":  "secret",
	}
	before := journaltest.One[int](p.lab, `SELECT count(*) FROM platform.principals`)
	op := dana.request("/v1/tenants/alpha/applications", app("first"), "202").text("id")
	for name, token := range tokens {
		for call, body := range calls("alpha", op) {
			method, path, _ := strings.Cut(call, " ")
			got := person{p, "", token}.must(method, path, body, "401 unauthenticated", "Recovery-Epoch", journaltest.Epoch, "Idempotency-Key", journaltest.Key(time.Now()))
			if !strings.HasPrefix(got.Header.Get("WWW-Authenticate"), "Bearer") {
				t.Errorf("%s, %s: the answer does not name the scheme", name, call)
			}
			if token != "" && bytes.Contains(got.Raw, []byte(token)) {
				t.Errorf("%s, %s: the answer repeats the token", name, call)
			}
		}
	}
	if n := journaltest.One[int](p.lab, `SELECT count(*) FROM platform.operations`); n != 1 {
		t.Errorf("a refused token started %d operations", n-1)
	}
	if n := journaltest.One[int](p.lab, `SELECT count(*) FROM platform.principals`); n != before {
		t.Errorf("a refused token created %d principals", n-before)
	}
	// Somebody with a valid token whom nobody knows yet can sign in, and sees nothing.
	stranger := person{p, "", p.issuer.Token(t, "stranger", "Stranger")}
	if got := stranger.must("GET", "/v1/tenants", nil, "200"); len(got.Body["items"].([]any)) != 0 {
		t.Errorf("a stranger sees %s", got.Raw)
	}
	stranger.must("GET", "/v1/tenants/alpha/applications", nil, "404 not_found")
}

// The answer for another tenant is the same as for one that does not exist.
func TestTheOtherTenantCannotBeSeen(t *testing.T) {
	p := start(t)
	all := []string{"alpha:developer", "alpha:maintainer", "alpha:auditor"}
	dana, bob := p.person("dana", all...), p.person("bob", "beta:developer")
	op := bob.request("/v1/tenants/beta/applications", app("web"), "202").text("id")
	comparable := func(a answer) string {
		delete(a.Body, "correlationId")
		text, _ := json.Marshal(a.Body)
		return fmt.Sprint(a.Status, string(text))
	}
	header := []string{"Recovery-Epoch", journaltest.Epoch, "Idempotency-Key", journaltest.Key(time.Now())}
	tried := 0
	for _, unknown := range []string{"/previews", "/applications", "/applications/web", "/applications/web/releases", "/applications/web/changes",
		"/applications/web/rollback", "/applications/web/decommission", "/applications/web/archive", "/operations", "/audit"} {
		for call, body := range calls("beta", op) {
			method, path, _ := strings.Cut(call, " ")
			if path != "/v1/tenants/beta"+unknown {
				continue
			}
			tried++
			real := comparable(dana.must(method, path, body, "404 not_found", header...))
			fake := comparable(dana.must(method, strings.Replace(path, "beta", "gamma", 1), body, "404 not_found", header...))
			if real != fake {
				t.Errorf("%s shows that the tenant exists:\n%s\n%s", call, real, fake)
			}
		}
	}
	if tried != 11 {
		t.Errorf("tried %d calls, not 11", tried)
	}
	for _, call := range []struct {
		method, end string
		body        any
	}{{"GET", "", nil}, {"POST", "/close", map[string]any{"comment": "x"}}} {
		real := comparable(dana.must(call.method, "/v1/operations/"+op+call.end, call.body, "404 not_found"))
		fake := comparable(dana.must(call.method, "/v1/operations/"+someUUID+call.end, call.body, "404 not_found"))
		if real != fake {
			t.Errorf("the answer shows that the operation exists:\n%s\n%s", real, fake)
		}
	}
	if got := dana.must("GET", "/v1/tenants", nil, "200"); bytes.Contains(got.Raw, []byte("beta")) {
		t.Errorf("dana sees the other tenant: %s", got.Raw)
	}
	// A role that is taken away counts from the next request on.
	dana.must("GET", "/v1/tenants/alpha/applications", nil, "200")
	p.lab.Exec(`DELETE FROM platform.memberships WHERE principal_id = $1::uuid`, dana.id)
	dana.must("GET", "/v1/tenants/alpha/applications", nil, "404 not_found")
}

func TestEachRoleMayDoItsPart(t *testing.T) {
	p := start(t)
	people := map[string]person{}
	for _, role := range []string{"developer", "maintainer", "auditor"} {
		people[role] = p.person(role, "alpha:"+role)
	}
	op := people["developer"].request("/v1/tenants/alpha/applications", app("other"), "202").text("id")
	forbidden := map[string][]string{ // who may not
		"/previews": {"auditor"}, "/applications": {"maintainer", "auditor"}, "/applications/web/changes": {"maintainer", "auditor"},
		"/applications/web/rollback": {"maintainer", "auditor"}, "/applications/web/decommission": {"developer", "auditor"},
		"/applications/web/archive": {"developer", "auditor"}, "/audit": {"developer"},
	}
	for call, body := range calls("alpha", op) {
		method, path, _ := strings.Cut(call, " ")
		part := strings.TrimPrefix(path, "/v1/tenants/alpha")
		if method == "GET" && part == "/applications" || strings.HasSuffix(path, "/close") || strings.HasPrefix(path, "/v1/admin/") {
			continue
		}
		for role, who := range people {
			got, err := who.send(method, path, body, "Recovery-Epoch", journaltest.Epoch, "Idempotency-Key", journaltest.Key(time.Now()))
			if err != nil {
				t.Fatal(err)
			}
			if want := slices.Contains(forbidden[part], role); want != (got.text("code") == "forbidden") {
				t.Errorf("%s as %s: %d %s", call, role, got.Status, got.Raw)
			}
		}
	}
}

func TestALostAnswerAndARetryGiveTheSameOperation(t *testing.T) {
	p := start(t)
	dana := p.person("dana", "alpha:developer")
	key := []string{"Recovery-Epoch", journaltest.Epoch, "Idempotency-Key", journaltest.Key(time.Now())}
	p.dropNext.Store(true)
	if got, err := dana.send("POST", "/v1/tenants/alpha/applications", app("web"), key...); err == nil {
		t.Fatalf("the answer was not lost: %d %s", got.Status, got.Raw)
	}
	stored := journaltest.One[string](p.lab, `SELECT id::text FROM platform.operations`)
	got := dana.must("POST", "/v1/tenants/alpha/applications", app("web"), "200", key...)
	if got.text("id") != stored || got.Header.Get("Location") != "/v1/operations/"+stored {
		t.Errorf("the retry gives %s at %s, and the journal holds %s", got.text("id"), got.Header.Get("Location"), stored)
	}
	// Another spelling of the same request is the same intent.
	same := app("web", "port", 8080, "exposure", "internal", "scaling", map[string]any{"replicas": 2})
	same["spec"].(map[string]any)["resources"].(map[string]any)["requests"].(map[string]any)["cpu"] = "100m"
	if again := dana.must("POST", "/v1/tenants/alpha/applications", same, "200", key...); again.text("id") != stored {
		t.Errorf("the other spelling gives %s", again.text("id"))
	}
	other := dana.must("POST", "/v1/tenants/alpha/applications", app("web", "port", 9090), "409 idempotency_conflict", key...)
	if other.text("operationId") != stored {
		t.Errorf("the conflict names %s", other.text("operationId"))
	}
	if n := journaltest.One[int](p.lab, `SELECT count(*) FROM platform.operations`); n != 1 {
		t.Errorf("there are %d operations", n)
	}
	// A replay is an answer about the past. So it comes in every mode, and also if the rules have changed.
	p.lab.Exec(`UPDATE platform.platform_state SET write_mode = 'restricted'`)
	if again := dana.must("POST", "/v1/tenants/alpha/applications", app("web"), "200", key...); again.text("id") != stored {
		t.Errorf("in restricted mode the retry gives %s", again.text("id"))
	}
	p.serve(func(c *api.Config) { c.Registry = "registry.test/other/" })
	if again := dana.must("POST", "/v1/tenants/alpha/applications", app("web"), "200", key...); again.text("id") != stored {
		t.Errorf("with other rules the retry gives %s", again.text("id"))
	}
	p.lab.Exec(`UPDATE platform.platform_state SET write_mode = 'open'`)
	dana.request("/v1/tenants/alpha/applications", app("new"), "422 policy_denied")
}

func TestWhatIsWrongWithARequestIsNamed(t *testing.T) {
	p := start(t)
	dana := p.person("dana", "alpha:developer", "alpha:maintainer")
	fields := func(a answer) string {
		var out []string
		found, _ := a.Body["violations"].([]any)
		for _, v := range found {
			out = append(out, v.(map[string]any)["field"].(string))
		}
		slices.Sort(out)
		return strings.Join(out, " ")
	}
	const create = "/v1/tenants/alpha/applications"
	limits := map[string]any{"requests": map[string]any{"cpu": "1", "memory": "64Mi"}, "limits": map[string]any{"cpu": "500m", "memory": "0.5Ki"}}
	for _, c := range []struct {
		name   string
		body   any
		want   string
		fields string
	}{
		{"no JSON", "{", "400 invalid_request", ""},
		{"a name twice", `{"name": "web", "name": "other", "spec": {}}`, "400 invalid_request", ""},
		{"not an object", "[]", "400 invalid_request", ""},
		{"no spec", map[string]any{"name": "web"}, "400 invalid_request", "spec"},
		{"a bad name", app("Web"), "400 invalid_request", "name"},
		{"an unknown field beside the spec", map[string]any{"name": "web", "spec": spec(), "force": true}, "400 invalid_request", "force"},
		{"an unknown field in the spec", app("web", "replicas", 3), "422 invalid_spec", "spec.replicas"},
		{"several things", app("web", "port", 80, "exposure", "public", "health", map[string]any{"readinessPath": 7}), "422 invalid_spec", "spec.exposure spec.health.readinessPath spec.port"},
		{"a wrong form in several places", app("web", "port", 80, "image", registry+"fixture:latest", "health", map[string]any{"livenessPath": "health", "startupPath": "/a b"}), "422 invalid_spec", "spec.health.livenessPath spec.health.startupPath spec.image spec.port"},
		{"a port that is no whole number", app("web", "port", 8080.5), "422 invalid_spec", "spec.port"},
		{"a bad amount", app("web", "resources", map[string]any{"requests": map[string]any{"cpu": "1x", "memory": "64Mi"}, "limits": map[string]any{"cpu": "2", "memory": "64Mi"}}), "422 invalid_spec", "spec.resources.requests.cpu"},
		{"an amount below the smallest", app("web", "resources", limits), "422 invalid_spec", "spec.resources.limits.memory"},
		{"no digest", app("web", "image", registry+"fixture:latest"), "422 invalid_spec", "spec.image"},
		{"a path that is none", app("web", "health", map[string]any{"livenessPath": "health"}), "422 invalid_spec", "spec.health.livenessPath"},
		{"both modes", app("web", "scaling", map[string]any{"mode": "auto", "replicas": 2}), "422 invalid_spec", "spec.scaling"},
		{"a variable twice", app("web", "config", map[string]any{"nonSecret": map[string]any{"A": "1"}, "secretRefs": []any{map[string]any{"env": "A", "secret": "s", "key": "k"}}}), "422 invalid_spec", "spec.config.secretRefs"},
		{"a bad reference", app("web", "config", map[string]any{"secretRefs": []any{map[string]any{"env": "a", "secret": "s"}}}), "422 invalid_spec", "spec.config.secretRefs[0].env spec.config.secretRefs[0].key"},
		{"names that no Secret can have", app("web", "config", map[string]any{"secretRefs": []any{map[string]any{"env": "A", "secret": "My Secret", "key": "a/b"}}}), "422 invalid_spec", "spec.config.secretRefs[0].key spec.config.secretRefs[0].secret"},
		{"an image from elsewhere", app("web", "image", "docker.io/library/nginx@sha256:"+strings.Repeat("1", 64)), "422 policy_denied", "spec.image"},
		{"more than the quota", app("web", "scaling", map[string]any{"replicas": 20}), "422 policy_denied", "spec.resources"},
		{"too large", app("web", "config", map[string]any{"nonSecret": map[string]any{"A": strings.Repeat("x", 64<<10)}}), "413 request_too_large", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := fields(dana.request(create, c.body, c.want)); got != c.fields {
				t.Errorf("it names %q, want %q", got, c.fields)
			}
		})
	}
	ok := app("web")
	dana.request(create+"/web/rollback", map[string]any{"baseRelease": "rel-1", "targetRelease": "latest"}, "400 invalid_request")
	dana.request(create, ok, "415 unsupported_media_type", "Content-Type", "text/yaml")
	dana.request(create, ok, "400 invalid_request", "Recovery-Epoch", "")
	dana.request(create, ok, "400 invalid_request", "Idempotency-Key", "")
	dana.request(create, ok, "400 invalid_request", "Idempotency-Key", someUUID)
	dana.request(create, ok, "400 invalid_request", "Idempotency-Key", journaltest.Key(time.Now().Add(time.Hour)))
	dana.request(create, ok, "409 idempotency_expired", "Idempotency-Key", journaltest.Key(time.Now().Add(-8*24*time.Hour)))
	dana.request(create, ok, "409 recovery_reconciliation_required", "Recovery-Epoch", "2-"+strings.Repeat("b", 32))
	for _, path := range []string{"/v1/tenants/alpha/operations?limit=0", "/v1/tenants/alpha/operations?limit=101", "/v1/tenants/alpha/operations?limit=x",
		"/v1/tenants/alpha/operations?cursor=nonsense", "/v1/tenants/alpha/operations?open=perhaps", "/v1/tenants/alpha/operations?application=Web",
		"/v1/tenants/alpha/audit?since=yesterday", "/v1/tenants/alpha/applications?cursor=" + strings.Repeat("a", 600)} {
		dana.must("GET", path, nil, "400 invalid_request")
	}
	for _, path := range []string{"/v1/nothing", "/v1/tenants/Alpha/applications", "/v1/operations/x", "/v1/admin/nothing", "/v1/tenants/alpha/applications/none"} {
		dana.must("GET", path, nil, "404 not_found")
	}
	dana.must("DELETE", "/v1/tenants/alpha/applications/web", nil, "404 not_found")
	if n := journaltest.One[int](p.lab, `SELECT count(*) FROM platform.operations`); n != 0 {
		t.Errorf("a refused request started %d operations", n)
	}
	// Two requests for one app: the second one learns which operation is in the way.
	first := dana.request(create, ok, "202").text("id")
	if got := dana.request(create, ok, "409 app_operation_in_progress"); got.text("operationId") != first {
		t.Errorf("the conflict names %q", got.text("operationId"))
	}
	p.lab.Exec(`UPDATE platform.platform_state SET write_mode = 'restricted'`)
	dana.request(create, app("later"), "503 restricted_mode")
}

func TestAPreviewChangesNothing(t *testing.T) {
	p := start(t)
	dana := p.person("dana", "alpha:developer")
	got := dana.must("POST", "/v1/tenants/alpha/previews", app("web"), "200")
	normal := got.Body["normalizedSpec"].(map[string]any)
	if cpu := normal["resources"].(map[string]any)["requests"].(map[string]any)["cpu"]; cpu != "100m" || normal["scaling"].(map[string]any)["replicas"] != 2.0 {
		t.Errorf("the normal form is %v", normal)
	}
	if normal["lifecycle"] != nil || normal["release"] != nil {
		t.Error("the preview shows IDs that nobody has given out")
	}
	want := map[string]any{"pods": 3.0, "cpuMillicores": 300.0, "memoryMebibytes": 192.0, "withinQuota": true}
	if !maps.Equal(got.Body["requested"].(map[string]any), want) {
		t.Errorf("it asks for %v, want %v", got.Body["requested"], want)
	}
	// What breaks a rule is shown as well, because that is what a preview is for.
	bad := dana.must("POST", "/v1/tenants/alpha/previews", app("web", "image", "docker.io/library/nginx@sha256:"+strings.Repeat("1", 64)), "200")
	finding := bad.Body["findings"].([]any)[0].(map[string]any)
	if finding["field"] != "spec.image" || finding["blocking"] != true {
		t.Errorf("it finds %v", finding)
	}
	dana.must("POST", "/v1/tenants/alpha/previews", app("web", "port", 1), "422 invalid_spec")
	if n := journaltest.One[int](p.lab, `SELECT count(*) FROM platform.applications`); n != 0 {
		t.Errorf("a preview left %d apps behind", n)
	}
	// The fingerprint of the preview is the one that the operation gets.
	op := dana.request("/v1/tenants/alpha/applications", app("web"), "202").text("id")
	if stored := journaltest.One[string](p.lab, `SELECT spec_fingerprint FROM platform.operations WHERE id = $1::uuid`, op); stored != got.text("specFingerprint") {
		t.Errorf("the preview says %s and the operation %s", got.text("specFingerprint"), stored)
	}
}

// history brings an operation as far as the test needs it. The other processes do this.
func (p *platform) history(op string, to ...string) {
	p.t.Helper()
	ctx := p.t.Context()
	found, err := p.lab.API.Operation(ctx, op)
	if err != nil {
		p.t.Fatal(err)
	}
	step := func(moved bool, err error) {
		p.t.Helper()
		if err != nil || !moved {
			p.t.Fatalf("%s: %v, %v", to, moved, err)
		}
	}
	e := func(pairs ...any) journal.Evidence {
		out := journal.Evidence{}
		for i := 0; i < len(pairs); i += 2 {
			out[pairs[i].(string)] = pairs[i+1]
		}
		return out
	}
	tenant := map[string]journaltest.Tenant{"alpha": p.alpha, "beta": p.beta}[found.Tenant.Name]
	commit := strings.ReplaceAll(op, "-", "") + "00000000"
	for _, state := range to {
		switch state {
		case "PreparingChange":
			step(p.lab.GitWorker.Move(ctx, op, "Accepted", state, "", nil))
		case "AwaitingApproval":
			step(p.lab.GitWorker.Move(ctx, op, "PreparingChange", state, "awaiting_review", e("proposal_number", 7, "proposal_head", "h1")))
		case "Merging":
			result, err := p.lab.MergeService.StartMerge(ctx, op, "h1", "base", tenant.Maintainer, "p")
			step(result == "started", err)
		case "Approved":
			step(p.lab.MergeService.Move(ctx, op, "Merging", state, "", e("merge_commit", commit, "merge_tree", "t")))
		case "Syncing":
			step(p.lab.MergeService.Move(ctx, op, "Approved", state, "", e("ledger_commit", "l")))
		case "Progressing":
			step(p.lab.Observer.Move(ctx, op, "Syncing", state, "", e("argo_revision", commit)))
		case "Blocked":
			step(p.lab.Observer.Move(ctx, op, "Progressing", state, "not_healthy", nil))
		case "Failed":
			step(p.lab.Observer.Move(ctx, op, "Blocked", state, "rollout_deadline", e("argo_result", "Synced", "workload", "none")))
		case "Ready":
			step(p.lab.Observer.Move(ctx, op, "Progressing", state, "", e("argo_revision", commit, "app_uid", "u", "replica_set_uid", "r", "replicas", 2)))
		case "Deleted":
			step(p.lab.Observer.Move(ctx, op, "Progressing", state, "", e("argo_revision", commit, "app_uid", "u", "ledger_commit", "l")))
		case "Archived":
			revision, uid, err := p.lab.MergeService.Removal(ctx, found)
			if err != nil || revision != commit || uid != "u" {
				p.t.Errorf("the archive relies on %q and %q, %v", revision, uid, err)
			}
			step(p.lab.MergeService.Move(ctx, op, "Progressing", state, "", e("argo_revision", revision, "app_uid", uid, "ledger_commit", "l")))
		}
	}
}

var (
	merged = []string{"PreparingChange", "AwaitingApproval", "Merging", "Approved", "Syncing", "Progressing"}
	ready  = append(slices.Clone(merged), "Ready")
)

func TestARevokedImageIsRefusedAtOnce(t *testing.T) {
	p := start(t)
	dana := p.person("dana", "alpha:developer")
	const apps, web = "/v1/tenants/alpha/applications", "/v1/tenants/alpha/applications/web"
	old, next := strings.Repeat("1", 64), registry+"fixture@sha256:"+strings.Repeat("2", 64)
	a := dana.request(apps, app("web"), "202").text("id") // with the old image
	p.history(a, ready...)
	b := dana.request(web+"/changes", map[string]any{"baseRelease": "rel-" + a, "spec": spec("image", next)}, "202").text("id")
	p.history(b, ready...)
	eligible := func() any {
		return dana.must("GET", web+"/releases", nil, "200").Body["items"].([]any)[1].(map[string]any)["rollbackEligible"]
	}
	if eligible() != true {
		t.Error("the first release cannot be restored")
	}
	if added, err := p.lab.MergeService.NoteRevoked(t.Context(), []string{old}); err != nil || added != 1 {
		t.Fatal(added, err)
	}
	if eligible() != false {
		t.Error("a release with a revoked image is offered for a rollback")
	}
	for path, wanted := range map[string]struct {
		body map[string]any
		want string
	}{
		web + "/rollback": {map[string]any{"baseRelease": "rel-" + b, "targetRelease": "rel-" + a}, "422 rollback_ineligible"},
		web + "/changes":  {map[string]any{"baseRelease": "rel-" + b, "spec": spec("port", 9090)}, "422 policy_denied"},
		apps:              {app("other"), "422 policy_denied"},
	} {
		if got := dana.request(path, wanted.body, wanted.want); !strings.Contains(string(got.Raw), "this image was revoked") {
			t.Errorf("%s: %s", path, got.Raw)
		}
	}
	if got := dana.must("POST", "/v1/tenants/alpha/previews", app("web"), "200"); !strings.Contains(string(got.Raw), "this image was revoked") || !strings.Contains(string(got.Raw), `"blocking":true`) {
		t.Errorf("the preview says %s", got.Raw)
	}
	dana.request(web+"/changes", map[string]any{"baseRelease": "rel-" + b, "spec": spec("image", next, "port", 9090)}, "202")
}

func TestAnAppFromCreateToArchive(t *testing.T) {
	p := start(t)
	dana, mona := p.person("dana", "alpha:developer"), p.person("mona2", "alpha:maintainer", "alpha:auditor")
	const web = "/v1/tenants/alpha/applications/web"
	first := dana.request("/v1/tenants/alpha/applications", app("web"), "202")
	if first.text("state") != "Accepted" || first.Body["final"] != false || first.text("requestedBy") != "dana" || first.text("nextAction") == "" {
		t.Errorf("got %s", first.Raw)
	}
	a := first.text("id")
	// port is what the app has to be configured with, so that somebody can change it from there.
	port := func() any {
		t.Helper()
		got := dana.must("GET", web, nil, "200")
		spec, ok := got.Body["spec"].(map[string]any)
		if !ok {
			return nil
		}
		if spec["resources"].(map[string]any)["requests"].(map[string]any)["cpu"] != "100m" {
			t.Errorf("the configuration is not in its normal form: %s", got.Raw)
		}
		return spec["port"]
	}
	if got := dana.must("GET", web, nil, "200"); got.text("lifecycleState") != "pending" || got.Body["health"].(map[string]any)["status"] != "Unknown" || got.text("latestOperation") != a {
		t.Errorf("before the merge the app is %s", got.Raw)
	}
	if port() != nil {
		t.Error("an app that is not approved has a configuration already")
	}
	p.history(a, "PreparingChange", "AwaitingApproval")
	if got := dana.must("GET", "/v1/operations/"+a, nil, "200"); got.text("reviewUrl") != "http://forge.test/alpha/apps/pulls/7" || got.text("reason") != "awaiting_review" {
		t.Errorf("while it waits for review: %s", got.Raw)
	}
	p.history(a, "Merging", "Approved", "Syncing", "Progressing", "Ready")
	done := dana.must("GET", "/v1/operations/"+a, nil, "200")
	if done.Body["final"] != true || done.text("verifiedRevision") == "" || done.text("verifiedRevision") != done.text("mergeCommit") || done.text("reviewedBy") != "mona" ||
		len(done.Body["events"].([]any)) != 8 {
		t.Errorf("when it is ready: %s", done.Raw)
	}

	if got := port(); got != 8080.0 {
		t.Errorf("the port of the first release is %v", got)
	}
	if got := dana.must("GET", "/v1/tenants/alpha/applications", nil, "200"); strings.Contains(string(got.Raw), `"spec"`) {
		t.Errorf("the list has the configuration of every app: %s", got.Raw)
	}

	releaseA := "rel-" + a
	dana.request(web+"/changes", map[string]any{"baseRelease": "rel-" + someUUID, "spec": spec("port", 9090)}, "409 base_revision_conflict")
	b := dana.request(web+"/changes", map[string]any{"baseRelease": releaseA, "spec": spec("port", 9090)}, "202").text("id")
	p.history(b, append(slices.Clone(merged), "Blocked")...)
	if got := port(); got != 9090.0 {
		t.Errorf("the port after the change is %v, although the change is on main", got)
	}
	back := map[string]any{"baseRelease": "rel-" + b, "targetRelease": releaseA}
	if got := dana.request(web+"/rollback", back, "409 app_operation_in_progress"); got.text("operationId") != b {
		t.Errorf("the conflict names %s", got.text("operationId"))
	}
	dana.must("POST", "/v1/operations/"+b+"/close", map[string]any{"comment": "give up"}, "403 forbidden") // after the merge only a maintainer may
	closing := mona.must("POST", "/v1/operations/"+b+"/close", map[string]any{"comment": "give up"}, "202")
	if closing.text("reason") != "not_healthy" || closing.Body["final"] != false {
		t.Errorf("after closing: %s", closing.Raw)
	}
	p.history(b, "Failed")
	mona.must("POST", "/v1/operations/"+b+"/close", map[string]any{"comment": "again"}, "409 operation_closed")

	list := dana.must("GET", web+"/releases", nil, "200").Body["items"].([]any)
	if len(list) != 2 || list[0].(map[string]any)["id"] != "rel-"+b || list[0].(map[string]any)["rollbackEligible"] != false || list[1].(map[string]any)["rollbackEligible"] != true ||
		list[1].(map[string]any)["verifiedAt"] == nil {
		t.Errorf("the history is %v", list)
	}
	dana.request(web+"/rollback", map[string]any{"baseRelease": "rel-" + b, "targetRelease": "rel-" + b}, "422 rollback_ineligible")
	dana.request(web+"/rollback", map[string]any{"baseRelease": "rel-" + b, "targetRelease": "rel-" + someUUID}, "422 rollback_ineligible")
	c := dana.request(web+"/rollback", back, "202").text("id")
	if same := journaltest.One[bool](p.lab, `SELECT x.spec = y.spec AND x.spec_fingerprint = y.spec_fingerprint AND x.id <> y.id FROM platform.operations x, platform.operations y
		WHERE x.id = $1::uuid AND y.id = $2::uuid`, a, c); !same {
		t.Error("the rollback does not restore the same spec")
	}
	p.history(c, ready...)
	if got := port(); got != 8080.0 {
		t.Errorf("the port after the rollback is %v", got)
	}

	gone := func(base string) map[string]any { return map[string]any{"baseRelease": base, "confirmName": "web"} }
	mona.request(web+"/archive", gone("rel-"+c), "409 lifecycle_conflict")
	mona.request(web+"/decommission", map[string]any{"baseRelease": "rel-" + c, "confirmName": "wbe"}, "400 invalid_request")
	d := mona.request(web+"/decommission", gone("rel-"+c), "202").text("id")
	if state := journaltest.One[string](p.lab, `SELECT spec_fingerprint FROM platform.operations WHERE id = $1::uuid`, d); state == journaltest.One[string](p.lab, `SELECT spec_fingerprint FROM platform.operations WHERE id = $1::uuid`, c) {
		t.Error("the retired spec has the fingerprint of the active one")
	}
	p.history(d, append(slices.Clone(merged), "Deleted")...)
	dana.request("/v1/tenants/alpha/applications", app("web"), "409 lifecycle_conflict") // the name is reserved until the archive
	// The first archive merges, and ends before the app is archived. The second one starts from its merge.
	e := mona.request(web+"/archive", gone("rel-"+d), "202").text("id")
	p.history(e, append(slices.Clone(merged), "Blocked", "Failed")...)
	f := mona.request(web+"/archive", gone("rel-"+d), "202").text("id")
	for id, start := range map[string]string{e: "rel-" + d, f: "rel-" + e} {
		op, err := p.lab.API.Operation(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if proposed, err := op.Proposed(); err != nil || op.Base != "rel-"+d || proposed.BaseRelease != start {
			t.Errorf("the archive %s starts from %s, want %s, %v", id, proposed.BaseRelease, start, err)
		}
	}
	p.history(f, append(slices.Clone(merged), "Archived")...)
	if got := dana.must("GET", web, nil, "200"); got.text("lifecycleState") != "archived" || port() != 8080.0 { // the last one, for whoever wants it back
		t.Errorf("after the archive: %s", got.Raw)
	}
	if got := dana.must("GET", "/v1/tenants/alpha/applications", nil, "200"); len(got.Body["items"].([]any)) != 0 {
		t.Errorf("the archived app is still listed: %s", got.Raw)
	}
	dana.request(web+"/changes", map[string]any{"baseRelease": releaseA, "spec": spec()}, "404 not_found")
	dana.request("/v1/tenants/alpha/applications", app("web"), "202")

	// Everything is in the audit trail, in pages without a gap.
	var actors, seen []string
	for cursor := ""; ; {
		page := mona.must("GET", "/v1/tenants/alpha/audit?limit=7"+cursor, nil, "200")
		for _, item := range page.Body["items"].([]any) {
			event := item.(map[string]any)
			seen = append(seen, fmt.Sprint(event["operationId"], event["sequence"]))
			actors = append(actors, event["actor"].(string))
		}
		next := page.text("nextCursor")
		if next == "" {
			break
		}
		cursor = "&cursor=" + next
	}
	if want := journaltest.One[int](p.lab, `SELECT count(*) FROM platform.operation_events`); len(seen) != want || len(slices.Compact(slices.Sorted(slices.Values(seen)))) != want {
		t.Errorf("the audit trail shows %d events of %d", len(seen), want)
	}
	if !slices.Contains(actors, "dana") || !slices.Contains(actors, "merge-service") {
		t.Errorf("the actors are %v", slices.Compact(slices.Sorted(slices.Values(actors))))
	}
}

func TestClosingBeforeTheMerge(t *testing.T) {
	p := start(t)
	dana, eve, mona := p.person("dana", "alpha:developer"), p.person("eve", "alpha:developer"), p.person("mona2", "alpha:maintainer")
	comment := map[string]any{"comment": "wrong image"}
	mine := dana.request("/v1/tenants/alpha/applications", app("one"), "202").text("id")
	eve.must("POST", "/v1/operations/"+mine+"/close", comment, "403 forbidden") // another developer's request
	dana.must("POST", "/v1/operations/"+mine+"/close", map[string]any{"comment": ""}, "400 invalid_request")
	got := dana.must("POST", "/v1/operations/"+mine+"/close", comment, "200")
	if got.text("state") != "Cancelled" || got.text("reason") != "withdrawn" || got.Body["final"] != true {
		t.Errorf("got %s", got.Raw)
	}
	if said := journaltest.One[string](p.lab, `SELECT evidence ->> 'comment' FROM platform.operation_events WHERE operation_id = $1::uuid AND to_state = 'Cancelled'`, mine); said != "wrong image" {
		t.Errorf("the audit trail says %q", said)
	}
	other := dana.request("/v1/tenants/alpha/applications", app("two"), "202").text("id")
	p.history(other, "PreparingChange", "AwaitingApproval", "Merging")
	if got := dana.must("POST", "/v1/operations/"+other+"/close", comment, "409 merge_started"); got.Header.Get("Retry-After") == "" {
		t.Error("it does not say when to come back")
	}
	third := dana.request("/v1/tenants/alpha/applications", app("three"), "202").text("id")
	mona.must("POST", "/v1/operations/"+third+"/close", comment, "200")
	// A restored journal can lack a merge that main has, so nothing may be closed until the two are compared.
	fourth := dana.request("/v1/tenants/alpha/applications", app("four"), "202").text("id")
	p.lab.Exec(`UPDATE platform.platform_state SET write_mode = 'recovery'`)
	dana.must("POST", "/v1/operations/"+fourth+"/close", comment, "503 restricted_mode")
}

func TestListsComeInPages(t *testing.T) {
	p := start(t)
	dana := p.person("dana", "alpha:developer")
	var names, ids []string
	for i := range 5 {
		names = append(names, fmt.Sprintf("app-%d", i))
		ids = append(ids, dana.request("/v1/tenants/alpha/applications", app(names[i]), "202").text("id"))
	}
	read := func(path, field string) (out []string) {
		for cursor := ""; ; {
			page := dana.must("GET", path+cursor, nil, "200")
			for _, item := range page.Body["items"].([]any) {
				out = append(out, item.(map[string]any)[field].(string))
			}
			if page.text("nextCursor") == "" {
				return out
			}
			cursor = "&cursor=" + page.text("nextCursor")
		}
	}
	if got := read("/v1/tenants/alpha/applications?limit=2", "name"); !slices.Equal(got, names) {
		t.Errorf("the apps are %v", got)
	}
	slices.Reverse(ids)
	if got := read("/v1/tenants/alpha/operations?limit=2", "id"); !slices.Equal(got, ids) {
		t.Errorf("the operations are %v, want %v", got, ids)
	}
	dana.must("POST", "/v1/operations/"+ids[0]+"/close", map[string]any{"comment": "x"}, "200")
	if got := read("/v1/tenants/alpha/operations?limit=2&open=true", "id"); !slices.Equal(got, ids[1:]) {
		t.Errorf("the open operations are %v, want %v", got, ids[1:])
	}
	if got := read("/v1/tenants/alpha/operations?application=app-2", "application"); !slices.Equal(got, []string{"app-2"}) {
		t.Errorf("the operations of one app are %v", got)
	}
}

func TestADependencyThatIsAway(t *testing.T) {
	p := start(t)
	dana := p.person("dana", "alpha:developer")
	p.issuer.Down = true
	if got := dana.must("GET", "/v1/platform", nil, "503 dependency_unavailable"); got.Header.Get("Retry-After") == "" {
		t.Error("it does not say when to come back")
	}
	p.issuer.Down = false
	dana.must("GET", "/v1/platform", nil, "200")
	p.lab.Exec(`ALTER TABLE platform.memberships RENAME TO gone`) // something nobody expects
	got := dana.must("GET", "/v1/tenants", nil, "500 internal_error")
	if bytes.Contains(got.Raw, []byte("memberships")) || got.text("correlationId") == "" {
		t.Errorf("the answer is %s", got.Raw)
	}
	p.lab.Exec(`ALTER TABLE platform.gone RENAME TO memberships`)
	p.lab.API.Close()
	dana.must("GET", "/v1/tenants", nil, "503 dependency_unavailable")
	person{p: p}.must("GET", "/readyz", nil, "503")
	person{p: p}.must("GET", "/healthz", nil, "200")
}

func TestNobodyCanTakeAllOfTheAPI(t *testing.T) {
	p := start(t, func(c *api.Config) { c.PerSecond, c.Burst = 1, 5 })
	dana, bob := p.person("dana", "alpha:developer"), p.person("bob", "beta:developer")
	var last answer
	for range 50 {
		var err error
		if last, err = dana.send("GET", "/v1/platform", nil); err != nil {
			t.Fatal(err)
		} else if last.Status != 200 {
			break
		}
	}
	if last.text("code") != "throttled" || last.Header.Get("Retry-After") == "" {
		t.Errorf("after 50 calls: %d %s", last.Status, last.Raw)
	}
	bob.must("GET", "/v1/platform", nil, "200")

	// Nor can several people of one tenant, each within their own allowance.
	refused := 0
	for _, name := range []string{"eva", "finn", "gina", "hugo", "ines"} {
		one := p.person(name, "alpha:developer")
		for range 4 {
			got, err := one.send("GET", "/v1/tenants/alpha/applications", nil)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != 200 {
				refused++
				if got.text("code") != "throttled" || !strings.Contains(got.text("detail"), "this tenant together") {
					t.Errorf("%s: %s", name, got.Raw)
				}
			}
		}
	}
	if refused == 0 || refused > 5 {
		t.Errorf("%d of 20 requests of five people were refused, and 15 are allowed", refused)
	}
	bob.must("GET", "/v1/tenants/beta/applications", nil, "200")
}

func TestATenantCannotFillTheQueue(t *testing.T) {
	p := start(t, func(c *api.Config) { c.MostOpen = 3 })
	dana, bob := p.person("dana", "alpha:developer"), p.person("bob", "beta:developer")
	const apps = "/v1/tenants/alpha/applications"
	var ids []string
	for _, name := range []string{"one", "two", "three"} {
		ids = append(ids, dana.request(apps, app(name), "202").text("id"))
	}
	got := dana.request(apps, app("four"), "429 throttled")
	if got.Header.Get("Retry-After") != "30" || !strings.Contains(got.text("detail"), "3 requests of this tenant are open") {
		t.Errorf("Retry-After is %q, and the answer %s", got.Header.Get("Retry-After"), got.Raw)
	}
	bob.request("/v1/tenants/beta/applications", app("one"), "202")
	dana.must("POST", "/v1/operations/"+ids[1]+"/close", map[string]any{"comment": "not needed"}, "200")
	dana.request(apps, app("four"), "202")
}
