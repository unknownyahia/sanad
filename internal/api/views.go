package api

import (
	jsonv1 "encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"sanad.internal/internal/journal"
	"sanad.internal/internal/reason"
)

func (s *server) getPlatform(c *call) error {
	found, err := s.Journal.Settings(c.Context())
	if err != nil {
		return err
	}
	c.w.Header().Set("Recovery-Epoch", found.Epoch)
	return c.answer(http.StatusOK, map[string]any{
		"apiVersion": "v1", "recoveryEpoch": found.Epoch, "writeMode": found.WriteMode,
		"idempotencyWindowSeconds": int(found.Idempotency.Seconds()), "reviewWindowSeconds": int(found.Review.Seconds()),
		"rolloutWindowSeconds": int(found.Rollout.Seconds()), "freshnessSeconds": int(found.Freshness.Seconds()),
	})
}

func (s *server) listTenants(c *call) error {
	all, err := s.Journal.Memberships(c.Context(), c.person)
	if err != nil {
		return err
	}
	type membership struct {
		Name  string   `json:"name"`
		Roles []string `json:"roles"`
	}
	out := list[membership]{Items: []membership{}}
	for _, m := range all {
		out.Items = append(out.Items, membership{m.Tenant.Name, m.Roles})
	}
	return c.answer(http.StatusOK, out)
}

type replicas struct {
	Desired   int `json:"desired"`
	Available int `json:"available"`
}

type health struct {
	Status    string    `json:"status"`
	Reason    string    `json:"reason,omitempty"`
	Observed  time.Time `json:"observedAt,omitzero"`
	LastKnown string    `json:"lastKnown,omitempty"`
	Replicas  *replicas `json:"replicas,omitempty"`
}

type application struct {
	Name      string            `json:"name"`
	Tenant    string            `json:"tenant"`
	Lifecycle string            `json:"lifecycleId"`
	State     string            `json:"lifecycleState"`
	Desired   string            `json:"desiredRelease,omitempty"`
	Spec      jsonv1.RawMessage `json:"spec,omitempty"`
	Serving   string            `json:"servingRelease,omitempty"`
	Health    health            `json:"health"`
	Latest    string            `json:"latestOperation,omitempty"`
}

func viewApp(tenant string) func(journal.App) application {
	return func(a journal.App) application {
		out := application{a.Name, tenant, a.Lifecycle, a.State, a.Desired, a.Spec, a.Serving,
			health{Status: a.Status, Reason: a.Reason, Observed: a.Observed.UTC(), LastKnown: a.LastKnown}, a.Latest}
		if a.Observed.IsZero() {
			out.Health.Observed = time.Time{}
		}
		if a.Replicas != nil && a.Available != nil {
			out.Health.Replicas = &replicas{*a.Replicas, *a.Available}
		}
		return out
	}
}

func (s *server) listApplications(c *call) error {
	var after string
	limit, _, err := c.page(&after)
	if err != nil {
		return err
	}
	found, err := s.Journal.Apps(c.Context(), c.member.Tenant.ID, after, limit+1)
	if err != nil {
		return err
	}
	return answerPage(c, found, limit, viewApp(c.member.Tenant.Name), func(a journal.App) any { return a.Name })
}

func (s *server) getApplication(c *call) error {
	found, err := s.Journal.App(c.Context(), c.member.Tenant.ID, c.PathValue("application"))
	if err != nil {
		return err
	}
	return c.answer(http.StatusOK, viewApp(c.member.Tenant.Name)(found))
}

func (s *server) listReleases(c *call) error {
	after := &journal.Position{}
	limit, more, err := c.page(after)
	if err != nil {
		return err
	}
	if !more {
		after = nil
	}
	app, tenant := c.PathValue("application"), c.member.Tenant.ID
	found, err := s.Journal.Releases(c.Context(), tenant, app, after, limit+1)
	if err != nil {
		return err
	}
	if len(found) == 0 && !more {
		if _, err := s.Journal.App(c.Context(), tenant, app); err != nil {
			return err // an app without releases is no unknown app
		}
	}
	type release struct {
		ID          string    `json:"id"`
		Operation   string    `json:"operationId"`
		State       string    `json:"state"`
		Fingerprint string    `json:"specFingerprint"`
		Image       string    `json:"image,omitempty"`
		MergeCommit string    `json:"mergeCommit,omitempty"`
		Created     time.Time `json:"createdAt"`
		Verified    time.Time `json:"verifiedAt,omitzero"`
		Eligible    bool      `json:"rollbackEligible"`
	}
	return answerPage(c, found, limit, func(r journal.Release) release {
		return release{r.ID, r.Operation, r.State, r.Fingerprint, r.Image, r.MergeCommit, r.Created.UTC(), utc(r.Verified), r.Eligible}
	}, func(r journal.Release) any { return journal.Position{Created: r.Created, ID: r.Operation} })
}

func utc(t time.Time) time.Time {
	if t.IsZero() {
		return t
	}
	return t.UTC()
}

type event struct {
	Operation string    `json:"operationId"`
	Sequence  int64     `json:"sequence"`
	From      string    `json:"fromState,omitempty"`
	To        string    `json:"toState"`
	Reason    string    `json:"reason,omitempty"`
	Actor     string    `json:"actor"`
	At        time.Time `json:"occurredAt"`
}

func viewEvent(e journal.Event) event {
	return event{e.Operation, e.Sequence, e.From, e.To, e.Reason, e.Actor.Name, e.At.UTC()}
}

type operation struct {
	ID          string    `json:"id"`
	Tenant      string    `json:"tenant"`
	Application string    `json:"application"`
	Type        string    `json:"type"`
	State       string    `json:"state"`
	Final       bool      `json:"final"`
	Reason      string    `json:"reason,omitempty"`
	Message     string    `json:"message,omitempty"`
	Release     string    `json:"releaseId,omitempty"`
	Requester   string    `json:"requestedBy"`
	Reviewer    string    `json:"reviewedBy,omitempty"`
	Review      string    `json:"reviewUrl,omitempty"`
	MergeCommit string    `json:"mergeCommit,omitempty"`
	Verified    string    `json:"verifiedRevision,omitempty"`
	Observed    time.Time `json:"observedAt,omitzero"`
	Created     time.Time `json:"createdAt"`
	Updated     time.Time `json:"updatedAt"`
	Deadline    time.Time `json:"deadlineAt"`
	Next        string    `json:"nextAction"`
	Events      []event   `json:"events,omitempty"`
}

func (s *server) viewOperation(o journal.Operation) operation {
	message, next := reason.Explain(o.Type, o.State, o.Reason)
	out := operation{ID: o.ID, Tenant: o.Tenant.Name, Application: o.App, Type: o.Type, State: o.State, Final: o.Closed(), Reason: o.Reason,
		Message: message, Requester: o.Requester.Name, Reviewer: o.Reviewer.Name, MergeCommit: o.MergeCommit, Verified: o.Verified,
		Observed: utc(o.Observed), Created: o.Created.UTC(), Updated: o.Updated.UTC(), Deadline: o.Deadline.UTC(), Next: next}
	if o.Type != "archive" {
		out.Release = o.Release()
	}
	if o.Number > 0 {
		if address, err := url.JoinPath(s.Forge, o.Tenant.Repository, "pulls", strconv.FormatInt(o.Number, 10)); err == nil {
			out.Review = address
		}
	}
	return out
}

// visible returns the operation in the path. For somebody who is not in its tenant, it does
// not exist.
func (s *server) visible(c *call) (journal.Operation, error) {
	id := c.PathValue("operationId")
	if !s.contract.valid("id", id) {
		return journal.Operation{}, problem(notFound, "")
	}
	found, err := s.Journal.Operation(c.Context(), id)
	if err != nil {
		return found, err
	}
	return found, s.member(c, found.Tenant.Name)
}

func (s *server) getOperation(c *call) error {
	if _, err := s.visible(c); err != nil {
		return err
	}
	return s.showOperation(c, c.PathValue("operationId"), http.StatusOK)
}

// showOperation sends an operation of the caller's tenant with its events.
func (s *server) showOperation(c *call, id string, status int) error {
	found, err := s.Journal.Operation(c.Context(), id)
	if err != nil {
		return err
	}
	events, err := s.Journal.Events(c.Context(), id)
	if err != nil {
		return err
	}
	out := s.viewOperation(found)
	for _, e := range events {
		out.Events = append(out.Events, viewEvent(e))
	}
	return c.answer(status, out)
}

func (s *server) listOperations(c *call) error {
	after, query := &journal.Position{}, c.URL.Query()
	limit, more, err := c.page(after)
	if err != nil {
		return err
	}
	if !more {
		after = nil
	}
	app, open := query.Get("application"), false
	if app != "" && !s.contract.valid("name", app) {
		return problem(invalidRequest, "application has to be the name of an app.")
	}
	if text := query.Get("open"); text != "" {
		if open, err = strconv.ParseBool(text); err != nil {
			return problem(invalidRequest, "open has to be true or false.")
		}
	}
	found, err := s.Journal.Operations(c.Context(), journal.Filter{Tenant: c.member.Tenant.ID, App: app, Open: open, Limit: limit + 1, After: after})
	if err != nil {
		return err
	}
	return answerPage(c, found, limit, s.viewOperation, func(o journal.Operation) any { return journal.Position{Created: o.Created, ID: o.ID} })
}

func (s *server) audit(c *call) error {
	var after journal.AuditPosition
	limit, _, err := c.page(&after)
	if err != nil {
		return err
	}
	since, until, err := c.between()
	if err != nil {
		return err
	}
	found, err := s.Journal.Audit(c.Context(), c.member.Tenant.ID, after, since, until, limit+1)
	if err != nil {
		return err
	}
	return answerPage(c, found, limit, viewEvent, func(e journal.Event) any { return e.Place })
}

// between reads the two ends of a time, either of which can be missing.
func (c *call) between() (since, until time.Time, err error) {
	for name, at := range map[string]*time.Time{"since": &since, "until": &until} {
		if text := c.URL.Query().Get(name); text != "" {
			if *at, err = time.Parse(time.RFC3339, text); err != nil {
				return since, until, problem(invalidRequest, name+" has to be a time such as 2026-12-22T20:00:00Z.")
			}
		}
	}
	return since, until, nil
}
