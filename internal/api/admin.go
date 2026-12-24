package api

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode"

	"sanad.internal/internal/application/policy"
	"sanad.internal/internal/journal"
)

// This file holds the routes under /v1/admin. They show the names of all tenants and of the
// people who have changed something, but nothing of what a tenant has asked for or runs, except
// that an app needs a revoked image.

// administrator lets only those through whom the operator has put on the list. The database asks
// the same again for every change.
func (s *server) administrator(next func(*call) error) func(*call) error {
	return func(c *call) error {
		if is, err := s.Journal.IsAdministrator(c.Context(), c.person); err != nil {
			return err
		} else if !is {
			return problem(forbidden, "This needs an administrator of the platform.")
		}
		return next(c)
	}
}

type quota struct {
	Pods       int `json:"pods"`
	Millicores int `json:"cpuMillicores"`
	Mebibytes  int `json:"memoryMebibytes"`
}

type onboarding struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Quota   quota  `json:"quota"`
	InForce bool   `json:"quotaInForce"`
}

func viewOnboarding(o journal.Onboarding) onboarding {
	return onboarding{o.Name, o.Status, o.Reason, quota{o.Pods, o.Millicores, o.Mebibytes}, o.QuotaInForce}
}

func (s *server) adminTenants(c *call) error {
	all, err := s.Journal.Onboardings(c.Context())
	if err != nil {
		return err
	}
	out := list[onboarding]{Items: []onboarding{}}
	for _, o := range all {
		out.Items = append(out.Items, viewOnboarding(o))
	}
	return c.answer(http.StatusOK, out)
}

// addTenant only writes down that somebody wants the tenant. The API has no right to set one up,
// and no other process has it either. The operator's command make tenant does the rest.
func (s *server) addTenant(c *call) error {
	if err := s.notRestoring(c); err != nil {
		return err
	}
	var in struct {
		Name  string `json:"name"`
		Quota quota  `json:"quota"`
	}
	if err := s.contract.body(c, "adminCreateTenant", &in); err != nil {
		return err
	}
	result, err := s.Journal.RegisterTenant(c.Context(), in.Name, policy.Quota(in.Quota), c.person)
	switch {
	case errors.Is(err, journal.ErrReserved):
		return problem(policyDenied, "Choose another name.", violation{"name", err.Error()})
	case err != nil:
		return err
	case result == "different":
		return problem(policyDenied, "This tenant exists already, with another quota. Set its quota instead.", violation{"quota", "it differs from the one of the tenant"})
	}
	slog.Info("a tenant is wanted", "correlation_id", c.correlation, "tenant", in.Name, "result", result)
	return s.showTenant(c, in.Name, http.StatusAccepted)
}

func (s *server) showTenant(c *call, name string, status int) error {
	found, err := s.Journal.Onboarding(c.Context(), name)
	if err != nil {
		return err
	}
	return c.answer(status, viewOnboarding(found))
}

func (s *server) setQuota(c *call) error {
	name := c.PathValue("tenant")
	if !s.contract.valid("name", name) {
		return problem(notFound, "")
	}
	if err := s.notRestoring(c); err != nil {
		return err
	}
	var in quota
	if err := s.contract.body(c, "adminSetQuota", &in); err != nil {
		return err
	}
	if found, err := s.Journal.SetQuota(c.Context(), name, policy.Quota(in), c.person); err != nil {
		return err
	} else if !found {
		return problem(notFound, "")
	}
	slog.Info("a quota is set", "correlation_id", c.correlation, "tenant", name)
	return s.showTenant(c, name, http.StatusOK)
}

// notRestoring keeps changes out of a journal that is being compared with the ledger.
func (s *server) notRestoring(c *call) error {
	settings, err := s.Journal.Settings(c.Context())
	if err == nil && settings.WriteMode == "recovery" {
		err = problem(restrictedMode, "The platform is being restored. Tenants can be changed after that.")
	}
	return err
}

type obstacle struct {
	Kind    string    `json:"kind"`
	Tenant  string    `json:"tenant"`
	Person  string    `json:"person,omitempty"`
	Since   time.Time `json:"since"`
	Expires time.Time `json:"expiresAt,omitzero"`
	Message string    `json:"message"`
}

func viewObstacle(o journal.Obstacle) obstacle {
	message := "main of " + o.Tenant + " holds a change that the platform did not merge. Put the content of its last merge back."
	if o.Kind == "emergency_access" {
		message = o.Person + " has emergency access to main of " + o.Tenant + " until " + o.Expires.UTC().Format("15:04 UTC") + ". Take it back with make emergency-end."
	}
	return obstacle{o.Kind, o.Tenant, o.Person, o.Since.UTC(), utc(o.Expires), message}
}

func (s *server) getMode(c *call) error {
	m, err := s.Journal.Mode(c.Context())
	if err != nil {
		return err
	}
	type unfinished struct {
		Merges int `json:"merges"`
		Jobs   int `json:"jobs"`
	}
	out := struct {
		Mode       string     `json:"mode"`
		Comment    string     `json:"comment,omitempty"`
		By         string     `json:"changedBy,omitempty"`
		At         time.Time  `json:"changedAt,omitzero"`
		Unfinished unfinished `json:"unfinished"`
		Obstacles  []obstacle `json:"obstacles"`
	}{m.WriteMode, m.Comment, m.By, utc(m.At), unfinished{m.Merges, m.Jobs}, []obstacle{}}
	for _, o := range m.Obstacles {
		out.Obstacles = append(out.Obstacles, viewObstacle(o))
	}
	return c.answer(http.StatusOK, out)
}

func (s *server) setMode(c *call) error {
	var in struct {
		Mode    string `json:"mode"`
		Comment string `json:"comment"`
	}
	if err := s.contract.body(c, "adminSetWriteMode", &in); err != nil {
		return err
	}
	result, err := s.Journal.SetWriteMode(c.Context(), in.Mode, c.person, in.Comment)
	if err != nil {
		return err
	}
	switch result {
	case "recovery":
		return problem(writeModeConflict, "A store of the platform was lost. It can be opened as soon as make recover has put the stores together again.")
	case "obstacles":
		m, err := s.Journal.Mode(c.Context())
		if err != nil {
			return err
		}
		var found []string
		for _, o := range m.Obstacles {
			found = append(found, viewObstacle(o).Message)
		}
		return problem(writeModeConflict, strings.Join(append(found, "Then open the platform again."), " "))
	}
	slog.Info("the write mode is set", "correlation_id", c.correlation, "mode", in.Mode)
	return s.getMode(c)
}

type revocation struct {
	Image   string            `json:"image"`
	InForce bool              `json:"inForce"`
	Comment string            `json:"comment,omitempty"`
	By      string            `json:"revokedBy,omitempty"`
	At      time.Time         `json:"revokedAt"`
	Apps    []journal.AppName `json:"applications"`
}

func viewRevocation(r journal.Revocation) revocation {
	return revocation{"sha256:" + r.Digest, r.InForce, r.Comment, r.By, r.At.UTC(), r.Apps}
}

func (s *server) listRevocations(c *call) error {
	after := &journal.Position{}
	limit, more, err := c.page(after)
	if err != nil {
		return err
	}
	if !more {
		after = nil
	}
	found, err := s.Journal.Revocations(c.Context(), after, limit+1)
	if err != nil {
		return err
	}
	return answerPage(c, found, limit, viewRevocation, func(r journal.Revocation) any { return journal.Position{Created: r.At, ID: r.Digest} })
}

// revoke also works while the platform is paused or being restored, because a bad image does not
// wait for that.
func (s *server) revoke(c *call) error {
	var in struct {
		Image   string `json:"image"`
		Comment string `json:"comment"`
	}
	if err := s.contract.body(c, "adminRevokeImage", &in); err != nil {
		return err
	}
	digest := in.Image[strings.LastIndex(in.Image, ":")+1:]
	asked, err := s.Journal.RequestRevocation(c.Context(), digest, c.person, in.Comment)
	if err != nil {
		return err
	}
	if asked {
		slog.Info("an image is to be revoked", "correlation_id", c.correlation, "digest", digest)
	}
	found, err := s.Journal.Revocation(c.Context(), digest)
	if err != nil {
		return err
	}
	return c.answer(http.StatusAccepted, viewRevocation(found))
}

type change struct {
	Number  int64          `json:"number"`
	Kind    string         `json:"kind"`
	Change  string         `json:"change"`
	Tenant  string         `json:"tenant,omitempty"`
	Person  string         `json:"person,omitempty"`
	Before  map[string]any `json:"before"`
	After   map[string]any `json:"after"`
	Actor   string         `json:"actor"`
	Comment string         `json:"comment,omitempty"`
	At      time.Time      `json:"occurredAt"`
}

func (s *server) adminEvents(c *call) error {
	var before int64
	limit, _, err := c.page(&before)
	if err != nil {
		return err
	}
	since, until, err := c.between()
	if err != nil {
		return err
	}
	found, err := s.Journal.Changes(c.Context(), before, since, until, limit+1)
	if err != nil {
		return err
	}
	all := make([]change, len(found))
	for i, f := range found {
		all[i] = change{Number: f.Number, Kind: f.Kind, Change: f.Change, Tenant: f.Tenant, Person: f.Person, Actor: f.Actor, Comment: f.Comment, At: f.At.UTC()}
		if all[i].Before, err = values(f.Before); err == nil {
			all[i].After, err = values(f.After)
		}
		if err != nil {
			return fmt.Errorf("event %d: %w", f.Number, err)
		}
	}
	return answerPage(c, all, limit, func(c change) change { return c }, func(c change) any { return c.Number })
}

// values gives the columns of the database the kind of names that the rest of the API has.
func values(row []byte) (map[string]any, error) {
	var columns map[string]any
	if err := json.Unmarshal(row, &columns); err != nil {
		return nil, err
	}
	out := map[string]any{}
	for name, value := range columns {
		var camel strings.Builder
		up := false
		for _, r := range name {
			if r == '_' {
				up = true
				continue
			}
			if up {
				r, up = unicode.ToUpper(r), false
			}
			camel.WriteRune(r)
		}
		out[camel.String()] = value
	}
	return out, nil
}
