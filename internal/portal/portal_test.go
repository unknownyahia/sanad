package portal

import (
	"encoding/json/v2"
	"fmt"
	"html"
	"io"
	"maps"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"golang.org/x/oauth2"
	"sigs.k8s.io/yaml"

	"sanad.internal/internal/identity/identitytest"
)

const (
	id      = "0198c0de-0000-7000-8000-000000000001"
	other   = "0198c0de-0000-7000-8000-000000000002"
	release = "rel-" + id
	older   = "rel-" + other
	epoch   = "1-0123456789abcdef0123456789abcdef"
	digest  = "1111111111111111111111111111111111111111111111111111111111111111"
	image   = "localhost:5001/approved/demo@sha256:" + digest
	secret  = "the-password-of-the-portal"
	hostile = `</textarea><script>alert(1)</script>"'`
)

// --- the platform, the identity provider and a browser, all played ------------------

// api stands in for the platform's API. It answers each route with the next of its answers, and
// keeps the last one. A route is given without its query, unless an answer needs a certain one.
type api struct {
	*httptest.Server
	turn    sync.Mutex
	answers map[string][]answer
	got     []sent
}

type answer struct {
	status int
	body   string
	cut    bool // the request arrives, and the answer does not
}

type sent struct{ route, key, epoch, token, body string }

func ok(body string) []answer { return []answer{{200, body, false}} }

func refused(status int, code, more string) answer {
	return answer{status, fmt.Sprintf(`{"type":"/problems/%s","title":"This is %s","status":%d,"code":%q,"correlationId":"c1","detail":"Do something else."%s}`, code, code, status, code, more), false}
}

func (a *api) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	a.turn.Lock()
	a.got = append(a.got, sent{r.Method + " " + r.URL.RequestURI(), r.Header.Get("Idempotency-Key"), r.Header.Get("Recovery-Epoch"), r.Header.Get("Authorization"), string(body)})
	route := r.Method + " " + r.URL.RequestURI()
	if a.answers[route] == nil {
		route = r.Method + " " + r.URL.Path
	}
	list := a.answers[route]
	if len(list) > 1 {
		a.answers[route] = list[1:]
	}
	a.turn.Unlock()
	if len(list) == 0 {
		list = []answer{refused(404, "not_found", "")}
	}
	if list[0].cut {
		panic(http.ErrAbortHandler)
	}
	w.WriteHeader(list[0].status)
	fmt.Fprint(w, list[0].body)
}

// wrote returns the requests that could have changed something.
func (a *api) wrote() (out []sent) {
	a.turn.Lock()
	defer a.turn.Unlock()
	for _, s := range a.got {
		if !strings.HasPrefix(s.route, "GET ") && !strings.HasSuffix(s.route, "/previews") {
			out = append(out, s)
		}
	}
	return out
}

func (a *api) set(route string, answers ...answer) {
	a.turn.Lock()
	defer a.turn.Unlock()
	a.answers[route] = answers
}

// free takes the app away, so that somebody can ask for a new one with its name.
func (a *api) free() { a.set("GET "+apps+"/web", refused(404, "not_found", "")) }

const spec = `{"image":"` + image + `","port":8080,"resources":{"requests":{"cpu":"100m","memory":"64Mi"},"limits":{"cpu":"500m","memory":"128Mi"}},` +
	`"scaling":{"mode":"fixed","replicas":2},"health":{"readinessPath":"/readyz","livenessPath":"/healthz"},"disruption":{"minAvailable":1},` +
	`"config":{"nonSecret":{"GREETING":"hello"},"secretRefs":[{"env":"PASSWORD","secret":"store","key":"password"}]}}`

func operationIn(state string, final bool, more string) string {
	return fmt.Sprintf(`{"id":%q,"tenant":"alpha","application":"web","type":"update","state":%q,"final":%t,"requestedBy":"dana",
		"createdAt":"2026-12-23T01:00:00Z","updatedAt":"2026-12-23T01:00:05Z","deadlineAt":"2026-12-24T01:00:00Z","message":"This is %s.","nextAction":"Somebody does something."%s}`, id, state, final, state, more)
}

func appIn(status, more string) string {
	return fmt.Sprintf(`{"name":"web","tenant":"alpha","lifecycleId":%q,"lifecycleState":"active","desiredRelease":%q,"servingRelease":%q,"latestOperation":%q,
		"health":{"status":%q,"observedAt":%q%s},"spec":%s}`, id, release, release, id, status, time.Now().UTC().Add(-7*time.Second).Format(time.RFC3339), more, spec)
}

const (
	apps    = "/v1/tenants/alpha/applications"
	history = `{"items":[{"id":"` + release + `","operationId":"` + id + `","state":"Ready","image":"` + image + `","createdAt":"2026-12-23T01:00:00Z","verifiedAt":"2026-12-23T01:00:09Z","rollbackEligible":false},
		{"id":"` + older + `","operationId":"` + other + `","state":"Ready","image":"` + image + `","createdAt":"2026-12-22T01:00:00Z","verifiedAt":"2026-12-22T01:00:09Z","rollbackEligible":true}]}`
)

// platform is a tenant with one app, seen by somebody with these roles.
func platform(t *testing.T, roles ...string) *api {
	written, _ := json.Marshal(roles)
	a := &api{answers: map[string][]answer{
		"GET /v1/platform":                         ok(`{"apiVersion":"v1","recoveryEpoch":"` + epoch + `","writeMode":"open"}`),
		"GET /v1/tenants":                          ok(`{"items":[{"name":"alpha","roles":` + string(written) + `}]}`),
		"GET /v1/admin/write-mode":                 {refused(403, "forbidden", "")},
		"GET " + apps:                              ok(`{"items":[` + appIn("Ready", `,"replicas":{"desired":2,"available":2}`) + `]}`),
		"GET " + apps + "/web":                     ok(appIn("Ready", `,"replicas":{"desired":2,"available":2}`)),
		"GET " + apps + "/web/releases":            ok(history),
		"GET /v1/tenants/alpha/operations":         ok(`{"items":[]}`),
		"GET /v1/operations/" + id:                 ok(operationIn("AwaitingApproval", false, `,"reviewUrl":"http://127.0.0.1:3000/alpha/apps/pulls/7"`)),
		"POST /v1/tenants/alpha/previews":          ok(preview("")),
		"POST " + apps:                             {{202, operationIn("Accepted", false, ""), false}},
		"POST " + apps + "/web/changes":            {{202, operationIn("Accepted", false, ""), false}},
		"POST " + apps + "/web/rollback":           {{202, operationIn("Accepted", false, ""), false}},
		"POST " + apps + "/web/decommission":       {{202, operationIn("Accepted", false, ""), false}},
		"POST /v1/operations/" + id + "/close":     ok(operationIn("Cancelled", true, "")),
		"GET /v1/tenants/alpha/audit":              ok(`{"items":[]}`),
		"GET /v1/tenants/alpha/applications/other": {refused(404, "not_found", "")},
	}}
	a.Server = httptest.NewServer(a)
	t.Cleanup(a.Close)
	return a
}

func preview(findings string) string {
	return `{"normalizedSpec":` + strings.Replace(spec, "8080", "9090", 1) + `,"requested":{"pods":3,"cpuMillicores":1500,"memoryMebibytes":384,"withinQuota":true},"findings":[` + findings + `]}`
}

// provider signs everybody in as dana.
type identities struct {
	*httptest.Server
	lifetime         time.Duration
	refuses          string           // the error for every request for a token
	change           func(url.Values) // what the browser brings back
	claims           map[string]any
	nonce, challenge string
	tokens, ended    int
	down             bool
}

func signs(t *testing.T) *identities {
	p, issuer := &identities{lifetime: 5 * time.Minute, change: func(url.Values) {}}, identitytest.New(t)
	routes := http.NewServeMux()
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p.down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		routes.ServeHTTP(w, r)
	}))
	t.Cleanup(p.Close)
	reply := func(w http.ResponseWriter, status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.MarshalWrite(w, body)
	}
	routes.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 200, map[string]any{"issuer": p.URL, "authorization_endpoint": p.URL + "/auth", "token_endpoint": p.URL + "/token", "jwks_uri": issuer.URL + "/keys", "end_session_endpoint": p.URL + "/end"})
	})
	routes.HandleFunc("GET /auth", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("client_id") != "sanad-portal" || q.Get("code_challenge_method") != "S256" || q.Get("client_secret") != "" {
			t.Errorf("the browser asks with %v", q)
		}
		p.nonce, p.challenge = q.Get("nonce"), q.Get("code_challenge")
		back := url.Values{"state": {q.Get("state")}, "code": {"the-code"}, "iss": {p.URL}}
		p.change(back)
		http.Redirect(w, r, q.Get("redirect_uri")+"?"+back.Encode(), http.StatusFound)
	})
	routes.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		first := r.PostFormValue("grant_type") == "authorization_code"
		if p.refuses != "" || r.PostFormValue("client_secret") != secret ||
			first && (r.PostFormValue("code") != "the-code" || oauth2.S256ChallengeFromVerifier(r.PostFormValue("code_verifier")) != p.challenge) ||
			!first && r.PostFormValue("refresh_token") != fmt.Sprint("refresh-", p.tokens) {
			why := p.refuses
			if why == "" {
				why = "invalid_grant"
			}
			reply(w, 400, map[string]string{"error": why})
			return
		}
		p.tokens++
		claims := issuer.Claims(map[string]any{"iss": p.URL, "aud": "sanad-portal", "nonce": p.nonce, "preferred_username": "dana"})
		for name, value := range p.claims {
			claims[name] = value
		}
		reply(w, 200, map[string]any{"access_token": fmt.Sprint("access-", p.tokens), "refresh_token": fmt.Sprint("refresh-", p.tokens), "token_type": "Bearer",
			"expires_in": int(p.lifetime.Seconds()), "id_token": identitytest.Sign(t, jose.RS256, issuer.Key, nil, claims)})
	})
	routes.HandleFunc("POST /end", func(w http.ResponseWriter, r *http.Request) {
		if r.PostFormValue("client_secret") == secret && strings.HasPrefix(r.PostFormValue("refresh_token"), "refresh-") {
			p.ended++
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return p
}

// browser is somebody in front of the portal.
type browser struct {
	*testing.T
	*http.Client
	portal *httptest.Server
	idp    *identities
	page   string // the last one
	status int
	at     string // its address
}

// open starts the portal, and signs dana in.
func open(t *testing.T, a *api) *browser {
	b := visitor(t, a, signs(t))
	b.get("/")
	if b.status != 200 || !strings.Contains(b.page, "Signed in as <strong>dana</strong>") {
		t.Fatalf("after the sign-in: %d at %s\n%s", b.status, b.at, b.page)
	}
	return b
}

func visitor(t *testing.T, a *api, idp *identities) *browser {
	return visitorAt(t, a, idp, httptest.NewServer)
}

// visitorAt is for a portal that another kind of server brings to its visitors, for example one with a certificate.
func visitorAt(t *testing.T, a *api, idp *identities, serve func(http.Handler) *httptest.Server) *browser {
	var handler http.Handler
	server := serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.ServeHTTP(w, r) }))
	t.Cleanup(server.Close)
	var err error
	handler, err = New(Config{API: a.URL, Address: server.URL, Issuer: idp.URL, Client: "sanad-portal", Secret: secret, Registry: "localhost:5001/approved/", Graphs: "http://127.0.0.1:3001", HTTP: &http.Client{Timeout: 5 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	return &browser{T: t, Client: &http.Client{Jar: jar(t), Transport: server.Client().Transport}, portal: server, idp: idp}
}

func jar(t *testing.T) http.CookieJar {
	j, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func (b *browser) do(r *http.Request) {
	b.Helper()
	answer, err := b.Do(r)
	if err != nil {
		b.Fatal(err)
	}
	defer answer.Body.Close()
	text, _ := io.ReadAll(answer.Body)
	b.page, b.status, b.at = string(text), answer.StatusCode, answer.Request.URL.RequestURI()
	for _, never := range []string{"access-", "refresh-", secret} {
		if strings.Contains(b.page, never) {
			b.Errorf("%s has a secret in it: %s", b.at, never)
		}
	}
	if answer.Header.Get("Content-Security-Policy") != policy || answer.Header.Get("Cache-Control") != "no-store" {
		b.Errorf("%s comes without its rules: %v", b.at, answer.Header)
	}
}

func (b *browser) get(path string) {
	b.Helper()
	r, err := http.NewRequest("GET", b.portal.URL+path, nil)
	if err != nil {
		b.Fatal(err)
	}
	b.do(r)
}

func (b *browser) post(path string, form url.Values) {
	b.Helper()
	r, err := http.NewRequest("POST", b.portal.URL+path, strings.NewReader(form.Encode()))
	if err != nil {
		b.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", b.portal.URL)
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	b.do(r)
}

var tags = regexp.MustCompile(`<[^>]*>`)

// says looks for something in the page, and for a sentence also in its text alone, because a part of it can have a color of its own.
func (b *browser) says(part string) bool {
	return strings.Contains(b.page, part) || strings.Contains(tags.ReplaceAllString(b.page, ""), part)
}

func (b *browser) has(parts ...string) {
	b.Helper()
	for _, part := range parts {
		if !b.says(part) {
			b.Errorf("%d at %s does not say %q\n%s", b.status, b.at, part, main(b.page))
		}
	}
}

func (b *browser) hasNot(parts ...string) {
	b.Helper()
	for _, part := range parts {
		if b.says(part) {
			b.Errorf("%d at %s says %q\n%s", b.status, b.at, part, main(b.page))
		}
	}
}

// main is what a failed test shows of a page.
func main(page string) string {
	if _, after, ok := strings.Cut(page, "<main"); ok {
		page = after
	}
	return page[:min(len(page), 1500)]
}

var (
	forms  = regexp.MustCompile(`(?s)<form[^>]*?action="([^"]*)"[^>]*>(.*?)</form>`)
	inputs = regexp.MustCompile(`(?s)<input ([^>]*)>|<textarea ([^>]*)>\n?(.*?)</textarea>`)
	named  = regexp.MustCompile(`\b(name|value|type)="([^"]*)"`)
)

// form reads the form that goes to an address, with everything that stands in it, as a browser
// would send it. The number says which one, if there are several.
func (b *browser) form(action string, number int) url.Values {
	b.Helper()
	for _, found := range forms.FindAllStringSubmatch(b.page, -1) {
		if html.UnescapeString(found[1]) != action {
			continue
		}
		if number--; number >= 0 {
			continue
		}
		out := url.Values{}
		for _, one := range inputs.FindAllStringSubmatch(found[2], -1) {
			has := map[string]string{"value": one[3]}
			for _, a := range named.FindAllStringSubmatch(one[1]+one[2], -1) {
				has[a[1]] = a[2]
			}
			if choice := has["type"] == "radio" || has["type"] == "checkbox"; !choice || strings.Contains(one[1], " checked") {
				out.Add(html.UnescapeString(has["name"]), html.UnescapeString(has["value"]))
			}
		}
		return out
	}
	b.Fatalf("%s has no form for %s\n%s", b.at, action, main(b.page))
	return nil
}

func with(form url.Values, pairs ...string) url.Values {
	for i := 0; i < len(pairs); i += 2 {
		form.Set(pairs[i], pairs[i+1])
	}
	return form
}

// --- signing in and out --------------------------------------------------------------

func TestSomebodySignsInAndComesBackToTheSamePage(t *testing.T) {
	b := visitor(t, platform(t, "developer"), signs(t))
	b.get("/tenants/alpha/apps/web?x=1")
	if b.status != 200 || b.at != "/tenants/alpha/apps/web?x=1" {
		t.Fatalf("%d at %s", b.status, b.at)
	}
	b.has("Signed in as <strong>dana</strong>")
	home, _ := url.Parse(b.portal.URL + "/callback")
	for _, cookie := range b.Jar.Cookies(home) {
		if cookie.Name != "sanad" || len(cookie.Value) != 52 {
			t.Errorf("the browser keeps %v", cookie)
		}
	}
}

// ways are the two in which somebody reaches a portal: as in the lab, and with a certificate.
var ways = []struct {
	serve                       func(http.Handler) *httptest.Server
	name, other, secure, strict string
}{
	{httptest.NewServer, "sanad", "__Host-sanad", "", ""},
	{httptest.NewTLSServer, "__Host-sanad", "sanad", " Secure;", "max-age=31536000"},
}

// asked notes every cookie that the portal wants a browser to keep, as it stands in the answer.
type asked struct {
	http.RoundTripper
	host    string
	cookies []string
}

func (a *asked) RoundTrip(r *http.Request) (*http.Response, error) {
	answer, err := a.RoundTripper.RoundTrip(r)
	if err == nil && r.URL.Host == a.host {
		for _, cookie := range answer.Header.Values("Set-Cookie") {
			name, rest, _ := strings.Cut(cookie, "=")
			value, attributes, _ := strings.Cut(rest, "; ")
			a.cookies = append(a.cookies, fmt.Sprintf("%s: %v, %s", name, value != "", attributes))
		}
	}
	return answer, err
}

// A session is as safe as the browser keeps it, and it does no more than the portal has asked for. So every cookie
// has to say that no script can read it, that no form of another site carries it, and, with a certificate, that it
// never leaves the computer without one. Only then the browser takes the name __Host-, which nobody else can set.
func TestTheBrowserKeepsTheSessionToItself(t *testing.T) {
	for _, c := range ways {
		b := visitorAt(t, platform(t, "developer"), signs(t), c.serve)
		seen := &asked{RoundTripper: b.Transport, host: strings.SplitAfter(b.portal.URL, "//")[1]}
		b.Transport = seen
		b.get("/tenants/alpha")
		home, _ := url.Parse(b.portal.URL)
		kept := b.Jar.Cookies(home)
		if b.status != 200 || len(kept) != 1 || kept[0].Name != c.name {
			t.Fatalf("%s: %d at %s, and the browser keeps %v", b.portal.URL, b.status, b.at, kept)
		}
		b.post("/sign-out", b.form("/sign-out", 0))
		want := []string{
			"sanad-sign-in: true, Path=/callback; Max-Age=600; HttpOnly;" + c.secure + " SameSite=Lax",
			"sanad-sign-in: false, Path=/callback; Max-Age=0; HttpOnly;" + c.secure + " SameSite=Lax",
			c.name + ": true, Path=/; HttpOnly;" + c.secure + " SameSite=Lax",
			c.name + ": false, Path=/; Max-Age=0; HttpOnly;" + c.secure + " SameSite=Lax",
		}
		if !slices.Equal(seen.cookies, want) {
			t.Errorf("%s asks for\n%s\nand not for\n%s", b.portal.URL, strings.Join(seen.cookies, "\n"), strings.Join(want, "\n"))
		}
	}
}

// Whoever can set a cookie from another place, for example from another port of this computer, does not know the name
// that the browser protects. So with a certificate, the other name opens nothing.
func TestOnlyTheProtectedNameOpensASession(t *testing.T) {
	for _, c := range ways {
		b := visitorAt(t, platform(t, "developer"), signs(t), c.serve)
		b.get("/tenants/alpha")
		home, _ := url.Parse(b.portal.URL)
		value := b.Jar.Cookies(home)[0].Value
		direct := &http.Client{Transport: b.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		for name, status := range map[string]int{c.name: http.StatusOK, c.other: http.StatusSeeOther} {
			r, _ := http.NewRequest("GET", b.portal.URL+"/tenants/alpha", nil)
			r.AddCookie(&http.Cookie{Name: name, Value: value})
			answer, err := direct.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			answer.Body.Close()
			if answer.StatusCode != status {
				t.Errorf("%s: with the cookie %s the answer is %d", b.portal.URL, name, answer.StatusCode)
			}
		}
	}
}

// The same holds for what a page of the portal may do in the browser, and what others may do with it.
func TestEveryAnswerTellsTheBrowserWhatItMustNotDo(t *testing.T) {
	want := map[string]string{
		"Content-Security-Policy": "default-src 'none'; style-src 'self'; font-src 'self'; script-src 'self'; img-src 'self'; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'",
		"X-Content-Type-Options":  "nosniff", "X-Frame-Options": "DENY", "Referrer-Policy": "same-origin", "Cross-Origin-Opener-Policy": "same-origin",
		"Cross-Origin-Resource-Policy": "same-origin", "Cache-Control": "no-store",
	}
	for _, c := range ways {
		b := visitorAt(t, platform(t, "developer"), signs(t), c.serve)
		b.get("/")
		direct := &http.Client{Transport: b.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		// A page, a way to another one, one that does not exist, and one for somebody who is not signed in.
		for path, who := range map[string]http.CookieJar{"/tenants/alpha": b.Jar, "/": b.Jar, "/nowhere": b.Jar, "/signed-out": nil, "/tenants/beta": nil} {
			direct.Jar = who
			answer, err := direct.Get(b.portal.URL + path)
			if err != nil {
				t.Fatal(err)
			}
			answer.Body.Close()
			for name, value := range want {
				if got := answer.Header.Values(name); len(got) != 1 || got[0] != value {
					t.Errorf("%s%s: %s is %q", b.portal.URL, path, name, got)
				}
			}
			if got := answer.Header.Get("Strict-Transport-Security"); got != c.strict {
				t.Errorf("%s%s: Strict-Transport-Security is %q", b.portal.URL, path, got)
			}
		}
	}
}

func TestASignInThatDoesNotFitIsRefused(t *testing.T) {
	for name, spoil := range map[string]func(*identities){
		"another state":    func(p *identities) { p.change = func(q url.Values) { q.Set("state", "x") } },
		"no state":         func(p *identities) { p.change = func(q url.Values) { q.Del("state") } },
		"another provider": func(p *identities) { p.change = func(q url.Values) { q.Set("iss", "http://elsewhere") } },
		"another code":     func(p *identities) { p.change = func(q url.Values) { q.Set("code", "stolen") } },
		"refused there":    func(p *identities) { p.change = func(q url.Values) { q.Del("code"); q.Set("error", "access_denied") } },
		"another nonce":    func(p *identities) { p.claims = map[string]any{"nonce": "x"} },
		"another audience": func(p *identities) { p.claims = map[string]any{"aud": "sanad-cli"} },
		"another issuer":   func(p *identities) { p.claims = map[string]any{"iss": "http://elsewhere"} },
		"an old token":     func(p *identities) { p.claims = map[string]any{"exp": time.Now().Add(-time.Hour).Unix()} },
		"no answer":        func(p *identities) { p.refuses = "server_error" },
	} {
		t.Run(name, func(t *testing.T) {
			a := platform(t, "developer")
			b := visitor(t, a, signs(t))
			spoil(b.idp)
			b.get("/")
			if b.status < 400 || !strings.HasPrefix(b.at, "/callback") || strings.Contains(b.page, "dana") || len(a.got) != 0 {
				t.Errorf("%d at %s, and the API was asked %d times", b.status, b.at, len(a.got))
			}
			home, _ := url.Parse(b.portal.URL + "/callback")
			if kept := b.Jar.Cookies(home); len(kept) != 0 {
				t.Errorf("the browser keeps %v", kept)
			}
		})
	}
	t.Run("begun in another browser", func(t *testing.T) {
		b := visitor(t, platform(t, "developer"), signs(t))
		b.CheckRedirect = func(r *http.Request, _ []*http.Request) error {
			if r.URL.Path == "/callback" { // whoever sends this address to somebody else
				b.Jar = jar(t)
				return http.ErrUseLastResponse
			}
			return nil
		}
		answer, err := b.Get(b.portal.URL + "/")
		if err != nil {
			t.Fatal(err)
		}
		_ = answer.Body.Close()
		b.Client = &http.Client{Jar: b.Jar}
		b.get(strings.TrimPrefix(answer.Header.Get("Location"), b.portal.URL))
		if b.status != 400 {
			t.Errorf("%d at %s", b.status, b.at)
		}
	})
}

func TestNobodyIsSentToAnotherSite(t *testing.T) {
	for to, want := range map[string]string{"/tenants/alpha?x=1": "/tenants/alpha?x=1", "": "/", "http://evil.test/": "/", "//evil.test/": "/", `/\evil.test`: "/", "/\t/evil.test": "/", "evil": "/", "javascript:alert(1)": "/"} {
		if got := local(to); got != want {
			t.Errorf("%q leads to %q", to, got)
		}
	}
}

func TestTheSessionIsRenewedAndEndsWithTheOneAtTheProvider(t *testing.T) {
	a := platform(t, "developer")
	idp := signs(t)
	idp.lifetime = 20 * time.Second // too short for the next page, so it has to be renewed
	b := visitor(t, a, idp)
	b.get("/tenants/alpha")
	if b.status != 200 || idp.tokens < 2 {
		t.Fatalf("%d after %d tokens", b.status, idp.tokens)
	}
	if last := a.got[len(a.got)-1].token; last == "Bearer access-1" {
		t.Error("the old token was used")
	}
	// The provider is away for a moment. That ends no session.
	idp.down = true
	b.get("/tenants/alpha")
	if b.status != 502 {
		t.Errorf("%d while the provider is away", b.status)
	}
	b.has("The sign-in service does not answer")
	idp.down = false
	b.get("/tenants/alpha")
	if b.status != 200 {
		t.Errorf("%d after it came back", b.status)
	}
	// Somebody has closed the account. The next page leads to the sign-in, and this one fails.
	idp.refuses = "invalid_grant"
	before := len(a.got)
	b.get("/tenants/alpha")
	if b.status != 403 || len(a.got) != before {
		t.Errorf("%d at %s for a closed account", b.status, b.at)
	}
}

func TestATokenThatTheAPIRefusesEndsTheSession(t *testing.T) {
	a := platform(t, "developer")
	b := open(t, a)
	form := b.formAt("/tenants/alpha/new")
	a.set("GET /v1/platform", refused(401, "unauthenticated", ""), ok(`{"apiVersion":"v1","recoveryEpoch":"` + epoch + `","writeMode":"open"}`)[0])
	before := b.idp.tokens
	b.get("/tenants/alpha")
	if b.status != 200 || b.idp.tokens != before+1 {
		t.Errorf("%d at %s, and %d new tokens", b.status, b.at, b.idp.tokens-before)
	}
	// Whoever sends a form has to hear that it is lost.
	b.Jar = jar(t)
	b.post("/tenants/alpha/new", form)
	if b.status != 401 || len(a.wrote()) != 0 {
		t.Errorf("%d for a form without a session", b.status)
	}
	b.has("Your session has ended", "Nothing was sent")
}

func (b *browser) formAt(path string) url.Values {
	b.Helper()
	b.get(path)
	return b.form(path, 0)
}

func TestSigningOutEndsBothSessions(t *testing.T) {
	b := open(t, platform(t, "developer"))
	form := b.form("/sign-out", 0)
	home, _ := url.Parse(b.portal.URL + "/")
	old := b.Jar.Cookies(home)
	b.post("/sign-out", form)
	if b.status != 200 || b.at != "/signed-out" || b.idp.ended != 1 {
		t.Errorf("%d at %s, and the provider ended %d sessions", b.status, b.at, b.idp.ended)
	}
	b.Jar.SetCookies(home, old) // somebody else has seen the cookie
	b.idp.change = func(q url.Values) { q.Set("error", "login_required"); q.Del("code") }
	b.get("/tenants/alpha")
	if b.status != 403 {
		t.Errorf("the old cookie still opens %d at %s", b.status, b.at)
	}
}

func TestASessionEndsByItself(t *testing.T) {
	list := sessions{all: map[[32]byte]*session{}}
	look := func(cookie string, header string) bool {
		r := httptest.NewRequest("GET", "/", nil)
		r.AddCookie(&http.Cookie{Name: "sanad", Value: cookie})
		if header != "" {
			r.Header.Set("Sanad-Look", header)
		}
		return list.find(r, "sanad") != nil
	}
	one := &session{person: "p"}
	cookie := list.begin(one)
	if !look(cookie, "") || look(cookie+"x", "") {
		t.Error("a cookie opens the wrong session")
	}
	one.used = time.Now().Add(-idle + time.Minute)
	if !look(cookie, "1") || time.Since(one.used) < idle/2 {
		t.Error("a page that looks for news keeps the session alive")
	}
	one.used = time.Now().Add(-idle - time.Second)
	if look(cookie, "") {
		t.Error("a session outlives its rest")
	}
	two := &session{person: "p"}
	cookie = list.begin(two)
	two.begun = time.Now().Add(-longest - time.Second)
	if look(cookie, "") {
		t.Error("a session outlives its day")
	}
	var cookies []string
	for i := range most + 3 {
		s := &session{person: "p"}
		cookies = append(cookies, list.begin(s))
		s.used = time.Now().Add(time.Duration(i-100) * time.Second)
	}
	foreign := list.begin(&session{person: "q"})
	if len(list.all) != most+1 || look(cookies[2], "") || !look(cookies[3], "") || !look(foreign, "") {
		t.Errorf("%d sessions are left", len(list.all))
	}
}

// --- requests that no page of the portal has sent ----------------------------------------

func TestAForeignRequestChangesNothing(t *testing.T) {
	a := platform(t, "developer", "maintainer")
	b := open(t, a)
	form := url.Values{"token": b.form("/sign-out", 0)["token"], "comment": {"x"}}
	send := func(change func(*http.Request), form url.Values) {
		t.Helper()
		r, _ := http.NewRequest("POST", b.portal.URL+"/operations/"+id+"/close", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		change(r)
		b.do(r)
		if b.status != 403 || len(a.wrote()) != 0 {
			t.Errorf("%d, and the API got %v", b.status, a.wrote())
		}
	}
	send(func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }, form)
	send(func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-site") }, form) // another service of this computer
	send(func(r *http.Request) { r.Header.Set("Origin", "http://evil.test") }, form)
	send(func(r *http.Request) { r.Host = "evil.test" }, form)
	send(func(*http.Request) {}, url.Values{"comment": {"x"}})
	send(func(*http.Request) {}, url.Values{"comment": {"x"}, "token": {"guessed"}})
	b.post("/operations/"+id+"/close", form)
	if b.status != 200 || len(a.wrote()) != 1 {
		t.Errorf("%d for the real one", b.status)
	}
}

func TestAnotherNameForThisComputerLeadsToTheRightOne(t *testing.T) {
	b := open(t, platform(t, "developer"))
	b.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	r, _ := http.NewRequest("GET", b.portal.URL+"/tenants/alpha?x=1", nil)
	r.Host = "evil.test"
	answer, err := b.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer answer.Body.Close()
	if to := answer.Header.Get("Location"); answer.StatusCode != 302 || to != b.portal.URL+"/tenants/alpha?x=1" {
		t.Errorf("%d leads to %q", answer.StatusCode, to)
	}
}

func TestAFormThatIsTooLargeIsRefused(t *testing.T) {
	a := platform(t, "developer")
	b := open(t, a)
	b.post("/tenants/alpha/new", with(b.formAt("/tenants/alpha/new"), "value", strings.Repeat("x", largestForm)))
	if b.status != 400 || len(a.wrote()) != 0 {
		t.Errorf("%d", b.status)
	}
}

// --- what people see -----------------------------------------------------------------------

func TestEveryStateHasAColorASignAndAPlaceOnTheWay(t *testing.T) {
	text, err := os.ReadFile("../../contracts/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var contract struct {
		Components struct {
			Schemas struct {
				OperationState struct{ Enum []string }
				Application    struct {
					Properties struct {
						Health struct {
							Properties struct {
								Status struct{ Enum []string }
							}
						}
					}
				}
			}
		}
	}
	if err := yaml.Unmarshal(text, &contract); err != nil {
		t.Fatal(err)
	}
	states, health := contract.Components.Schemas.OperationState.Enum, contract.Components.Schemas.Application.Properties.Health.Properties.Status.Enum
	if len(states) < 19 || !slices.Contains(health, "Unknown") {
		t.Fatalf("read %v and %v", states, health)
	}
	for _, state := range slices.Concat(states, health) {
		if tones[state] == "" {
			t.Errorf("%s has no color", state)
		}
		if tones[state] == "good" && state != "Ready" {
			t.Errorf("%s looks as if somebody had proven that all is well", state)
		}
	}
	for _, state := range states {
		_, open := places[state]
		if over := slices.Contains([]string{"Ready", "Deleted", "Archived", "Rejected", "Cancelled", "Conflict", "Failed", "Degraded", "Superseded"}, state); open == over {
			t.Errorf("%s has no place on the way, or one too many", state)
		}
	}
}

func TestTheStatesOfAnAppCanBeToldApart(t *testing.T) {
	a := platform(t, "developer")
	b := open(t, a)
	signs := map[string]string{} // the drawing of each color
	for status, more := range map[string]string{"Ready": `,"replicas":{"desired":2,"available":2}`, "Progressing": "", "Blocked": `,"reason":"sync_denied"`, "Unknown": `,"reason":"observation_stale","lastKnown":"Ready"`,
		"Degraded": `,"reason":"not_healthy","replicas":{"desired":2,"available":1}`, "Deleted": ""} {
		a.set("GET "+apps+"/web", ok(appIn(status, more))...)
		b.get("/tenants/alpha/apps/web")
		top := regexp.MustCompile(`(?s)<div class="say">.*?<div class="ask">`).FindString(b.page)
		health := regexp.MustCompile(`(?s)<h2 id="health">.*?</section>`).FindString(b.page)
		found := regexp.MustCompile(`(?s)<span class="state ([a-z]+)"><svg[^>]*>(.*?)</svg>([A-Za-z]+)</span>`).FindStringSubmatch(top)
		if len(found) != 4 || found[1] != tones[status] || found[3] != status || !strings.Contains(top, "seconds ago.</span>") || !strings.Contains(health, "seconds ago</time>") {
			t.Errorf("%s is shown as %s and %s", status, top, health)
			continue
		}
		signs[found[1]] = found[2]
		if status == "Unknown" && !strings.Contains(top, "It was Ready when it was last seen.") {
			t.Errorf("nobody learns what was seen last: %s", top)
		}
	}
	if different := slices.Compact(slices.Sorted(maps.Values(signs))); len(signs) != 5 || len(different) != 5 {
		t.Errorf("two colors have the same sign, or none: %v", signs)
	}
	// An app that nobody has looked at yet
	a.set("GET "+apps+"/web", ok(`{"name":"web","tenant":"alpha","lifecycleState":"pending","health":{"status":"Unknown"},"latestOperation":"`+id+`"}`)...)
	b.get("/tenants/alpha/apps/web")
	b.has("never", "none is approved yet")
	b.get("/tenants/alpha/apps/web/change")
	if b.status != 409 {
		t.Errorf("%d for a change of an app that is not approved", b.status)
	}
}

// The portal shows somebody only what fits their roles. The API decides in any case.
func TestThePageOffersWhatTheRolesAllow(t *testing.T) {
	for role, wanted := range map[string][2][]string{
		"developer":  {{"Change it", "Roll it back", "Only a maintainer"}, {"Decommission it", "Audit trail", "Administration"}},
		"maintainer": {{"Decommission it", "Audit trail", "Only a developer"}, {"Change it", "Roll it back"}},
		"auditor":    {{"Audit trail", "Your role only lets you read"}, {"Change it", "Roll it back", "Decommission it", "Request a new app"}},
	} {
		b := open(t, platform(t, role))
		b.get("/tenants/alpha/apps/web")
		b.has(wanted[0]...)
		b.hasNot(wanted[1]...)
	}
	const review = `href="http://127.0.0.1:3000/alpha/apps/pulls/7"`
	own := operationIn("AwaitingApproval", false, `,"reviewUrl":"http://127.0.0.1:3000/alpha/apps/pulls/7"`)
	others := strings.Replace(own, `"requestedBy":"dana"`, `"requestedBy":"mona"`, 1)
	a := platform(t, "developer", "maintainer")
	a.set("GET /v1/tenants/alpha/operations", ok(`{"items":[`+others+`]}`)...)
	b := open(t, a)
	b.get("/tenants/alpha/apps/web")
	b.has(review, "No other request can begin before the open one has ended.")
	b.hasNot("Change it")
	b.get("/tenants/alpha")
	b.has(review, "Review update web in the forge")
	a.set("GET /v1/operations/"+id, ok(others)...)
	b.get("/operations/" + id)
	b.has("Review it in the forge", review)
	b.hasNot("Send this link")
	// Nobody can approve their own request, and an attempt blocks it. So whoever made it gets no button for that.
	a.set("GET /v1/tenants/alpha/operations", ok(`{"items":[`+own+`]}`)...)
	for _, path := range []string{"/tenants/alpha/apps/web", "/tenants/alpha", "/tenants/alpha/operations"} {
		b.get(path)
		b.has("AwaitingApproval")
		b.hasNot(review)
	}
	a.set("GET /v1/operations/"+id, ok(own)...)
	b.get("/operations/" + id)
	b.has("Send this link to another maintainer", review)
	b.hasNot("Review it in the forge")
	// Only a maintainer can approve. A developer needs the link to send it to one.
	a = platform(t, "developer")
	b = open(t, a)
	for _, request := range []string{own, others} {
		a.set("GET /v1/operations/"+id, ok(request)...)
		b.get("/operations/" + id)
		b.has("Send this link to a maintainer", review)
		b.hasNot("Review it in the forge")
	}
}

// After the approval, a request can stay where it is for another reason. A second approval would not help it.
func TestAnApprovedRequestAsksForNoMaintainer(t *testing.T) {
	for reason, asks := range map[string]bool{"": true, "awaiting_review": true, "approval_not_independent": true, "image_unverified": false, "restricted_mode": false, "evidence_pending": false, "repository_busy": false} {
		more := `,"reviewUrl":"http://127.0.0.1:3000/alpha/apps/pulls/7"`
		if reason != "" {
			more += `,"reason":"` + reason + `"`
		}
		a := platform(t, "developer")
		a.set("GET /v1/operations/"+id, ok(operationIn("AwaitingApproval", false, more))...)
		b := open(t, a)
		b.get("/operations/" + id)
		b.has(`href="http://127.0.0.1:3000/alpha/apps/pulls/7"`) // it stays in sight in any case
		if strings.Contains(b.page, "Send this link") != asks {
			t.Errorf("with the reason %q, the page asks for a maintainer: %t", reason, !asks)
		}
	}
}

// Whoever has just asked for an app sees its page before anybody has approved it. Nobody has to repair anything then.
func TestAnAppThatDoesNotRunSaysWhy(t *testing.T) {
	a := platform(t, "developer")
	b := open(t, a)
	app := func(life, desired string) string {
		return `{"name":"web","tenant":"alpha","lifecycleState":"` + life + `","desiredRelease":"` + desired + `","health":{"status":"Unknown","reason":"observation_stale"},"latestOperation":"` + id + `"}`
	}
	for _, c := range []struct {
		life, desired string
		says, not     []string
	}{
		{"pending", "", []string{"This app does not run yet. It starts after its first request is approved.", "Follow the open request."}, nil},
		{"archived", release, []string{"This app was removed and archived. Nobody looks at it any more."}, []string{"Next step:"}},
		{"archived", "", []string{"This app never ran. Its first request ended before anything was installed."}, []string{"Next step:"}},
	} {
		a.set("GET "+apps+"/web", ok(app(c.life, c.desired))...)
		a.set("GET "+apps, ok(`{"items":[`+app(c.life, c.desired)+`]}`)...)
		b.get("/tenants/alpha/apps/web")
		b.has(append(c.says, ">none<")...)
		b.hasNot(append(c.not, "no current evidence", "The operator", ">unknown</span></dd>")...)
		b.get("/tenants/alpha")
		b.has(c.says[0])
		b.hasNot("no current evidence")
	}
	// An app that ran a moment ago is another matter. It can still serve, and nobody knows.
	a.set("GET "+apps+"/web", ok(app("active", release))...)
	b.get("/tenants/alpha/apps/web")
	b.has("There is no current evidence of the app", "The operator brings the observation back.", `<dt>Release that serves</dt><dd class="code"><span class="none">unknown</span></dd>`)
}

// Every state of an app says something, also if the API has no reason for it.
func TestTheHealthOfAnAppIsMoreThanAWord(t *testing.T) {
	a := platform(t, "developer")
	b := open(t, a)
	for status, says := range map[string][]string{
		"Progressing": {"New Pods are starting. The ones that are ready go on serving."},
		"Degraded":    {"Fewer Pods serve than should.", "The developer looks whether the app still answers its health paths with 200."},
		"Deleted":     {"The app was removed. Its name stays reserved.", "A maintainer can archive it, which frees the name."},
	} {
		a.set("GET "+apps+"/web", ok(appIn(status, `,"replicas":{"desired":2,"available":1}`))...)
		b.get("/tenants/alpha/apps/web")
		b.has(says...)
	}
}

// What the page offers after an end has to lead somewhere.
func TestAnEndShowsTheWayOut(t *testing.T) {
	a := platform(t, "developer")
	b := open(t, a)
	const merged = `,"mergeCommit":"0123456789abcdef0123456789abcdef01234567"`
	for _, c := range []struct {
		kind, state, more string
		has, not          []string
	}{
		{"create", "Rejected", "", []string{"web was never installed, and its name is free.", `href="/tenants/alpha/new"`}, []string{"an earlier release", "as it is now"}},
		{"create", "Degraded", merged, []string{"web as it is now"}, []string{"an earlier release", "never installed"}},
		{"update", "Rejected", "", []string{"web as it is now", "an earlier release"}, []string{"never installed"}},
		{"update", "Degraded", merged, []string{"web as it is now", "an earlier release"}, []string{"never installed"}},
		{"rollback", "Failed", "", []string{"web as it is now", "an earlier release"}, []string{"never installed"}},
		{"decommission", "Cancelled", "", []string{"web as it is now"}, []string{"an earlier release", "never installed"}},
	} {
		a.set("GET /v1/operations/"+id, ok(strings.Replace(operationIn(c.state, true, c.more), `"type":"update"`, `"type":"`+c.kind+`"`, 1))...)
		b.get("/operations/" + id)
		b.has(append(c.has, "What you can do now")...)
		b.hasNot(c.not...)
	}
	// A release that has failed for good is not verified later either.
	a.set("GET "+apps+"/web/releases", ok(`{"items":[{"id":"`+release+`","operationId":"`+id+`","state":"Degraded","image":"`+image+`","createdAt":"2026-12-23T01:00:00Z"}]}`)...)
	b.get("/tenants/alpha/apps/web/history")
	b.hasNot("not yet")
	a.set("GET "+apps+"/web/releases", ok(`{"items":[{"id":"`+release+`","operationId":"`+id+`","state":"Progressing","image":"`+image+`","createdAt":"2026-12-23T01:00:00Z"}]}`)...)
	b.get("/tenants/alpha/apps/web/history")
	b.has("not yet")
}

// The API gives its advice to programs. Somebody who has only opened a page has sent no request, and knows no key.
func TestAPageThatFailsTalksToAPerson(t *testing.T) {
	for _, code := range []string{"dependency_unavailable", "internal_error"} {
		a := platform(t, "developer")
		b := open(t, a)
		away := refused(503, code, "")
		away.body = strings.Replace(away.body, "Do something else.", "Send the same request again later, with the same key and epoch.", 1)
		a.set("GET "+apps+"/web", away)
		b.get("/tenants/alpha/apps/web")
		b.has("This is "+code, "Your apps go on running. Load this page again in a moment.", "c1")
		b.hasNot("same key")
		a.free()
		b.post("/tenants/alpha/new", with(b.formAt("/tenants/alpha/new"), "name", "web", "image", image))
		a.set("POST "+apps, away)
		b.post("/tenants/alpha/request", b.form("/tenants/alpha/request", 0))
		b.has("Nobody can say whether the request has arrived", "nothing is carried out twice", "c1")
		b.hasNot("same key")
	}
}

func TestAnotherTenantLooksLikeNothing(t *testing.T) {
	a := platform(t, "developer")
	b := open(t, a)
	for _, path := range []string{"/tenants/beta", "/tenants/beta/apps/web", "/tenants/beta/new", "/tenants/beta/operations", "/tenants/beta/audit", "/operations/" + other, "/tenants/alpha/apps/other", "/tenants/alpha/apps/web/explode", "/nowhere"} {
		b.get(path)
		if b.status != 404 {
			t.Errorf("%d for %s", b.status, path)
		}
		b.hasNot("Your roles", ">beta<")
	}
	form := b.formAt("/tenants/alpha/new")
	b.post("/tenants/beta/new", with(form, "name", "web", "image", image))
	if b.status != 404 {
		t.Errorf("%d for a form to another tenant", b.status)
	}
}

func TestWhatATenantWritesIsOnlyText(t *testing.T) {
	a := platform(t, "developer", "maintainer")
	written, _ := json.Marshal(hostile + "\nsecond")
	a.set("GET "+apps+"/web", ok(strings.Replace(appIn("Ready", ""), `"hello"`, string(written), 1))...)
	a.set("GET /v1/operations/"+id, ok(operationIn("AwaitingApproval", false, `,"reviewUrl":"javascript:alert(1)","reviewedBy":"<b>x"`))...)
	a.set("GET /v1/tenants/alpha/operations", ok(`{"items":[`+operationIn("Failed", true, "")+`]}`)...)
	b := open(t, a)
	for _, path := range []string{"/tenants/alpha/apps/web", "/tenants/alpha/apps/web/change", "/operations/" + id, "/tenants/alpha/operations?application=" + url.QueryEscape(hostile), "/tenants/alpha/audit?since=" + url.QueryEscape(hostile)} {
		b.get(path)
		b.hasNot("<script>alert", `href="javascript:`, "<b>x")
		if strings.Contains(path, "=") {
			b.has("&lt;script&gt;alert(1)")
		}
	}
	// It comes back exactly as it was, with both of its lines.
	b.get("/tenants/alpha/apps/web/change")
	if got := b.form("/tenants/alpha/apps/web/change", 0)["value"][0]; got != hostile+"\nsecond" {
		t.Errorf("the form has %q", got)
	}
}

// --- asking for something ---------------------------------------------------------------------

func TestANewAppIsPreviewedAndThenRequested(t *testing.T) {
	a := platform(t, "developer")
	a.free()
	b := open(t, a)
	form := b.formAt("/tenants/alpha/new")
	if form.Get("port") != "8080" || form.Get("mode") != "fixed" || form.Get("image") != "" || len(form["variable"]) != 3 {
		t.Errorf("the empty form has %v", form)
	}
	form["variable"], form["value"] = []string{"", "GREETING", ""}, []string{"", "a\r\nb", ""}
	form["secret-variable"], form["secret"], form["secret-key"] = []string{"PASSWORD", ""}, []string{"store", ""}, []string{"password", ""}
	b.post("/tenants/alpha/new", with(form, "name", " web ", "image", image, "replicas", "3", "fewest", "2", "most", "9"))
	b.has("This is only a preview. Nothing was requested.", "A change starts one Pod more before it stops an old one. So this app needs room for 3 Pods, 1500 millicores and 384 MiB. That fits into the tenant", "from the key password of the Secret store")
	if len(a.wrote()) != 0 {
		t.Fatalf("the preview has sent %v", a.wrote())
	}
	want := `{"name":"web","spec":{"config":{"nonSecret":{"GREETING":"a\nb"},"secretRefs":[{"env":"PASSWORD","key":"password","secret":"store"}]},"health":{"livenessPath":"/health","readinessPath":"/ready","startupPath":"/health"},` +
		`"image":"` + image + `","port":8080,"resources":{"limits":{"cpu":"500m","memory":"128Mi"},"requests":{"cpu":"100m","memory":"64Mi"}},"scaling":{"mode":"fixed","replicas":3}}}`
	if got := a.last("/previews").body; got != want {
		t.Errorf("the preview asked for\n%s instead of\n%s", got, want)
	}

	final := b.form("/tenants/alpha/request", 0)
	b.post("/tenants/alpha/request", final)
	if b.status != 200 || b.at != "/operations/"+id {
		t.Fatalf("%d at %s", b.status, b.at)
	}
	wrote := a.wrote()
	if len(wrote) != 1 || wrote[0].route != "POST "+apps || wrote[0].epoch != epoch || !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7`).MatchString(wrote[0].key) || !strings.HasPrefix(wrote[0].body, `{"name":"web","spec":{`) || !strings.Contains(wrote[0].body, "9090") {
		t.Errorf("sent %+v", wrote) // 9090 is what the preview has shown
	}
	// The same button once more is the same request.
	b.post("/tenants/alpha/request", final)
	if wrote := a.wrote(); len(wrote) != 2 || wrote[0] != wrote[1] {
		t.Errorf("sent %+v", wrote)
	}
}

func (a *api) last(part string) (out sent) {
	a.turn.Lock()
	defer a.turn.Unlock()
	for _, s := range a.got {
		if strings.Contains(s.route, part) {
			out = s
		}
	}
	return out
}

func TestAMistakeIsShownWhereItCanBeCorrected(t *testing.T) {
	a := platform(t, "developer")
	a.free()
	b := open(t, a)
	a.set("POST /v1/tenants/alpha/previews", refused(422, "invalid_spec", `,"violations":[{"field":"spec.port","message":"it has to be a number"},{"field":"name","message":"it has to be small"},
		{"field":"spec.config.nonSecret.B","message":"it is too long"},{"field":"spec.config.secretRefs[1].key","message":"it is missing"},{"field":"spec.scaling","message":"choose one"},{"field":"spec.later","message":"nobody knows it"}]`))
	form := with(b.formAt("/tenants/alpha/new"), "name", "WEB", "port", "many")
	form["variable"], form["value"] = []string{"A", "", "B"}, []string{"1", "", "2"}
	form["secret-variable"], form["secret"], form["secret-key"] = []string{"C", "D"}, []string{"s", "s"}, []string{"k", ""}
	b.post("/tenants/alpha/new", form)
	if b.status != 422 {
		t.Fatalf("%d", b.status)
	}
	b.has("<title>Error: Request a new app", "There are 6 mistakes", `role="alert"`)
	summary := regexp.MustCompile(`<li><a href="#([^"]*)">([^<]*)</a></li>`).FindAllStringSubmatch(b.page, -1)
	want := [][2]string{{"form", "The form: Later: nobody knows it."}, {"name", "Name: It has to be small."}, {"port", "Port: It has to be a number."}, {"scaling", "Number of Pods: Choose one."},
		{"value-1", "Value of B: It is too long."}, {"secret-key-1", "Key 2 of the values from Secrets: It is missing."}}
	if len(summary) != len(want) {
		t.Fatalf("the summary is %q", summary)
	}
	for i, found := range summary {
		if found[1] != want[i][0] || html.UnescapeString(found[2]) != want[i][1] {
			t.Errorf("the summary has %q instead of %q", found[1:], want[i])
		}
		if !strings.Contains(b.page, `id="`+found[1]+`"`) {
			t.Errorf("%q leads nowhere", found[1])
		}
		if i > 0 && !strings.Contains(b.page, `id="`+found[1]+`-mistake"`) {
			t.Errorf("%q does not say what is wrong with it", found[1])
		}
	}
	if strings.Count(b.page, `aria-invalid="true"`) != 4 {
		t.Error("some inputs do not say that they are wrong")
	}
	back := b.form("/tenants/alpha/new", 0)
	if back.Get("name") != "WEB" || back.Get("port") != "many" || back["value"][1] != "2" {
		t.Errorf("what was typed is lost: %v", back)
	}
	if got := a.last("/previews").body; !strings.Contains(got, `"port":"many"`) {
		t.Errorf("the API got %s", got) // it explains what is wrong with a number
	}

	// What the API cannot see: a name twice, a value without a name, and a blocking finding
	a.set("POST /v1/tenants/alpha/previews", ok(preview(`{"field":"spec.image","message":"nobody has approved it","blocking":true},{"field":"spec.scaling","message":"one Pod is away while it is replaced","blocking":false}`))...)
	form["variable"], form["value"] = []string{"A", "A", ""}, []string{"1", "2", "3"}
	b.post("/tenants/alpha/new", with(form, "name", "web", "port", "1"))
	b.has("There are 3 mistakes", "Image: Nobody has approved it.", "Variable 2: A is there twice.", "Variable 3: Its value has no name.")
	if b.status != 422 || len(a.wrote()) != 0 {
		t.Errorf("%d", b.status)
	}
	form["variable"], form["value"] = nil, nil
	a.set("POST /v1/tenants/alpha/previews", ok(preview(`{"field":"spec.scaling","message":"one Pod is away while it is replaced","blocking":false}`))...)
	b.post("/tenants/alpha/new", form)
	b.has("Worth knowing", "Number of Pods: One Pod is away while it is replaced.")
	if b.status != 200 {
		t.Errorf("%d for a finding that blocks nothing", b.status)
	}
}

func TestAChangeStartsFromWhatIsApproved(t *testing.T) {
	a := platform(t, "developer")
	b := open(t, a)
	path := "/tenants/alpha/apps/web/change"
	form := b.formAt(path)
	if form.Get("base") != release || form.Get("image") != image || form.Get("available") != "" || form["variable"][0] != "GREETING" || form["secret-key"][0] != "password" {
		t.Errorf("the form has %v", form)
	}
	b.post(path, with(form, "port", "9090"))
	b.has("What would change", "Request this change")
	changed := regexp.MustCompile(`(?s)<h2 id="differences">.*?</table>`).FindString(b.page)
	if strings.Count(changed, "<tr>") != 2 || !strings.Contains(changed, ">8080<") || !strings.Contains(changed, ">9090<") {
		t.Errorf("the difference is %s", changed)
	}
	// Back to the form, with everything that was typed
	back := b.form(path, 0)
	b.post(path, back)
	if got := b.form(path, 0); b.status != 200 || got.Get("port") != "9090" || got.Get("base") != release {
		t.Errorf("%d with %v", b.status, got)
	}
	b.post(path, with(form, "port", "9090"))
	b.post("/tenants/alpha/request", b.form("/tenants/alpha/request", 0))
	if wrote := a.wrote(); len(wrote) != 1 || wrote[0].route != "POST "+apps+"/web/changes" || !strings.HasPrefix(wrote[0].body, `{"baseRelease":"`+release+`","spec":{`) || strings.Contains(wrote[0].body, `"name"`) {
		t.Errorf("sent %+v", wrote)
	}
	// Somebody else was faster.
	b.post(path, with(form, "base", older))
	if b.status != 409 {
		t.Errorf("%d for an old base", b.status)
	}
	b.has("The app has another release by now")
}

// A line can end in three ways, and a browser knows only one of them.
func TestAChangeKeepsTheEndsOfLines(t *testing.T) {
	a := platform(t, "developer")
	a.set("GET "+apps+"/web", ok(strings.Replace(appIn("Ready", ""), `"hello"`, `"a\r\nb\rc\nd"`, 1))...)
	b := open(t, a)
	path := "/tenants/alpha/apps/web/change"
	form := b.formAt(path)
	form["value"][0] = "a\r\nb\r\nc\r\nd" // what a browser makes of it
	b.post(path, form)
	if got := a.last("/previews").body; !strings.Contains(got, `"a\r\nb\rc\nd"`) {
		t.Errorf("the API got %s", got)
	}
	form["value"][0] = "a\r\nb"
	b.post(path, form)
	if got := a.last("/previews").body; !strings.Contains(got, `"a\nb"`) {
		t.Errorf("the API got %s", got)
	}
}

func TestARollbackAndARemovalSayWhatTheyDo(t *testing.T) {
	a := platform(t, "developer", "maintainer")
	b := open(t, a)
	b.get("/tenants/alpha/apps/web/history")
	b.has(`href="/tenants/alpha/apps/web/rollback?to=` + older + `"`)
	b.hasNot("rollback?to=" + release)
	b.get("/tenants/alpha/apps/web/rollback?to=" + release)
	if b.status != 422 {
		t.Errorf("%d for a release that cannot be restored", b.status)
	}
	b.get("/tenants/alpha/apps/web/rollback?to=" + older)
	b.has("Only web is affected", older, release)
	b.post("/tenants/alpha/request", b.form("/tenants/alpha/request", 0))

	b.get("/tenants/alpha/apps/web/decommission")
	b.has("This stops web in alpha for good. Nobody can start it again or roll it back.", "no other app is touched")
	form := b.form("/tenants/alpha/request", 0)
	a.set("POST "+apps+"/web/decommission", refused(422, "invalid_spec", `,"violations":[{"field":"confirmName","message":"it has to be the name of the app"}]`), answer{202, operationIn("Accepted", false, ""), false})
	b.post("/tenants/alpha/request", with(form, "confirm", "wbe"))
	if b.status != 422 {
		t.Errorf("%d for a wrong name", b.status)
	}
	b.has("Name of the app: It has to be the name of the app.", `aria-invalid="true"`)
	b.post("/tenants/alpha/request", with(b.form("/tenants/alpha/request", 0), "confirm", " web "))
	if b.at != "/operations/"+id {
		t.Errorf("%d at %s", b.status, b.at)
	}
	wrote := a.wrote()
	if len(wrote) != 3 || wrote[0].body != `{"baseRelease":"`+release+`","targetRelease":"`+older+`"}` || wrote[2].body != `{"baseRelease":"`+release+`","confirmName":"web"}` {
		t.Errorf("sent %+v", wrote)
	}
}

// Nobody can say whether the first request has arrived, so the second one has to be the same.
func TestALostAnswerCanBeAskedForAgain(t *testing.T) {
	a := platform(t, "developer")
	a.free()
	b := open(t, a)
	b.post("/tenants/alpha/new", with(b.formAt("/tenants/alpha/new"), "name", "web", "image", image))
	a.set("POST "+apps, answer{cut: true}, refused(503, "dependency_unavailable", ""), refused(429, "throttled", ""), answer{200, operationIn("Accepted", false, ""), false})
	b.post("/tenants/alpha/request", b.form("/tenants/alpha/request", 0))
	for again := 0; b.at != "/operations/"+id; again++ { // Go itself repeats a request with a key, if only its connection has ended
		if again > 3 {
			t.Fatalf("%d at %s", b.status, b.at)
		}
		b.has("Nobody can say whether the request has arrived", "nothing is carried out twice")
		b.post("/tenants/alpha/request", b.form("/tenants/alpha/request", 0))
	}
	wrote := a.wrote()
	if len(wrote) != 4 {
		t.Fatalf("sent %+v", wrote)
	}
	for _, w := range wrote[1:] {
		if w != wrote[0] {
			t.Errorf("a repetition differs:\n%+v\n%+v", wrote[0], w)
		}
	}
}

func TestARefusalSaysWhatToDo(t *testing.T) {
	a := platform(t, "developer")
	a.free()
	b := open(t, a)
	b.post("/tenants/alpha/new", with(b.formAt("/tenants/alpha/new"), "name", "web", "image", image))
	form := b.form("/tenants/alpha/request", 0)
	a.set("POST "+apps, refused(409, "app_operation_in_progress", `,"operationId":"`+other+`"`))
	b.post("/tenants/alpha/request", form)
	b.has("This is app_operation_in_progress", "Do something else.", `href="/operations/`+other+`"`, "c1")
	if b.status != 409 {
		t.Errorf("%d", b.status)
	}
	// Between the preview and the request, somebody has revoked the image.
	a.set("POST "+apps, refused(422, "policy_denied", `,"violations":[{"field":"spec.image","message":"it is revoked"}]`))
	b.post("/tenants/alpha/request", form)
	b.has("Image: It is revoked.")
	if got := b.form("/tenants/alpha/new", 0); b.status != 422 || got.Get("name") != "web" || got.Get("image") != image {
		t.Errorf("%d with %v", b.status, got)
	}
}

func TestWhoeverCannotReachThePlatformHearsThat(t *testing.T) {
	a := platform(t, "developer")
	b := open(t, a)
	a.Close()
	b.get("/tenants/alpha")
	if b.status != 502 {
		t.Errorf("%d", b.status)
	}
	b.has("The platform does not answer", "They go on without the platform", "Signed in as")
	b.hasNot(`class="state good"`)
}

// --- operations ---------------------------------------------------------------------------------

func TestAnOperationShowsHowFarItIs(t *testing.T) {
	a := platform(t, "developer")
	b := open(t, a)
	event := func(to string) string {
		return fmt.Sprintf(`{"operationId":%q,"toState":%q,"actor":"dana","occurredAt":"2026-12-23T01:00:00Z"}`, id, to)
	}
	path := func(states ...string) (out string) {
		for i, s := range states {
			if i > 0 {
				out += ","
			}
			out += event(s)
		}
		return `,"events":[` + out + `]`
	}
	for _, c := range []struct {
		state  string
		final  bool
		events string
		want   string
		live   bool
		close  string
	}{
		{"Accepted", false, path("Accepted"), "now later later later later", true, "Withdraw the request"},
		{"AwaitingApproval", false, path("Accepted", "PreparingChange", "AwaitingApproval"), "done now later later later", true, "Withdraw the request"},
		{"Merging", false, path("Accepted"), "done done now later later", true, ""},
		{"Blocked", false, path("Accepted"), "done done done now later", true, ""},
		{"Ready", true, path("Accepted", "Progressing", "Ready"), "done done done done done", false, ""},
		{"Rejected", true, path("Accepted", "PreparingChange", "AwaitingApproval", "Rejected"), "done ended later later later", false, ""},
		{"Failed", true, path("Accepted", "AwaitingApproval", "Approved", "Syncing", "Failed"), "done done done ended later", false, ""},
	} {
		a.set("GET /v1/operations/"+id, ok(operationIn(c.state, c.final, c.events))...)
		b.get("/operations/" + id)
		var got []string
		for _, found := range regexp.MustCompile(`<li class="(done|now|ended|later)"`).FindAllStringSubmatch(b.page, -1) {
			got = append(got, found[1])
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("%s is at %v instead of %s", c.state, got, c.want)
		}
		if strings.Contains(b.page, `data-every="3"`) != c.live {
			t.Errorf("the page of %s looks for news: %t", c.state, !c.live)
		}
		if closes := strings.Contains(b.page, `action="/operations/`+id+`/close"`); closes != (c.close != "") || !strings.Contains(b.page, c.close) {
			t.Errorf("%s can be closed: %t", c.state, closes)
		}
	}
	// After the merge, a maintainer can end the waiting.
	a = platform(t, "maintainer")
	a.set("GET /v1/operations/"+id, ok(operationIn("Blocked", false, path("Accepted")))...)
	b = open(t, a)
	b.get("/operations/" + id)
	b.has("Stop waiting for this release")
	form := b.form("/operations/"+id+"/close", 0)
	b.post("/operations/"+id+"/close", form)
	if b.status != 422 || len(a.wrote()) != 0 {
		t.Errorf("%d for no reason", b.status)
	}
	b.has("Reason: It is missing.")
	b.post("/operations/"+id+"/close", with(form, "comment", "a fix follows"))
	if wrote := a.wrote(); len(wrote) != 1 || wrote[0].body != `{"comment":"a fix follows"}` {
		t.Errorf("sent %+v", wrote)
	}
}

func TestListsGoOn(t *testing.T) {
	a := platform(t, "developer", "maintainer")
	a.set("GET /v1/tenants/alpha/operations?application=web&limit=50&open=true", ok(`{"items":[`+operationIn("Accepted", false, "")+`],"nextCursor":"n1"}`)...)
	a.set("GET /v1/tenants/alpha/operations?application=web&cursor=n1&limit=50&open=true", ok(`{"items":[]}`)...)
	a.set("GET /v1/tenants/alpha/audit?limit=100&since=2026-12-23T01%3A02%3A00Z", ok(`{"items":[{"operationId":"`+id+`","fromState":"Accepted","toState":"PreparingChange","actor":"git-worker","occurredAt":"2026-12-23T01:02:03Z"}]}`)...)
	b := open(t, a)
	b.get("/tenants/alpha/operations?application=web&open=true")
	b.has("update web", "application=web&amp;cursor=n1&amp;open=true", ` checked`)
	b.get("/tenants/alpha/operations?application=web&cursor=n1&open=true")
	b.has("Nothing was found.", "Back to the beginning")
	b.get("/tenants/alpha/audit?since=2026-12-23T01:02")
	b.has("git-worker", "23 Dec 2026, 01:02:03 UTC", `value="2026-12-23T01:02"`)
	b.get("/tenants/alpha/audit?since=yesterday")
	b.has("From: It has to be a time such as")
	if b.status != 422 {
		t.Errorf("%d for a wrong time", b.status)
	}
	b.get("/operations?id=+" + id)
	if b.at != "/operations/"+id {
		t.Errorf("at %s", b.at)
	}
}

// --- administrators --------------------------------------------------------------------------------

func administered(t *testing.T, mode string) *api {
	a := platform(t, "developer")
	a.set("GET /v1/admin/write-mode", ok(`{"mode":"`+mode+`","comment":"why not","changedBy":"vera","changedAt":"2026-12-23T01:00:00Z","unfinished":{"merges":1,"jobs":2},"obstacles":[{"code":"x","message":"main holds an emergency change"}]}`)...)
	a.set("PUT /v1/admin/write-mode", ok(`{"mode":"restricted"}`)...)
	a.set("GET /v1/admin/tenants", ok(`{"items":[{"name":"alpha","status":"Active","quota":{"pods":30,"cpuMillicores":4000,"memoryMebibytes":8192},"quotaInForce":false}]}`)...)
	a.set("PUT /v1/admin/tenants/alpha/quota", ok(`{"name":"alpha"}`)...)
	a.set("POST /v1/admin/tenants", answer{202, `{"name":"gamma"}`, false})
	a.set("GET /v1/admin/revocations", ok(`{"items":[{"image":"sha256:`+digest+`","inForce":true,"comment":"a leak","revokedBy":"vera","revokedAt":"2026-12-23T01:00:00Z","applications":[{"tenant":"alpha","application":"web"}]}]}`)...)
	a.set("POST /v1/admin/revocations", answer{202, `{"image":"x"}`, false})
	a.set("GET /v1/admin/events", ok(`{"items":[{"number":9,"kind":"tenant","change":"changed","tenant":"alpha","before":{"quotaPods":30},"after":{"quotaPods":7},"actor":"vera","occurredAt":"2026-12-23T01:00:00Z"}]}`)...)
	return a
}

func TestAnAdministratorPausesAndOpensThePlatform(t *testing.T) {
	a := administered(t, "open")
	b := open(t, a)
	b.has("Administration")
	b.get("/admin")
	b.has("Open: the platform takes new requests.", "main holds an emergency change", `href="http://127.0.0.1:3001"`)
	form := b.form("/admin", 0)
	b.post("/admin", form)
	if b.status != 422 || len(a.wrote()) != 0 {
		t.Errorf("%d for no reason", b.status)
	}
	b.post("/admin", with(form, "comment", "a repair"))
	a.set("GET /v1/platform", ok(`{"apiVersion":"v1","recoveryEpoch":"`+epoch+`","writeMode":"restricted"}`)...)
	a.set("GET /v1/admin/write-mode", ok(`{"mode":"restricted","unfinished":{"merges":1,"jobs":2}}`)...)
	b.get("/admin")
	b.has("1 merges and 2 proposals from before the pause", "Open the platform again")
	b.post("/admin", with(b.form("/admin", 0), "comment", "it is repaired"))
	if wrote := a.wrote(); len(wrote) != 2 || wrote[0].body != `{"comment":"a repair","mode":"restricted"}` || wrote[1].body != `{"comment":"it is repaired","mode":"open"}` {
		t.Errorf("sent %+v", wrote)
	}
	b.get("/tenants/alpha")
	b.has(`<p class="mode">Restricted: the operator has paused all new work.`)
	a.set("GET /v1/admin/write-mode", ok(`{"mode":"recovery"}`)...)
	b.get("/admin")
	b.has("Only the end of the recovery opens the platform again")
	b.hasNot(`action="/admin"`)
}

func TestAnAdministratorSetsQuotasAndRevokesImages(t *testing.T) {
	a := administered(t, "open")
	b := open(t, a)
	b.get("/admin/tenants?change=alpha")
	form := b.form("/admin/tenants/alpha/quota", 0)
	if form.Get("pods") != "30" || form.Get("cpu") != "4000m" || form.Get("memory") != "8192Mi" {
		t.Errorf("the form has %v", form)
	}
	b.post("/admin/tenants/alpha/quota", with(form, "pods", "seven", "cpu", "much", "memory", "8 GB"))
	b.has("There are 3 mistakes", "Pods: It has to be a whole number", `value="seven"`, "Change the quota of alpha")
	b.post("/admin/tenants/alpha/quota", with(form, "pods", "7", "cpu", "1.5", "memory", "2Gi"))
	b.get("/admin/tenants")
	form = b.form("/admin/tenants", 0)
	b.post("/admin/tenants", with(form, "name", "Gamma", "pods", "7", "cpu", "1", "memory", "1Gi"))
	b.has("There is one mistake", "Name: It has to be 1 to 40 small letters")
	a.set("POST /v1/admin/tenants", refused(422, "invalid_spec", `,"violations":[{"field":"name","message":"this name belongs to the platform"}]`), answer{202, `{"name":"gamma"}`, false})
	b.post("/admin/tenants", with(form, "name", "default"))
	b.has("Name: This name belongs to the platform.")
	b.post("/admin/tenants", with(form, "name", "gamma"))

	b.get("/admin/images")
	b.has("sha256:"+digest, "alpha/web", "a leak")
	form = b.form("/admin/images", 0)
	b.post("/admin/images", with(form, "image", "demo:latest", "confirm", "x"))
	b.has("Image: It has to end with a digest", "Reason: It is missing.")
	b.post("/admin/images", with(form, "image", image, "confirm", digest[:11], "comment", "a leak"))
	b.has("These are not the first 12 characters")
	b.post("/admin/images", with(form, "confirm", digest[:12]))
	var got []string
	for _, w := range a.wrote() {
		got = append(got, strings.TrimPrefix(w.route, "")+" "+w.body)
	}
	want := []string{`PUT /v1/admin/tenants/alpha/quota {"cpuMillicores":1500,"memoryMebibytes":2048,"pods":7}`,
		`POST /v1/admin/tenants {"name":"default","quota":{"pods":7,"cpuMillicores":1000,"memoryMebibytes":1024}}`,
		`POST /v1/admin/tenants {"name":"gamma","quota":{"pods":7,"cpuMillicores":1000,"memoryMebibytes":1024}}`,
		`POST /v1/admin/revocations {"comment":"a leak","image":"` + image + `"}`}
	for i := range got {
		if i >= len(want) || !same(got[i], want[i]) {
			t.Errorf("sent %s", got[i])
		}
	}
	if len(got) != len(want) {
		t.Errorf("sent %d requests instead of %d", len(got), len(want))
	}
	b.get("/admin/record")
	b.has("tenant changed", "quotaPods 30 -&gt; 7", "vera")
}

// same compares two requests, in whatever order their fields are.
func same(a, b string) bool {
	read := func(text string) (string, any) {
		route, body, _ := strings.Cut(text, " {")
		var out any
		_ = json.Unmarshal([]byte("{"+body), &out)
		return route, out
	}
	ra, xa := read(a)
	rb, xb := read(b)
	return ra == rb && fmt.Sprint(xa) == fmt.Sprint(xb)
}

func TestWhoeverIsNoAdministratorIsRefused(t *testing.T) {
	b := open(t, platform(t, "maintainer"))
	b.hasNot("Administration")
	b.get("/admin")
	if b.status != 403 {
		t.Errorf("%d", b.status)
	}
	b.has("This is forbidden")
}

// --- the frame ----------------------------------------------------------------------------------------

// Nothing in a page may need a style or a script of its own, because the policy forbids both.
func TestNoPageNeedsMoreThanThePolicyAllows(t *testing.T) {
	a := administered(t, "open")
	b := open(t, a)
	for _, path := range []string{"/", "/tenants/alpha", "/tenants/alpha/new", "/tenants/alpha/apps/web", "/tenants/alpha/apps/web/change", "/tenants/alpha/apps/web/decommission", "/tenants/alpha/operations", "/tenants/alpha/audit", "/operations/" + id, "/admin", "/admin/tenants", "/admin/images", "/admin/record", "/nowhere", "/signed-out"} {
		b.get(path)
		if found := regexp.MustCompile(`(?i)<style|\sstyle=|<script>|\son[a-z]+=|<iframe|<object|(src|href)="(https?:)?//[^"]*\.(js|css)`).FindString(b.page); found != "" {
			t.Errorf("%s has %q", path, found)
		}
		if strings.Contains(b.page, "<no value>") || strings.Contains(b.page, "ZgotmplZ") {
			t.Errorf("%s has a gap", path)
		}
		// Every label names an input, every ID is there once, and there is one heading of the first rank.
		all := regexp.MustCompile(`\sid="([^"]*)"`).FindAllStringSubmatch(b.page, -1)
		var ids []string
		for _, one := range all {
			if slices.Contains(ids, one[1]) {
				t.Errorf("%s has the ID %q twice", path, one[1])
			}
			ids = append(ids, one[1])
		}
		for _, one := range regexp.MustCompile(`(?:\sfor|aria-labelledby|aria-describedby)="([^"]*)"`).FindAllStringSubmatch(b.page, -1) {
			for wanted := range strings.FieldsSeq(one[1]) {
				if !slices.Contains(ids, wanted) {
					t.Errorf("%s has no %q", path, wanted)
				}
			}
		}
		if strings.Count(b.page, "<h1") != 1 {
			t.Errorf("%s has %d main headings", path, strings.Count(b.page, "<h1"))
		}
	}
	// The style sheet itself needs the fonts. All of it comes from the portal, and nothing from anybody else.
	kinds := map[string]string{".svg": "image/svg+xml", ".js": "text/javascript; charset=utf-8", ".css": "text/css; charset=utf-8", ".woff2": "font/woff2"}
	seen, wanted := map[string]bool{}, regexp.MustCompile(`["(](/static/[^")]*)[")]`).FindAllStringSubmatch(b.page, -1)
	for len(wanted) > 0 {
		link := wanted[0][1]
		wanted = wanted[1:]
		if seen[link] {
			continue
		}
		seen[link] = true
		answer, err := http.Get(b.portal.URL + link)
		if err != nil {
			t.Fatal(err)
		}
		text, _ := io.ReadAll(answer.Body)
		_ = answer.Body.Close()
		name, _, _ := strings.Cut(link, "?")
		if answer.StatusCode != 200 || !strings.Contains(answer.Header.Get("Cache-Control"), "immutable") || answer.Header.Get("Content-Type") != kinds[path.Ext(name)] || len(text) == 0 {
			t.Errorf("%d for %s with %q and %q", answer.StatusCode, link, answer.Header.Get("Cache-Control"), answer.Header.Get("Content-Type"))
		}
		if path.Ext(name) != ".css" {
			continue
		}
		for _, found := range regexp.MustCompile(`url\(([^)]*)\)`).FindAllStringSubmatch(string(text), -1) {
			if !strings.HasPrefix(found[1], "/static/") {
				t.Errorf("the style sheet needs %q", found[1])
			}
			wanted = append(wanted, found)
		}
	}
	if len(seen) != 6 {
		t.Errorf("a page needs %v", slices.Sorted(maps.Keys(seen)))
	}
}

func TestTheAddressHasToBeComplete(t *testing.T) {
	for _, wrong := range []string{"", "localhost:8082", "http://localhost:8082/", "ftp://x", "http://"} {
		if _, err := New(Config{Address: wrong}); err == nil {
			t.Errorf("%q was accepted", wrong)
		}
	}
	for d, want := range map[time.Duration]string{0: "just now", 90 * time.Second: "90 seconds ago", 3 * time.Minute: "3 minutes ago", 47 * time.Hour: "47 hours ago", 49 * time.Hour: "2 days ago"} {
		if got := ago(d); got != want {
			t.Errorf("%v is %q", d, got)
		}
	}
}
