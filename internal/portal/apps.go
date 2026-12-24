package portal

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"uuid"

	"sanad.internal/api/v1alpha1"
	"sanad.internal/internal/answers"
	"sanad.internal/internal/application/defaults"
	"sanad.internal/internal/reason"
)

// tones are the colors and signs of the states. The word itself always stands beside them, and
// only what somebody has proven looks good.
var tones = map[string]string{
	"Ready":    "good",
	"Accepted": "busy", "PreparingChange": "busy", "Merging": "busy", "ReconciliationRequired": "busy", "Approved": "busy", "Syncing": "busy", "Progressing": "busy",
	"AwaitingApproval": "wait",
	"Blocked":          "bad", "Degraded": "bad", "Failed": "bad", "Rejected": "bad", "Conflict": "bad",
	"Unknown": "unknown", "ObservationUnknown": "unknown",
	"Deleted": "over", "Archived": "over", "Cancelled": "over", "Superseded": "over",
}

func (p *page) tenant() string { return p.r.PathValue("tenant") }

// trail is the way back from a page of a tenant.
func (p *page) trail(more ...crumb) []crumb {
	return append([]crumb{{"/", "Tenants"}, {link("tenants", p.tenant()), p.tenant()}}, more...)
}

func (p *page) home() error {
	tenants, err := read[answers.Page[answers.Membership]](p, "/v1/tenants", nil)
	if err != nil {
		return err
	}
	if len(tenants.Items) == 1 && !p.administrator() {
		return p.redirect(link("tenants", tenants.Items[0].Name))
	}
	return p.show(http.StatusOK, "home", view{Title: "Your tenants"})
}

// paged is the query for one part of a list.
func (p *page) paged(limit string, more ...string) url.Values {
	q := url.Values{"limit": {limit}}
	if cursor := p.r.URL.Query().Get("cursor"); cursor != "" {
		q.Set("cursor", cursor)
	}
	for i := 0; i < len(more); i += 2 {
		if more[i+1] != "" {
			q.Set(more[i], more[i+1])
		}
	}
	return q
}

// list is a page with a part of a list, and a link to the next one.
type list[T any] struct {
	Items []T
	More  string // address of the next part, or none
	First string // address of the first part, if this is another one
	Asked url.Values
	Open  []answers.Operation // that belong to it
	Lead  string              // about all of it
}

func listed[T any](p *page, found answers.Page[T]) list[T] {
	out, q := list[T]{Items: found.Items, Asked: p.r.URL.Query()}, p.r.URL.Query()
	if found.Next != "" {
		q.Set("cursor", found.Next)
		out.More = p.r.URL.Path + "?" + q.Encode()
	}
	if out.Asked.Get("cursor") != "" {
		q.Del("cursor")
		out.First = p.r.URL.Path + "?" + q.Encode()
	}
	return out
}

// tally says in one sentence how many apps and open requests a tenant has.
func tally(apps, open int, more bool) string {
	count := func(n int, one, many string) string {
		if n == 1 {
			return one
		}
		return strconv.Itoa(n) + many
	}
	requests := "no request is open"
	switch {
	case more:
		requests = "more than " + strconv.Itoa(open) + " requests are open"
	case open > 0:
		requests = count(open, "one request is open", " requests are open")
	}
	return count(apps, "One app", " apps") + ", and " + requests + "."
}

func (p *page) apps() error {
	found, err := read[answers.Page[answers.Application]](p, at("tenants", p.tenant(), "applications"), p.paged("50"))
	if err != nil {
		return err
	}
	open, err := read[answers.Page[answers.Operation]](p, at("tenants", p.tenant(), "operations"), url.Values{"open": {"true"}, "limit": {"20"}})
	if err != nil {
		return err
	}
	data := listed(p, found)
	data.Open = open.Items
	if len(found.Items) > 0 && data.More == "" && data.First == "" { // otherwise nobody has counted them
		data.Lead = tally(len(found.Items), len(open.Items), open.Next != "")
	}
	return p.show(http.StatusOK, "apps", view{Title: "Apps in " + p.tenant(), Tenant: p.tenant(), Section: "apps", Crumbs: []crumb{{"/", "Tenants"}}, Data: data})
}

// appPage is everything about one app.
type appPage struct {
	answers.Application
	Verdict, Message, Next string
	Chain                  *chain // of the release that it should run, or none
	Rows                   []row
	Open                   *answers.Operation // the one that has not ended
	Recent                 []answers.Operation
	Releases               []answers.Release
	Live                   bool // the page looks for news by itself
}

// Same says whether the open request is the one whose chain the page shows.
func (a appPage) Same() bool { return a.Chain != nil && a.Open != nil && a.Open.Release == a.Desired }

// current reads an app with its configuration.
func (p *page) current(name string) (answers.Application, v1alpha1.ApplicationSpec, error) {
	var spec v1alpha1.ApplicationSpec
	app, err := read[answers.Application](p, at("tenants", p.tenant(), "applications", name), nil)
	if err == nil && len(app.Spec) > 0 {
		err = json.Unmarshal(app.Spec, &spec)
	}
	return app, spec, err
}

func (p *page) app() error {
	name := p.r.PathValue("app")
	app, spec, err := p.current(name)
	if err != nil {
		return err
	}
	recent, err := read[answers.Page[answers.Operation]](p, at("tenants", p.tenant(), "operations"), url.Values{"application": {name}, "limit": {"5"}})
	if err != nil {
		return err
	}
	releases, err := read[answers.Page[answers.Release]](p, at("tenants", p.tenant(), "applications", name, "releases"), url.Values{"limit": {"5"}})
	if err != nil {
		return err
	}
	data := appPage{Application: app, Recent: recent.Items, Releases: releases.Items, Live: app.Lifecycle != "archived"}
	data.Message, data.Next = app.Explain()
	if app.Lifecycle == "active" && app.Desired != "" {
		// A release has the ID of the request that made it. The page is complete without its chain, if that is gone.
		origin, err := read[answers.Operation](p, at("operations", strings.TrimPrefix(app.Desired, "rel-")), nil)
		var refused *problem
		if err == nil {
			proof := sanad(app, origin)
			data.Chain, data.Verdict = &proof, verdict(app, origin.Reviewer)
		} else if !errors.As(err, &refused) || refused.Status != http.StatusNotFound {
			return err
		}
	}
	if len(app.Spec) > 0 {
		data.Rows = rows(spec)
	}
	for i, op := range recent.Items {
		if !op.Final {
			data.Open = &recent.Items[i]
			break
		}
	}
	if data.Open == nil { // then nobody waits any more, and there is nothing left to stop
		if cause, _, ok := strings.Cut(data.Next, " While the request is open,"); ok {
			data.Next = cause + " A fix or a rollback is possible now."
		}
	}
	return p.show(http.StatusOK, "app", view{Title: name + " in " + p.tenant(), Tenant: p.tenant(), Section: "apps", Crumbs: p.trail(), Data: data})
}

func (p *page) history() error {
	name := p.r.PathValue("app")
	found, err := read[answers.Page[answers.Release]](p, at("tenants", p.tenant(), "applications", name, "releases"), p.paged("50"))
	if err != nil {
		return err
	}
	return p.show(http.StatusOK, "history", view{Title: "Releases of " + name, Tenant: p.tenant(), Section: "apps", Crumbs: p.trail(crumb{link("tenants", p.tenant(), "apps", name), name}),
		Data: struct {
			App string
			list[answers.Release]
		}{name, listed(p, found)}})
}

// --- asking for something ----------------------------------------------------------

func (p *page) newForm() error {
	// A small app to begin with, and the platform's defaults for everything else.
	spec, err := defaults.Normalize(defaults.Input{Port: 8080, Resources: v1alpha1.Resources{Requests: v1alpha1.Amounts{CPU: "100m", Memory: "64Mi"}, Limits: v1alpha1.Amounts{CPU: "500m", Memory: "128Mi"}}})
	if err != nil {
		return err
	}
	f := edit(spec)
	return p.showForm(http.StatusOK, f)
}

func (p *page) changeForm() error {
	app, spec, err := p.current(p.r.PathValue("app"))
	if err != nil {
		return err
	}
	if len(app.Spec) == 0 {
		return &problem{Title: "This app cannot be changed yet", Detail: "Its first release is not approved.", Status: http.StatusConflict, Operation: app.Latest}
	}
	f := edit(spec)
	f.App, f.Base = app.Name, app.Desired
	return p.showForm(http.StatusOK, f)
}

func (p *page) showForm(status int, f *form) error {
	v := view{Title: "Request a change of " + f.App, Tenant: p.tenant(), Section: "apps", Crumbs: p.trail(crumb{link("tenants", p.tenant(), "apps", f.App), f.App}), Mistakes: f.Mistakes(), Data: f}
	if f.New = p.r.PathValue("app") == "" && f.Base == ""; f.New {
		v.Title, v.Crumbs = "Request a new app", p.trail()
	}
	return p.show(status, "form", v)
}

// planned is what the preview shows, and what the request then sends.
type planned struct {
	New         bool
	App, Base   string
	Needs       string
	Then        chain // what happens after the request
	Notes       []mistake
	Rows        []row
	Differences []difference
	Sent        []hidden
}

type hidden struct{ Name, Value string }

// plan shows what a request would ask for. Nothing has been requested by then.
func (p *page) plan() error {
	f := posted(p.r.PostForm)
	if name := p.r.PathValue("app"); name != "" {
		f.App = name
	}
	if p.r.PostForm.Get("action") == "edit" { // back from the preview
		return p.editAgain(f.App, f.Base, p.r.PostForm.Get("spec"), nil)
	}
	var before v1alpha1.ApplicationSpec
	if f.Base != "" {
		app, spec, err := p.current(f.App)
		if err != nil {
			return err
		}
		if app.Desired != f.Base {
			return &problem{Title: "The app has another release by now", Detail: "Somebody else's change came first. Begin again from the current release.", Status: http.StatusConflict, Code: "base_revision_conflict"}
		}
		before = spec
		f.keep(before)
	}
	f.own()
	var found answers.Preview
	err := p.ask("POST", at("tenants", p.tenant(), "previews"), nil, map[string]any{"name": f.App, "spec": f.spec()}, nil, &found)
	var refused *problem
	if errors.As(err, &refused) && len(refused.Violations) > 0 {
		f.blameAll(refused.Violations)
	} else if err != nil {
		return err
	}
	out := planned{New: f.Base == "", App: f.App, Base: f.Base, Then: ahead()}
	for _, finding := range found.Findings {
		if finding.Blocking {
			f.blame(finding.Field, finding.Message)
		} else {
			noted := form{}
			noted.blame(finding.Field, finding.Message)
			out.Notes = append(out.Notes, noted.mistakes...)
		}
	}
	if out.New && f.Mistake("name") == "" {
		reason, err := p.taken(f.App)
		if err != nil {
			return err
		}
		if reason != "" {
			f.blame("name", reason)
		}
	}
	if len(f.mistakes) > 0 {
		return p.showForm(http.StatusUnprocessableEntity, f)
	}
	var after v1alpha1.ApplicationSpec
	if err := json.Unmarshal(found.Spec, &after); err != nil {
		return err
	}
	out.Needs, out.Rows = found.Needs(), rows(after)
	kind, title := "create", "Check the new app "+f.App
	if !out.New {
		kind, title, out.Differences = "update", "Check the change of "+f.App, compare(before, after)
	}
	out.Sent = []hidden{{"kind", kind}, {"name", f.App}, {"base", f.Base}, {"spec", string(found.Spec)}}
	return p.show(http.StatusOK, "preview", view{Title: title, Tenant: p.tenant(), Section: "apps", Crumbs: p.trail(), Data: out})
}

// taken says why a new app cannot have this name, or "". The API would refuse the request for it, but
// that is late for somebody who has checked everything already.
func (p *page) taken(name string) (string, error) {
	app, err := read[answers.Application](p, at("tenants", p.tenant(), "applications", name), nil)
	var refused *problem
	switch {
	case errors.As(err, &refused) && refused.Status == http.StatusNotFound:
		return "", nil
	case err != nil:
		return "", err
	case app.Lifecycle == "archived": // which has set the name free
		return "", nil
	case app.Lifecycle == "retired":
		return "the app " + name + " was removed, and its name stays reserved until a maintainer archives it", nil
	}
	return "there is an app with the name " + name + " already", nil
}

// editAgain shows the form with a configuration that was sent before.
func (p *page) editAgain(name, base, text string, found []answers.Violation) error {
	var spec v1alpha1.ApplicationSpec
	if err := json.Unmarshal([]byte(text), &spec); err != nil {
		return &problem{Title: "The form cannot be read", Status: http.StatusBadRequest}
	}
	f, status := edit(spec), http.StatusOK
	f.App, f.Base = name, base
	if len(found) > 0 {
		f.blameAll(found)
		status = http.StatusUnprocessableEntity
	}
	return p.showForm(status, f)
}

// confirmation explains what somebody is about to ask for.
type confirmation struct {
	Kind, App   string
	Base        string
	Target, Now *answers.Release
	Sent        []hidden
}

var titles = map[string]string{"rollback": "Roll back ", "decommission": "Decommission ", "archive": "Archive "}

func (p *page) confirm() error {
	kind, name := p.r.PathValue("action"), p.r.PathValue("app")
	if titles[kind] == "" {
		return lost
	}
	return p.showConfirmation(http.StatusOK, kind, name, p.r.URL.Query().Get("to"), nil)
}

func (p *page) showConfirmation(status int, kind, name, target string, found []answers.Violation) error {
	app, err := read[answers.Application](p, at("tenants", p.tenant(), "applications", name), nil)
	if err != nil {
		return err
	}
	data := confirmation{Kind: kind, App: name, Base: app.Desired, Sent: []hidden{{"kind", kind}, {"name", name}, {"base", app.Desired}}}
	if kind == "rollback" {
		releases, err := read[answers.Page[answers.Release]](p, at("tenants", p.tenant(), "applications", name, "releases"), url.Values{"limit": {"100"}})
		if err != nil {
			return err
		}
		for i, r := range releases.Items {
			if r.ID == target && r.Eligible {
				data.Target = &releases.Items[i]
			}
			if r.ID == app.Desired {
				data.Now = &releases.Items[i]
			}
		}
		if data.Target == nil {
			return &problem{Title: "This release cannot be restored", Detail: "Choose one that the history offers for a rollback.", Status: http.StatusUnprocessableEntity, Code: "rollback_ineligible"}
		}
		data.Sent = append(data.Sent, hidden{"target", target})
	}
	v := view{Title: titles[kind] + name, Tenant: p.tenant(), Section: "apps", Crumbs: p.trail(crumb{link("tenants", p.tenant(), "apps", name), name}), Data: data}
	for _, one := range found {
		v.Mistakes = append(v.Mistakes, mistake{"confirm", "Name of the app", sentence(one.Message)})
	}
	return p.show(status, "confirm", v)
}

// request sends what somebody has checked. The key and the epoch were made with the page, so the
// same button never starts two operations, however often it is pressed.
func (p *page) request() error {
	sent := p.r.PostForm
	kind, name := sent.Get("kind"), sent.Get("name")
	path, body := at("tenants", p.tenant(), "applications", name, kind), map[string]any{"baseRelease": sent.Get("base")}
	switch kind {
	case "create":
		path, body = at("tenants", p.tenant(), "applications"), map[string]any{"name": name, "spec": jsontext.Value(sent.Get("spec"))}
	case "update":
		path = at("tenants", p.tenant(), "applications", name, "changes")
		body["spec"] = jsontext.Value(sent.Get("spec"))
	case "rollback":
		body["targetRelease"] = sent.Get("target")
	case "decommission", "archive":
		body["confirmName"] = strings.TrimSpace(sent.Get("confirm"))
	default:
		return lost
	}
	var op answers.Operation
	err := p.ask("POST", path, nil, body, map[string]string{"Idempotency-Key": sent.Get("key"), "Recovery-Epoch": sent.Get("epoch")}, &op)
	var refused *problem
	switch {
	case err == nil:
		return p.redirect(link("operations", op.ID))
	case !errors.As(err, &refused):
		return err
	case refused.passes():
		data := struct {
			*problem
			Sent []hidden
		}{problem: refused.forPeople("")} // the page itself says what to do
		for _, field := range []string{"kind", "name", "base", "spec", "target", "confirm", "key", "epoch"} {
			if sent.Has(field) {
				data.Sent = append(data.Sent, hidden{field, sent.Get(field)})
			}
		}
		// The API is away, so the page has to do without everything around it.
		p.write(p.w, refused.Status, "again", view{Title: "Nobody can say whether the request has arrived", Name: p.who.name, Token: p.who.token, Data: data, Tenant: p.tenant()})
		return nil
	case len(refused.Violations) > 0 && (kind == "create" || kind == "update"):
		return p.editAgain(name, sent.Get("base"), sent.Get("spec"), refused.Violations)
	case len(refused.Violations) > 0 && kind != "rollback":
		return p.showConfirmation(http.StatusUnprocessableEntity, kind, name, "", refused.Violations)
	}
	return err
}

// Once makes the key and the epoch of a request, which every form for one carries.
func (v view) Once() string { return uuid.NewV7().String() }

// --- operations ----------------------------------------------------------------------

func (p *page) operations() error {
	asked := p.r.URL.Query()
	found, err := read[answers.Page[answers.Operation]](p, at("tenants", p.tenant(), "operations"), p.paged("50", "application", strings.TrimSpace(asked.Get("application")), "open", asked.Get("open")))
	if err != nil {
		return err
	}
	return p.show(http.StatusOK, "operations", view{Title: "Operations in " + p.tenant(), Tenant: p.tenant(), Section: "operations", Crumbs: p.trail(), Data: listed(p, found)})
}

// find opens an operation whose ID somebody has, for example from the command line.
func (p *page) find() error {
	return p.redirect(link("operations", strings.TrimSpace(p.r.URL.Query().Get("id"))))
}

// step is one line of what has happened to a request.
type step struct {
	answers.Event
	Message string
	Begun   time.Time // when the request was made, because its times stand without the day
}

type operationPage struct {
	answers.Operation
	Chain  chain
	Steps  []step
	Close  string // what closing it means now, or nothing
	Merged bool   // then only a maintainer can
}

func (p *page) operation() error {
	op, err := read[answers.Operation](p, at("operations", p.r.PathValue("id")), nil)
	if err != nil {
		return err
	}
	return p.showOperation(http.StatusOK, op, nil)
}

func (p *page) showOperation(status int, op answers.Operation, found []mistake) error {
	data := operationPage{Operation: op, Chain: way(op)}
	for _, e := range op.Events {
		message, _ := reason.Explain(op.Type, e.To, e.Reason)
		data.Steps = append(data.Steps, step{e, message, op.Created})
	}
	slices.Reverse(data.Steps) // the newest first, because that is what somebody looks for
	switch place, open := places[op.State]; {
	case !open || op.State == "Merging" || op.State == "ReconciliationRequired":
	case place < 2:
		data.Close = "Withdraw the request"
	default:
		data.Close, data.Merged = "Stop waiting for this release", true
	}
	return p.show(status, "operation", view{Title: titled(op), Tenant: op.Tenant, Section: "operations", Mistakes: found, Data: data,
		Crumbs: []crumb{{"/", "Tenants"}, {link("tenants", op.Tenant), op.Tenant}, {link("tenants", op.Tenant, "apps", op.App), op.App}}})
}

func titled(op answers.Operation) string {
	return strings.ToUpper(op.Type[:1]) + op.Type[1:] + " " + op.App
}

func (p *page) close() error {
	id, comment := p.r.PathValue("id"), strings.TrimSpace(p.r.PostForm.Get("comment"))
	if comment == "" {
		op, err := read[answers.Operation](p, at("operations", id), nil)
		if err != nil {
			return err
		}
		return p.showOperation(http.StatusUnprocessableEntity, op, []mistake{{"comment", "Reason", "It is missing. It stays in the audit trail."}})
	}
	var op answers.Operation
	if err := p.ask("POST", at("operations", id, "close"), nil, map[string]string{"comment": comment}, nil, &op); err != nil {
		return err
	}
	return p.redirect(link("operations", id))
}

func (p *page) audit() error {
	since, until, mistakes := p.between()
	if len(mistakes) > 0 {
		return p.show(http.StatusUnprocessableEntity, "audit", view{Title: "Audit trail of " + p.tenant(), Tenant: p.tenant(), Section: "audit", Crumbs: p.trail(), Mistakes: mistakes, Data: listed(p, answers.Page[answers.Event]{})})
	}
	found, err := read[answers.Page[answers.Event]](p, at("tenants", p.tenant(), "audit"), p.paged("100", "since", since, "until", until))
	if err != nil {
		return err
	}
	return p.show(http.StatusOK, "audit", view{Title: "Audit trail of " + p.tenant(), Tenant: p.tenant(), Section: "audit", Crumbs: p.trail(), Data: listed(p, found)})
}

// between reads two times in UTC as the browser's own field writes them.
func (p *page) between() (since, until string, found []mistake) {
	read := func(name, label string) string {
		text := p.r.URL.Query().Get(name)
		if text == "" {
			return ""
		}
		for _, layout := range []string{"2006-01-02T15:04", "2006-01-02T15:04:05"} {
			if at, err := time.Parse(layout, text); err == nil {
				return at.Format(time.RFC3339)
			}
		}
		found = append(found, mistake{name, label, "It has to be a time such as 2026-12-31T08:00."})
		return ""
	}
	return read("since", "From"), read("until", "Until"), found
}

// boxes are the Pods of an app as somebody can count them at a glance. More than ten are no help.
func boxes(h answers.Health) []bool {
	if h.Replicas == nil || h.Replicas.Desired > 10 {
		return nil
	}
	out := make([]bool, h.Replicas.Desired)
	for i := range out {
		out[i] = i < h.Replicas.Available
	}
	return out
}
