// Package portal is the platform's web interface. It uses the API and nothing else, with the
// access token of whoever has signed in, so it can do exactly what that person may do.
//
// The pages are made here and work without any script. The browser gets no token, only a cookie
// with a random number. The tokens stay in the memory of this process, so everybody signs in
// again after it was stopped.
package portal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"sanad.internal/internal/answers"
)

// Config is what the portal needs to run.
type Config struct {
	API      string // address of the platform's API
	Address  string // of the portal itself, as a browser reaches it, such as http://localhost:8082
	Issuer   string // the identity provider, exactly as its tokens name it
	Client   string // the portal's name there
	Secret   string // and its password
	Registry string // where approved images are, for the explanations
	Graphs   string // address of the dashboards, if there are any
	HTTP     *http.Client
}

var (
	//go:embed pages/*.html
	pages embed.FS
	//go:embed static/*
	static embed.FS

	shown = promauto.NewCounterVec(prometheus.CounterOpts{Name: "sanad_portal_answers_total",
		Help: "Pages of the portal by route and HTTP status."}, []string{"route", "status"})
)

type portal struct {
	Config
	host     string
	secure   bool // whether the address needs a certificate
	pages    map[string]*template.Template
	assets   map[string]asset
	sessions sessions
	provider provider
}

type asset struct {
	content []byte
	kind    string
	version string
}

// New returns the portal as a handler.
func New(c Config) (http.Handler, error) {
	home, err := url.Parse(c.Address)
	if err != nil || home.Host == "" || home.Path != "" || home.Scheme != "http" && home.Scheme != "https" {
		return nil, fmt.Errorf("%q is no address such as http://localhost:8082", c.Address)
	}
	s := &portal{Config: c, host: home.Host, secure: home.Scheme == "https"}
	s.sessions.all = map[[32]byte]*session{}
	if err := s.load(); err != nil {
		return nil, err
	}
	routes := http.NewServeMux()
	routes.HandleFunc("GET /static/{name}", s.asset)
	routes.HandleFunc("GET /sign-in", s.signIn)
	routes.HandleFunc("GET /callback", s.callback)
	routes.HandleFunc("GET /signed-out", func(w http.ResponseWriter, _ *http.Request) {
		s.write(w, http.StatusOK, "message", view{Title: "You have signed out", Data: message{"Your session has ended, here and at the sign-in service.", "/", "Sign in again"}})
	})
	for route, show := range map[string]func(*page) error{
		"GET /{$}":       (*page).home,
		"POST /sign-out": (*page).signOut,

		"GET /tenants/{tenant}":                     (*page).apps,
		"GET /tenants/{tenant}/new":                 (*page).newForm,
		"POST /tenants/{tenant}/new":                (*page).plan,
		"GET /tenants/{tenant}/apps/{app}":          (*page).app,
		"GET /tenants/{tenant}/apps/{app}/history":  (*page).history,
		"GET /tenants/{tenant}/apps/{app}/change":   (*page).changeForm,
		"POST /tenants/{tenant}/apps/{app}/change":  (*page).plan,
		"GET /tenants/{tenant}/apps/{app}/{action}": (*page).confirm,
		"POST /tenants/{tenant}/request":            (*page).request,
		"GET /tenants/{tenant}/operations":          (*page).operations,
		"GET /tenants/{tenant}/audit":               (*page).audit,
		"GET /operations":                           (*page).find,
		"GET /operations/{id}":                      (*page).operation,
		"POST /operations/{id}/close":               (*page).close,

		"GET /admin":                         (*page).mode,
		"POST /admin":                        (*page).setMode,
		"GET /admin/tenants":                 (*page).onboardings,
		"POST /admin/tenants":                (*page).addTenant,
		"POST /admin/tenants/{tenant}/quota": (*page).setQuota,
		"GET /admin/images":                  (*page).revocations,
		"POST /admin/images":                 (*page).revoke,
		"GET /admin/record":                  (*page).record,

		"GET /": func(*page) error { return lost },
	} {
		routes.HandleFunc(route, s.signedIn(show))
	}
	return s.guard(routes), nil
}

// lost is the answer to an address that the portal does not have.
var lost = &problem{Title: "There is no such page", Status: http.StatusNotFound, Code: "not_found"}

// load reads the pages once, so a mistake in one of them shows at the start.
func (s *portal) load() error {
	s.assets, s.pages = map[string]asset{}, map[string]*template.Template{}
	address := func(name string) string { return "/static/" + name + "?v=" + s.assets[name].version }
	var fonts []string // and their addresses, which the style sheet needs
	for _, one := range []struct{ name, kind string }{{"plex-sans-400.woff2", "font/woff2"}, {"plex-sans-600.woff2", "font/woff2"}, {"plex-mono-400.woff2", "font/woff2"},
		{"icon.svg", "image/svg+xml"}, {"live.js", "text/javascript; charset=utf-8"}, {"style.css", "text/css; charset=utf-8"}} {
		text, err := static.ReadFile("static/" + one.name)
		if err != nil {
			return err
		}
		if one.name == "style.css" {
			text = []byte(strings.NewReplacer(fonts...).Replace(string(text)))
		}
		sum := sha256.Sum256(text)
		s.assets[one.name] = asset{text, one.kind, hex.EncodeToString(sum[:6])}
		if one.kind == "font/woff2" {
			fonts = append(fonts, "url("+one.name+")", "url("+address(one.name)+")")
		}
	}
	common, err := template.New("").Funcs(template.FuncMap{
		"asset":  address,
		"tone":   func(state string) string { return tones[state] },
		"over":   func(state string) bool { _, open := places[state]; return !open },
		"ago":    func(t time.Time) string { return ago(time.Since(t)) },
		"minute": func(t time.Time) string { return minute(t, time.Now()) },
		"small":  signOf,
		"clock":  clock,
		"tail":   byTail,
		"digest": byDigest,
		"boxes":  boxes,
		"own":    func(image string) string { return strings.TrimPrefix(answers.ShortImage(image), s.Registry) }, // all approved ones are there
		"at":     link,
		"add":    func(a, b int) int { return a + b },

		"image": func(f *form) input {
			i := f.Input("image")
			i.Help = "An approved image with its digest, such as " + s.Registry + "name@sha256:… A tag is not enough, because it can change."
			return i
		},
		"text":    text,
		"cell":    cells,
		"between": between,
		"releases": func(v view, app, serving string, full bool, items []answers.Release) releases {
			return releases{app, v.Tenant, serving, v.May("developer"), full, items}
		},
		"operations": func(v view, items []answers.Operation) operations {
			return operations{v.May("maintainer"), v.Name, items}
		},
	}).ParseFS(pages, "pages/layout.html", "pages/parts.html")
	if err != nil {
		return err
	}
	found, err := pages.ReadDir("pages")
	if err != nil {
		return err
	}
	for _, file := range found {
		if name := strings.TrimSuffix(file.Name(), ".html"); name != "layout" && name != "parts" {
			one := template.Must(common.Clone())
			if s.pages[name], err = one.ParseFS(pages, "pages/"+file.Name()); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *portal) asset(w http.ResponseWriter, r *http.Request) {
	found, ok := s.assets[r.PathValue("name")]
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", found.kind)
	if r.URL.Query().Get("v") == found.version { // another version has another address
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	_, _ = w.Write(found.content)
}

// The browser runs only the portal's own script, and nobody else's page can show this one inside
// itself. A tenant chooses many of the texts that appear here, such as the values of variables.
const policy = "default-src 'none'; style-src 'self'; font-src 'self'; script-src 'self'; img-src 'self'; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"

// guard lets nothing through that comes from another page.
func (s *portal) guard(next http.Handler) http.Handler {
	foreign := http.NewCrossOriginProtection()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		counted := &counter{w, http.StatusOK}
		for name, value := range map[string]string{"Content-Security-Policy": policy, "X-Content-Type-Options": "nosniff", "X-Frame-Options": "DENY",
			"Referrer-Policy": "same-origin", "Cross-Origin-Opener-Policy": "same-origin", "Cross-Origin-Resource-Policy": "same-origin", "Cache-Control": "no-store"} {
			w.Header().Set(name, value)
		}
		if s.secure {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		}
		switch {
		case r.Host != s.host && (r.Method == http.MethodGet || r.Method == http.MethodHead):
			// Another name for this computer. Cookies and the sign-in belong to one name only, and
			// a stranger's name that leads here must not see anything.
			http.Redirect(counted, r, s.Address+r.URL.RequestURI(), http.StatusFound)
		case r.Host != s.host || foreign.Check(r) != nil:
			s.write(counted, http.StatusForbidden, "message", view{Title: "This request came from another page", Data: message{"Nothing was changed.", "/", "Go to the portal"}})
		default:
			next.ServeHTTP(counted, r)
		}
		route := r.Pattern
		if route == "" {
			route = "unknown"
		}
		shown.WithLabelValues(route, fmt.Sprint(counted.status)).Inc()
		if !strings.HasPrefix(route, "GET /static/") {
			slog.Info("answered", "method", r.Method, "route", route, "status", counted.status, "ms", time.Since(started).Milliseconds())
		}
	})
}

type counter struct {
	http.ResponseWriter
	status int
}

func (c *counter) WriteHeader(status int) {
	c.status = status
	c.ResponseWriter.WriteHeader(status)
}

// page is one request of somebody who has signed in.
type page struct {
	*portal
	w   http.ResponseWriter
	r   *http.Request
	who *session
}

const largestForm = 256 << 10 // the API takes at most 64 KiB, and a form writes some characters with three

func (s *portal) signedIn(show func(*page) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := &page{s, w, r, s.sessions.find(r, s.cookie())}
		if p.who == nil {
			p.again()
			return
		}
		if r.Method == http.MethodPost {
			r.Body = http.MaxBytesReader(w, r.Body, largestForm)
			if err := r.ParseForm(); err != nil {
				p.fail(&problem{Title: "The form cannot be read", Detail: "It is too large, or it arrived incomplete.", Status: http.StatusBadRequest})
				return
			}
			if subtle.ConstantTimeCompare([]byte(r.PostForm.Get("token")), []byte(p.who.token)) != 1 {
				p.fail(&problem{Title: "This form is from another session", Detail: "Nothing was changed. Open the page again, and send it from there.", Status: http.StatusForbidden})
				return
			}
		}
		if err := show(p); err != nil {
			p.fail(err)
		}
	}
}

// again asks somebody to sign in, and brings them back to the same page. What they have sent in a
// form is lost, and they have to know that.
func (p *page) again() {
	if p.r.Method != http.MethodGet {
		p.write(p.w, http.StatusUnauthorized, "message", view{Title: "Your session has ended",
			Data: message{"Nothing was sent. Sign in, and then fill in the form again.", "/", "Sign in"}})
		return
	}
	p.redirect("/sign-in?to=" + url.QueryEscape(p.r.URL.RequestURI()))
}

func (p *page) redirect(to string) error {
	http.Redirect(p.w, p.r, to, http.StatusSeeOther)
	return nil
}

// view is what every page shows around its own content.
type view struct {
	Title    string
	Tenant   string // that the page is about, or none
	Section  string // of the navigation
	Crumbs   []crumb
	Mistakes []mistake
	Data     any

	Name    string // of whoever has signed in
	Token   string // for the forms
	Epoch   string // for the requests
	Asked   url.Values
	Mode    string // what it means, unless the platform is open
	Tenants []answers.Membership
	Admin   bool
}

type crumb struct{ To, Text string }

type message struct{ Text, To, Link string }

// member says whether the person belongs to the page's tenant. A page of another tenant looks like
// one that does not exist, also if it would only be a form.
func (v view) member() bool {
	return slices.ContainsFunc(v.Tenants, func(m answers.Membership) bool { return m.Name == v.Tenant })
}

// May says whether the person has one of the roles in the page's tenant. It only decides what the
// page offers. The API checks every request by itself.
func (v view) May(roles ...string) bool {
	for _, m := range v.Tenants {
		for _, role := range m.Roles {
			if m.Name == v.Tenant {
				for _, wanted := range roles {
					if role == wanted {
						return true
					}
				}
			}
		}
	}
	return false
}

// releases is the history of an app as a table.
type releases struct {
	App, Tenant string
	Serving     string // the one that serves, if the page knows it
	May         bool   // go back to one of them
	Full        bool   // with every column
	Items       []answers.Release
}

// operations is a list of requests as a table.
type operations struct {
	May   bool   // approve what others have asked for
	Name  string // of whoever looks
	Items []answers.Operation
}

// show answers with a page and everything around it.
func (p *page) show(status int, name string, v view) error {
	if err := p.surround(&v); err != nil {
		return err
	}
	if v.Tenant != "" && !v.member() {
		return lost
	}
	p.write(p.w, status, name, v)
	return nil
}

func (p *page) surround(v *view) error {
	platform, err := read[answers.Platform](p, "/v1/platform", nil)
	if err != nil {
		return err
	}
	tenants, err := read[answers.Page[answers.Membership]](p, "/v1/tenants", nil)
	if err != nil {
		return err
	}
	if platform.Mode != "open" {
		v.Mode = answers.Modes[platform.Mode]
	}
	v.Name, v.Token, v.Epoch, v.Asked = p.who.name, p.who.token, platform.Epoch, p.r.URL.Query()
	v.Tenants, v.Admin = tenants.Items, p.administrator()
	return nil
}

// administrator asks the API whether the person is one. The answer counts for a minute, and only
// for the navigation.
func (p *page) administrator() bool {
	if now := time.Now().Unix(); now-p.who.asked.Load() > 60 {
		_, err := read[answers.WriteMode](p, "/v1/admin/write-mode", nil)
		p.who.admin.Store(err == nil)
		p.who.asked.Store(now)
	}
	return p.who.admin.Load()
}

// write makes the whole page before it sends anything, so nobody sees half of one.
func (s *portal) write(w http.ResponseWriter, status int, name string, v view) {
	var out bytes.Buffer
	if err := s.pages[name].ExecuteTemplate(&out, "layout", v); err != nil {
		slog.Error("cannot make a page", "page", name, "error", err.Error())
		http.Error(w, "Something went wrong in the portal.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(out.Bytes())
}

// fail shows what went wrong, and what the person can do.
func (p *page) fail(err error) {
	var known *problem
	switch {
	case errors.Is(err, errSignIn):
		p.who = nil
		p.again()
		return
	case !errors.As(err, &known):
		if !errors.Is(err, context.Canceled) { // somebody who leaves is no fault
			slog.Error("a page failed", "route", p.r.Pattern, "error", err.Error())
		}
		known = &problem{Title: "Something went wrong in the portal", Status: http.StatusInternalServerError}
	}
	known = known.forPeople("Your apps go on running. Load this page again in a moment. If that does not help, tell the operator.")
	v := view{Title: known.Title, Tenant: p.r.PathValue("tenant"), Data: known}
	if around := p.surround(&v); around != nil { // the API is away as a whole
		v.Tenant, v.Name, v.Token = "", p.who.name, p.who.token
	} else if !v.member() {
		v.Tenant = ""
	}
	p.write(p.w, known.Status, "problem", v)
}
