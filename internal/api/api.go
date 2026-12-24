// Package api is the HTTP API of contracts/openapi.yaml. The command line uses nothing
// else, and neither will the portal.
//
// It accepts, reads and closes operations in the journal. It has no way to the forge, the
// cluster or the recovery store, so whoever breaks into it can ask for changes in the name
// of others, but cannot approve or apply one. In the name of an administrator, they could also
// pause or open the platform, set quotas and revoke images, and each of these leaves a record.
package api

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"golang.org/x/time/rate"

	"sanad.internal/internal/identity"
	"sanad.internal/internal/journal"
)

// Config is what the API needs to run.
type Config struct {
	Journal  *journal.Journal
	Identity *identity.Checker
	Registry string // where approved images are, for example localhost:5001/approved/
	Policy   string // the commit that the running admission rules came from
	Forge    string // the forge's address as a browser reaches it

	// How many requests one person can send in a second, for a while and at once.
	// The defaults are 20 and 60. A tenant can send three times as many, however many people it has.
	PerSecond float64
	Burst     int
	// How many operations of one tenant can be open at the same time. The default is 50.
	MostOpen int
}

// Routes and outcomes come from the contract, so nobody can make more of them by asking.
var (
	answers = promauto.NewCounterVec(prometheus.CounterOpts{Name: "sanad_api_answers_total",
		Help: "Answers of the API. The outcome is ok, or the code of the problem."}, []string{"route", "outcome"})
	answerTime = promauto.NewHistogramVec(prometheus.HistogramOpts{Name: "sanad_api_answer_seconds",
		Help: "Time from a request to its answer.", Buckets: []float64{.01, .025, .05, .1, .2, .3, .5, 1, 2.5, 5, 10}}, []string{"route"})
)

type server struct {
	Config
	contract *contract
	routes   *http.ServeMux
	turn     sync.Mutex
	limits   map[string]*rate.Limiter // of people and tenants
}

// call is one request of somebody who has signed in.
type call struct {
	*http.Request
	w           http.ResponseWriter
	correlation string
	person      string             // the caller's principal
	member      journal.Membership // of the tenant in the path
	outcome     string             // the code of an error, for the log
}

// New returns the API as a handler.
func New(c Config) (http.Handler, error) {
	if c.PerSecond == 0 {
		c.PerSecond, c.Burst = 20, 60
	}
	if c.MostOpen == 0 {
		c.MostOpen = 50
	}
	found, err := readContract()
	if err != nil {
		return nil, err
	}
	s := &server{Config: c, contract: found, routes: http.NewServeMux(), limits: map[string]*rate.Limiter{}}
	s.routes.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	s.routes.HandleFunc("GET /readyz", s.ready)
	for route, handle := range map[string]func(*call) error{
		"GET /v1/platform": s.getPlatform,
		"GET /v1/tenants":  s.listTenants,

		"POST /v1/tenants/{tenant}/previews":                                s.may(s.preview, "developer", "maintainer"),
		"GET /v1/tenants/{tenant}/applications":                             s.may(s.listApplications),
		"POST /v1/tenants/{tenant}/applications":                            s.may(s.create, "developer"),
		"GET /v1/tenants/{tenant}/applications/{application}":               s.may(s.getApplication),
		"GET /v1/tenants/{tenant}/applications/{application}/releases":      s.may(s.listReleases),
		"POST /v1/tenants/{tenant}/applications/{application}/changes":      s.may(s.update, "developer"),
		"POST /v1/tenants/{tenant}/applications/{application}/rollback":     s.may(s.rollback, "developer"),
		"POST /v1/tenants/{tenant}/applications/{application}/decommission": s.may(s.retire("decommission"), "maintainer"),
		"POST /v1/tenants/{tenant}/applications/{application}/archive":      s.may(s.retire("archive"), "maintainer"),
		"GET /v1/tenants/{tenant}/operations":                               s.may(s.listOperations),
		"GET /v1/tenants/{tenant}/audit":                                    s.may(s.audit, "auditor", "maintainer"),

		"GET /v1/operations/{operationId}":        s.getOperation,
		"POST /v1/operations/{operationId}/close": s.closeOperation,

		"GET /v1/admin/tenants":                s.administrator(s.adminTenants),
		"POST /v1/admin/tenants":               s.administrator(s.addTenant),
		"PUT /v1/admin/tenants/{tenant}/quota": s.administrator(s.setQuota),
		"GET /v1/admin/write-mode":             s.administrator(s.getMode),
		"PUT /v1/admin/write-mode":             s.administrator(s.setMode),
		"GET /v1/admin/revocations":            s.administrator(s.listRevocations),
		"POST /v1/admin/revocations":           s.administrator(s.revoke),
		"GET /v1/admin/events":                 s.administrator(s.adminEvents),
	} {
		s.routes.HandleFunc(route, s.signedIn(handle))
		for _, failure := range []code{internalError, dependencyUnavailable} {
			answers.WithLabelValues(route, failure.name) // begins at 0, or the first failure would not count as an increase
		}
	}
	// Whatever else somebody asks for. A caller who is not signed in does not learn whether it exists.
	s.routes.HandleFunc("/", s.signedIn(func(*call) error { return problem(notFound, "") }))
	return s, nil
}

// A request that takes longer has probably lost its database.
const longest = 10 * time.Second

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, stop := context.WithTimeout(r.Context(), longest)
	defer stop()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// The router answers a wrong method by itself, in plain text. For a client of this
	// contract, that is the same as a route that does not exist.
	r = r.WithContext(ctx)
	if _, route := s.routes.Handler(r); route == "" {
		s.signedIn(func(*call) error { return problem(notFound, "") })(w, r)
		return
	}
	s.routes.ServeHTTP(w, r)
}

func (s *server) ready(w http.ResponseWriter, r *http.Request) {
	if _, err := s.Journal.Settings(r.Context()); err != nil {
		slog.Warn("not ready", "error", err.Error())
		w.WriteHeader(http.StatusServiceUnavailable)
	}
}

// signedIn finds out who is calling, and answers with a problem if something goes wrong.
func (s *server) signedIn(next func(*call) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		c := &call{Request: r, w: w, correlation: strings.ToLower(rand.Text()[:16]), outcome: "ok"}
		defer func() {
			if broken := recover(); broken != nil {
				slog.Error("a request made the API panic", "correlation_id", c.correlation, "panic", broken)
				c.fail(errors.New("panic"))
			}
			route := r.Pattern
			if route == "" || route == "/" {
				route = "unknown"
			}
			answers.WithLabelValues(route, c.outcome).Inc()
			answerTime.WithLabelValues(route).Observe(time.Since(started).Seconds())
			slog.Info("answered", "correlation_id", c.correlation, "principal", c.person, "method", r.Method, "route", r.Pattern,
				"tenant", c.member.Tenant.Name, "outcome", c.outcome, "ms", time.Since(started).Milliseconds())
		}()
		if err := s.identify(c); err != nil {
			c.fail(err)
			return
		}
		if err := next(c); err != nil {
			c.fail(err)
		}
	}
}

func (s *server) identify(c *call) error {
	refused := func(detail string) error {
		c.w.Header().Set("WWW-Authenticate", `Bearer realm="sanad"`)
		return problem(unauthenticated, detail)
	}
	scheme, token, _ := strings.Cut(c.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") || token == "" {
		return refused("Send an access token in the header Authorization.")
	}
	caller, err := s.Identity.Check(c.Context(), token)
	if errors.Is(err, identity.ErrRefused) {
		slog.Info("refused a token", "correlation_id", c.correlation, "reason", err.Error())
		return refused("The access token is not valid here, or no longer valid.")
	} else if err != nil {
		slog.Error("cannot check tokens", "correlation_id", c.correlation, "error", err.Error())
		return problem(dependencyUnavailable, "Nobody can be identified at the moment. Try again later.")
	}
	// Before the journal is asked, so that a flood of requests does not reach the database.
	if !s.allows("person "+caller.Issuer+" "+caller.Subject, 1) {
		return problem(throttled, "Send fewer requests.")
	}
	c.person, err = s.Journal.Principal(c.Context(), caller.Issuer, caller.Subject, caller.Name)
	return err
}

// allows counts a request of a person or a tenant. Each of them has an allowance of its own,
// so one that sends too much does not slow anybody else down.
func (s *server) allows(who string, times int) bool {
	s.turn.Lock()
	defer s.turn.Unlock()
	found := s.limits[who]
	if found == nil {
		if len(s.limits) >= 10_000 {
			clear(s.limits) // forgives everybody once, which is better than growing without end
		}
		found = rate.NewLimiter(rate.Limit(s.PerSecond*float64(times)), s.Burst*times)
		s.limits[who] = found
	}
	return found.Allow()
}

// may lets members of the tenant in the path through, and among them those with one of the
// roles. Without roles, every member may. For everybody else the tenant does not exist.
func (s *server) may(next func(*call) error, roles ...string) func(*call) error {
	return func(c *call) error {
		if app := c.PathValue("application"); !s.contract.valid("name", c.PathValue("tenant")) || app != "" && !s.contract.valid("name", app) {
			return problem(notFound, "")
		}
		if err := s.member(c, c.PathValue("tenant")); err != nil {
			return err
		}
		if len(roles) == 0 || c.has(roles...) {
			return next(c)
		}
		return problem(forbidden, "This needs the role "+strings.Join(roles, " or ")+" in this tenant.")
	}
}

// member finds out what the caller may do in a tenant. The roles are read for every request,
// so a role that is taken away counts at once.
func (s *server) member(c *call, tenant string) error {
	all, err := s.Journal.Memberships(c.Context(), c.person)
	if err != nil {
		return err
	}
	for _, m := range all {
		if m.Tenant.Name == tenant {
			c.member = m
			if !s.allows("tenant "+m.Tenant.ID, 3) {
				return problem(throttled, "The people of this tenant together send too many requests.")
			}
			return nil
		}
	}
	return problem(notFound, "")
}

func (c *call) has(roles ...string) bool {
	for _, role := range roles {
		if c.member.Has(role) {
			return true
		}
	}
	return false
}

// page reads the limit and the cursor of a list. A cursor is the place of the last entry of
// the page before. It says nothing that the client has not seen.
func (c *call) page(after any) (limit int, more bool, err error) {
	query := c.URL.Query()
	limit = 50
	if text := query.Get("limit"); text != "" {
		if limit, err = strconv.Atoi(text); err != nil || limit < 1 || limit > 100 {
			return 0, false, problem(invalidRequest, "limit has to be a number from 1 to 100.")
		}
	}
	if text := query.Get("cursor"); text != "" {
		decoded, err := base64.RawURLEncoding.DecodeString(text)
		if err != nil || len(text) > 512 || json.Unmarshal(decoded, after, json.RejectUnknownMembers(true)) != nil {
			return 0, false, problem(invalidRequest, "Use a cursor as it came with the last page.")
		}
		more = true
	}
	return limit, more, nil
}

func cursor(place any) string {
	text, err := json.Marshal(place)
	if err != nil {
		panic(err) // places are simple structures
	}
	return base64.RawURLEncoding.EncodeToString(text)
}

type list[T any] struct {
	Items []T    `json:"items"`
	Next  string `json:"nextCursor,omitempty"`
}

// answerPage sends one page. The caller has asked the journal for one entry more than the
// limit, to know whether another page follows.
func answerPage[T, V any](c *call, found []T, limit int, show func(T) V, place func(T) any) error {
	out := list[V]{Items: []V{}}
	if len(found) > limit {
		found = found[:limit]
		out.Next = cursor(place(found[limit-1]))
	}
	for _, item := range found {
		out.Items = append(out.Items, show(item))
	}
	return c.answer(http.StatusOK, out)
}
