package api

import (
	"bytes"
	"crypto/sha256"
	jsonv1 "encoding/json"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"sanad.internal/api/v1alpha1"
	"sanad.internal/internal/application/defaults"
	"sanad.internal/internal/application/policy"
	"sanad.internal/internal/application/render"
	"sanad.internal/internal/journal"
)

type wanted struct {
	Name          string         `json:"name"`
	Spec          defaults.Input `json:"spec"`
	BaseRelease   string         `json:"baseRelease"`
	TargetRelease string         `json:"targetRelease"`
	ConfirmName   string         `json:"confirmName"`
	Comment       string         `json:"comment"`
}

// normal brings a request into the form that is reviewed. Whatever the cluster would refuse
// because of its form is refused here.
func (s *server) normal(in defaults.Input) (v1alpha1.ApplicationSpec, error) {
	spec, err := defaults.Normalize(in)
	if invalid, ok := err.(defaults.InvalidSpec); ok {
		field, message, _ := strings.Cut(string(invalid), ": ")
		return spec, problem(invalidSpec, "The spec has no normal form.", violation{"spec." + field, message})
	} else if err != nil {
		return spec, err
	}
	spec.Lifecycle.State, spec.Release.Strategy = v1alpha1.Active, "rolling"
	text, err := json.Marshal(spec)
	if err != nil {
		return spec, err
	}
	var tree any
	if err := json.Unmarshal(text, &tree); err != nil {
		return spec, err
	}
	found := violations(s.contract.normal.Validate(tree))
	for i := range found {
		found[i].Field = "spec." + found[i].Field
	}
	if len(found) == 0 {
		found = inSpec(policy.Invalid(spec))
	}
	if len(found) > 0 {
		return spec, problem(invalidSpec, "The spec does not fit together.", found...)
	}
	return spec, nil
}

func inSpec(found []policy.Violation) (out []violation) {
	for _, v := range found {
		out = append(out, violation{"spec." + v.Field, v.Message})
	}
	return out
}

// stored is the normal form without the lifecycle and the release. The journal adds them
// when it knows their IDs.
func stored(spec v1alpha1.ApplicationSpec) (jsonv1.RawMessage, error) {
	text, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	var fields map[string]jsonv1.RawMessage
	if err := json.Unmarshal(text, &fields); err != nil {
		return nil, err
	}
	delete(fields, "lifecycle")
	delete(fields, "release")
	return jsonv1.Marshal(fields)
}

func (s *server) create(c *call) error {
	var in wanted
	if err := s.contract.body(c, "createApplication", &in); err != nil {
		return err
	}
	return s.deploy(c, "create", in.Name, in)
}

func (s *server) update(c *call) error {
	var in wanted
	if err := s.contract.body(c, "updateApplication", &in); err != nil {
		return err
	}
	return s.deploy(c, "update", c.PathValue("application"), in)
}

// deploy asks for a spec that the client has written.
func (s *server) deploy(c *call, kind, app string, in wanted) error {
	spec, err := s.normal(in.Spec)
	if err != nil {
		return err
	}
	text, err := stored(spec)
	if err != nil {
		return err
	}
	return s.submit(c, journal.Request{App: app, Type: kind, Base: in.BaseRelease, Spec: text, Fingerprint: render.Fingerprint(spec)}, render.Fingerprint(spec), func() error {
		found, err := s.denied(c, spec)
		if err == nil && len(found) > 0 {
			err = problem(policyDenied, "The spec is valid, but the platform's rules do not allow it.", found...)
		}
		return err
	})
}

// denied lists what the rules of today have against a spec.
func (s *server) denied(c *call, spec v1alpha1.ApplicationSpec) ([]violation, error) {
	found := inSpec(policy.Denied(spec, s.Registry, c.member.Tenant.Quota()))
	_, digest, _ := strings.Cut(spec.Image, "@sha256:")
	revoked, err := s.Journal.Revoked(c.Context(), digest)
	if revoked {
		found = append(found, violation{"spec.image", "this image was revoked"})
	}
	return found, err
}

// rollback asks for an earlier release again. Its spec comes from the journal, so nobody can
// change it on the way.
func (s *server) rollback(c *call) error {
	var in wanted
	if err := s.contract.body(c, "rollbackApplication", &in); err != nil {
		return err
	}
	app := c.PathValue("application")
	r := journal.Request{App: app, Type: "rollback", Base: in.BaseRelease, Target: in.TargetRelease}
	target, err := s.Journal.ByRelease(c.Context(), c.member.Tenant.ID, app, in.TargetRelease)
	if err != nil && !errors.Is(err, journal.ErrNotFound) {
		return err
	}
	// Without a target the journal refuses the request, after it has looked at everything
	// that is more important to know, such as an operation in progress.
	r.Spec, r.Fingerprint = target.Spec, target.Fingerprint
	return s.submit(c, r, in.TargetRelease, func() error {
		if target.State != "Ready" {
			return nil
		}
		spec, err := target.Application()
		if err != nil {
			return err
		}
		found, err := s.denied(c, spec)
		if found = append(inSpec(policy.Invalid(spec)), found...); err == nil && len(found) > 0 {
			err = problem(rollbackIneligible, "Today's rules no longer allow this release.", found...)
		}
		return err
	})
}

// retire asks to remove the workload of an app, or afterwards its record.
func (s *server) retire(kind string) func(*call) error {
	return func(c *call) error {
		var in wanted
		if err := s.contract.body(c, kind+"Application", &in); err != nil {
			return err
		}
		app := c.PathValue("application")
		if in.ConfirmName != app {
			return problem(invalidRequest, "Confirm the name of the app.", violation{"confirmName", "it has to be " + app})
		}
		r := journal.Request{App: app, Type: kind, Base: in.BaseRelease}
		if kind == "decommission" {
			base, err := s.Journal.ByRelease(c.Context(), c.member.Tenant.ID, app, in.BaseRelease)
			if err != nil && !errors.Is(err, journal.ErrNotFound) {
				return err
			}
			if err == nil {
				spec, err := base.Application()
				if err != nil {
					return err
				}
				spec.Lifecycle.State = v1alpha1.Decommissioned
				r.Spec, r.Fingerprint = base.Spec, render.Fingerprint(spec)
			}
		}
		return s.submit(c, r, "", nil)
	}
}

// submit starts an operation, or returns the one that the same request has started before.
// what says what is asked for, in the same words for every spelling of the request. rules
// is asked only about a new request, because rules can change after the first one.
func (s *server) submit(c *call, r journal.Request, what string, rules func() error) error {
	epoch, key := c.Header.Values("Recovery-Epoch"), c.Header.Values("Idempotency-Key")
	if len(epoch) != 1 || !s.contract.valid("epoch", epoch[0]) {
		return problem(invalidRequest, "Send the header Recovery-Epoch, with the value from GET /v1/platform.")
	}
	if len(key) != 1 || !s.contract.valid("key", key[0]) {
		return problem(invalidRequest, "Send the header Idempotency-Key, with a new UUIDv7 in small letters for every new request.")
	}
	intent, err := json.Marshal([]string{r.Type, r.App, r.Base, r.Target, what})
	if err != nil {
		return err
	}
	hash := sha256.Sum256(intent)
	r.Tenant, r.Principal, r.Epoch, r.Key, r.Intent, r.Policy = c.member.Tenant.ID, c.person, epoch[0], key[0], hash[:], s.Policy

	id, before, err := s.Journal.Prior(c.Context(), r.Tenant, r.Principal, r.Type, r.Key)
	switch {
	case err != nil:
		return err
	case id != "" && !bytes.Equal(before, r.Intent):
		return refusals["idempotency_conflict"].about(id)
	case id != "":
		return s.started(c, id, http.StatusOK)
	}
	if rules != nil {
		if err := rules(); err != nil {
			return err
		}
	}
	// Requests that arrive at the same moment can exceed this by a few. It only has to keep one
	// tenant from filling the queue without end.
	if open, err := s.Journal.Open(c.Context(), r.Tenant); err != nil {
		return err
	} else if open >= s.MostOpen {
		return problem(tooManyOpen, fmt.Sprintf("%d requests of this tenant are open. Wait until some have ended, or withdraw them.", open))
	}
	id, result, err := s.Journal.Accept(c.Context(), r)
	if err != nil {
		return err
	}
	switch result {
	case "created":
		slog.Info("accepted", "correlation_id", c.correlation, "operation", id, "tenant", c.member.Tenant.Name, "app", r.App, "type", r.Type)
		return s.started(c, id, http.StatusAccepted)
	case "replayed":
		return s.started(c, id, http.StatusOK)
	}
	refusal := refusals[result]
	if refusal == nil {
		return errors.New("the journal answered " + result)
	}
	if result == "app_operation_in_progress" {
		open, err := s.Journal.Operations(c.Context(), journal.Filter{Tenant: r.Tenant, App: r.App, Open: true, Limit: 1})
		if err == nil && len(open) == 1 {
			refusal = refusal.about(open[0].ID)
		}
	}
	return refusal
}

func (s *server) started(c *call, id string, status int) error {
	c.w.Header().Set("Location", "/v1/operations/"+id)
	return s.showOperation(c, id, status)
}

// closeOperation withdraws a request that has not been merged, or ends the wait for a merged release.
func (s *server) closeOperation(c *call) error {
	op, err := s.visible(c)
	if err != nil {
		return err
	}
	var in wanted
	if err := s.contract.body(c, "closeOperation", &in); err != nil {
		return err
	}
	settings, err := s.Journal.Settings(c.Context())
	if err != nil {
		return err
	}
	if settings.WriteMode == "recovery" {
		// The restored journal may show a request as open that is on main already.
		return problem(restrictedMode, "The platform is being restored. Nothing can be closed until the journal has been compared with Git.")
	}
	maintainer, comment := c.has("maintainer"), journal.Evidence{"comment": in.Comment}
	if op.MergeCommit == "" && !maintainer && !(op.Requester.ID == c.person && c.has("developer")) {
		return problem(forbidden, "Only the person who made the request or a maintainer can withdraw it.")
	}
	if op.MergeCommit == "" {
		result, err := s.Journal.CloseBeforeMerge(c.Context(), op.ID, "Cancelled", "withdrawn", c.person, comment)
		if err != nil {
			return err
		}
		switch result {
		case "closed":
			slog.Info("withdrawn", "correlation_id", c.correlation, "operation", op.ID)
			return s.showOperation(c, op.ID, http.StatusOK)
		case "merge_started":
			return problem(mergeStarted, "Read the operation again, and then decide.").about(op.ID)
		case "operation_closed":
			return problem(operationClosed, "").about(op.ID)
		} // it has been merged in the meantime
	}
	if !maintainer {
		return problem(forbidden, "After the merge, only a maintainer can stop waiting for the release.")
	}
	closing, err := s.Journal.CloseAfterMerge(c.Context(), op.ID, c.person, comment)
	if err != nil {
		return err
	}
	if !closing {
		return problem(operationClosed, "").about(op.ID)
	}
	slog.Info("stopped waiting", "correlation_id", c.correlation, "operation", op.ID)
	return s.showOperation(c, op.ID, http.StatusAccepted)
}

// preview shows what a request would ask for. It also shows what breaks a rule, because
// that is what a preview is for.
func (s *server) preview(c *call) error {
	var in wanted
	if err := s.contract.body(c, "previewApplication", &in); err != nil {
		return err
	}
	spec, err := s.normal(in.Spec)
	if err != nil {
		return err
	}
	text, err := stored(spec)
	if err != nil {
		return err
	}
	type finding struct {
		violation
		Blocking bool `json:"blocking"`
	}
	findings := []finding{}
	limit := c.member.Tenant.Quota()
	denied, err := s.denied(c, spec)
	if err != nil {
		return err
	}
	for _, v := range denied {
		findings = append(findings, finding{v, true})
	}
	if max(spec.Scaling.Replicas, spec.Scaling.MinReplicas) == 1 {
		findings = append(findings, finding{violation{"spec.scaling", "With a single replica, the app is away while its worker is replaced or its Pod restarts."}, false})
	}
	deployed, err := s.Journal.Deployed(c.Context(), c.member.Tenant.ID)
	if err != nil {
		return err
	}
	most := policy.Most(spec)
	all := most
	for name, text := range deployed {
		var other v1alpha1.ApplicationSpec
		if name == in.Name {
			continue // this request would replace it
		}
		if err := json.Unmarshal(text, &other); err != nil {
			return err
		}
		all = all.Plus(policy.Most(other))
	}
	if !all.Fits(limit) && most.Fits(limit) {
		findings = append(findings, finding{violation{"spec.resources", "Together with the tenant's other apps, this can be more than the quota: " + all.String() + "."}, false})
	}
	return c.answer(http.StatusOK, map[string]any{
		"normalizedSpec":  jsonv1.RawMessage(text),
		"specFingerprint": render.Fingerprint(spec),
		"requested":       map[string]any{"pods": most.Pods, "cpuMillicores": most.Millicores, "memoryMebibytes": most.Mebibytes, "withinQuota": all.Fits(limit)},
		"findings":        findings,
	})
}
