package portal

import (
	"cmp"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	"sanad.internal/internal/answers"
)

// A sanad is the chain of everybody who has passed something on, up to whoever has it now. Here
// it leads from a request to the Pods that run it. Each ring says who it was, when, and where that
// is written down. All of it stands in the journal, except the last ring of an app, which is the
// newest look at the cluster.

// chain is the way of one request in five rings.
type chain struct {
	Rings []ring
	Tone  string // of the state, which decides how the ring looks at which the request is
	Day   string // of the request. The times are in UTC, and name another day themselves
}

type ring struct {
	State string // done, now, ended or later
	Name  string // of the step
	Who   string // or what, or how it goes on
	When  string
	Ref   ref
}

// ref is the record of a step: what it is, its number or ID, and its address, if it has one.
type ref struct{ Word, ID, To string }

// places says at which ring a request is in each open state.
var places = map[string]int{"Accepted": 0, "PreparingChange": 0, "AwaitingApproval": 1, "Merging": 2, "ReconciliationRequired": 2, "Approved": 2, "Syncing": 3, "Progressing": 3, "Blocked": 3, "ObservationUnknown": 3}

// reached returns the ring at which a request is, and whether it goes on from there (now), has
// ended there (ended), or has arrived (done).
func reached(op answers.Operation) (at int, state string) {
	place, open := places[op.State]
	switch {
	case open:
		return place, "now"
	case op.State == "Ready" || op.State == "Deleted" || op.State == "Archived":
		return 4, "done"
	}
	for _, e := range op.Events { // it has ended where it was before
		if place, ok := places[e.To]; ok {
			at = place
		}
	}
	return at, "ended"
}

// ahead is a way of which nobody has gone a step.
func ahead() chain {
	return chain{Rings: []ring{{State: "later", Name: "Proposal", Who: "in the forge"}, {State: "later", Name: "Review", Who: "by somebody else"}, {State: "later", Name: "Merge", Who: "only Sanad can"},
		{State: "later", Name: "Rollout", Who: "Pod by Pod"}, {State: "later", Name: "Ready", Who: "when every Pod is checked"}}}
}

// here says how it stands in the ring at which a request is or has ended.
var here = map[string]string{
	"Accepted": "is being prepared", "PreparingChange": "is being prepared", "AwaitingApproval": "waits for a person",
	"Merging": "is running", "ReconciliationRequired": "is being checked", "Approved": "is being recorded",
	"Syncing": "is on its way", "Progressing": "Pod by Pod", "Blocked": "has stopped", "ObservationUnknown": "out of sight",
	"Rejected": "was refused", "Cancelled": "was withdrawn", "Conflict": "came too late", "Failed": "has failed", "Degraded": "is not complete", "Superseded": "was replaced",
}

// way is how far a request has come.
func way(op answers.Operation) chain {
	at, state := reached(op)
	first := func(to string) (when time.Time) {
		for _, e := range op.Events {
			if e.To == to {
				return e.At
			}
		}
		return when
	}
	last := func(to string) (when time.Time) {
		for _, e := range op.Events {
			if to == "" || e.To == to {
				when = e.At
			}
		}
		return when
	}
	then := func(t time.Time) string { return clock(t, op.Created) }

	proposal, commit := ref{}, ref{}
	if op.Review != "" {
		proposal = ref{Word: "Proposal", To: op.Review}
		if _, err := strconv.Atoi(path.Base(op.Review)); err == nil {
			proposal.ID = path.Base(op.Review)
		}
	}
	if op.Merge != "" {
		commit = ref{Word: "Commit", ID: op.Merge[:min(8, len(op.Merge))]}
		if repository, _, ok := strings.Cut(op.Review, "/pulls/"); ok { // the forge has both beside each other
			commit.To = repository + "/commit/" + op.Merge
		}
	}
	done := []ring{
		{Name: "Requested", Who: op.By, When: then(op.Created), Ref: ref{"Request", op.ID, ""}},
		{Name: "Approved", Who: cmp.Or(op.Reviewer, "a maintainer"), When: then(last("Merging")), Ref: proposal},
		{Name: "Merged", Who: "into main", When: then(last("Approved")), Ref: commit},
		{Name: "Rolled out", Who: "to the cluster", When: then(first("Progressing"))},
		{Name: "Ready", Who: "every Pod", When: then(last(op.State))},
	}
	later := ahead().Rings
	if op.Release != "" {
		done[3].Ref = ref{"Release", op.Release, ""}
	}
	switch op.Type {
	case "decommission":
		done[4].Name, done[4].Who, later[3].Who, later[4] = "Removed", "from the cluster", "its Pods go away", ring{State: "later", Name: "Removed", Who: "when nothing is left"}
	case "archive":
		done[4].Name, done[4].Who, later[3].Who, later[4] = "Archived", "its name is free", "nothing runs any more", ring{State: "later", Name: "Archived", Who: "then its name is free"}
	}

	out := chain{Tone: tones[op.State], Day: op.Created.UTC().Format("2 January 2006")}
	for i, one := range done {
		one.State = "done"
		if i > at {
			one = later[i]
		} else if i == at && state != "done" {
			one = ring{State: state, Name: later[i].Name, Who: here[op.State], When: then(last(""))}
			if state == "now" {
				one.When = "since " + cmp.Or(one.When, then(op.Updated))
			}
			if op.State == "AwaitingApproval" && !op.Reviewable() {
				one.Who = "waits" // for something else than a person
			}
			if i == 1 {
				one.Ref = ref{Word: proposal.Word, ID: proposal.ID} // the page itself says who can follow it now
			}
			if tones[op.State] == "bad" && op.Reason != "" {
				one.Ref = ref{Word: "Reason", ID: op.Reason}
			}
		}
		out.Rings = append(out.Rings, one)
	}
	return out
}

// sanad is the chain of the release that an app should run. A release that was ready once can have
// lost its Pods since, so the last ring says what the cluster has now.
func sanad(app answers.Application, op answers.Operation) chain {
	h := app.Health
	proven := h.Status == "Ready" && app.Serving == app.Desired
	late := proven && op.Final && op.State != "Ready"
	if late { // its Pods came up after somebody had stopped waiting for them, and only the cluster knows it
		op.State = "Ready"
	}
	out := way(op)
	for i, to := range map[int]string{0: link("operations", op.ID), 3: link("tenants", app.Tenant, "apps", app.Name, "history")} {
		if out.Rings[i].State == "done" {
			out.Rings[i].Ref.To = to
		}
	}
	if op.State != "Ready" { // it is still on its way, or it has not arrived
		return out
	}
	last := ring{State: "now", Name: "Running", Who: "nobody knows"}
	if h.Replicas != nil && h.Status != "Unknown" {
		last.Who = h.Pods() + " Pods"
	}
	switch out.Tone = tones[h.Status]; {
	case late:
		last.State, last.When = "done", "later than expected"
	case proven:
		last.State, last.When = "done", "verified "+out.Rings[4].When
	case h.Status == "Ready": // but another release serves
		out.Tone = "busy"
	case h.Reason != "":
		last.Ref = ref{Word: "Reason", ID: h.Reason}
	}
	out.Rings[4] = last
	return out
}

// verdict is what the page can prove about an app, in one sentence. It is empty if there is
// nothing to prove, or if nobody can.
func verdict(app answers.Application, reviewer string) string {
	h := app.Health
	if h.Status != "Ready" || h.Replicas == nil || h.Replicas.Available == 0 || app.Desired == "" || app.Serving != app.Desired {
		return ""
	}
	release := "the approved release"
	if reviewer != "" {
		release = "the release that " + reviewer + " approved"
	}
	switch count := h.Replicas.Available; {
	case count < h.Replicas.Desired:
		return h.Pods() + " Pods run " + release + "."
	case count == 1:
		return "Its only Pod runs " + release + "."
	default:
		return fmt.Sprintf("All %d Pods run %s.", count, release)
	}
}

// clock is a time as it stands in a list that begins at another one: without the day, if it is the same.
func clock(t, begun time.Time) string {
	t, begun = t.UTC(), begun.UTC()
	switch {
	case t.IsZero():
		return ""
	case t.Format(time.DateOnly) == begun.Format(time.DateOnly):
		return t.Format("15:04:05")
	}
	return t.Format("2 Jan, 15:04:05")
}

// sign is a chain so small that it fits into a list. It has no texts, so it says in one word what
// somebody can see.
type sign struct {
	Says  string
	Marks []mark
}

type mark struct {
	Look string // done, proven, later, or the tone of the ring at which it is
	X    float64
}

// small draws the rings up to the one at which something is, that one in its own look, and the rest as open.
func small(at int, look, says string) sign {
	out := sign{Says: says}
	for i := range 5 {
		one := mark{"later", 5 + 22*float64(i)}
		if i < at {
			one = mark{"done", 1.5 + 22*float64(i)}
		} else if i == at && look != "later" {
			one = mark{look, 1.5 + 22*float64(i)}
		}
		out.Marks = append(out.Marks, one)
	}
	return out
}

// signOf is the small chain of an app or of a request.
func signOf(one any) sign {
	switch one := one.(type) {
	case *answers.Operation:
		return signOf(*one)
	case answers.Operation:
		at, state := reached(one)
		look, says := tones[one.State], [5]string{"at the proposal", "at the review", "at the merge", "at the rollout", "complete"}[at]
		if state == "done" {
			look = "proven"
		}
		return small(at, look, says)
	case answers.Application:
		switch status := one.Health.Status; {
		case one.Lifecycle == "active" && status == "Ready":
			return small(4, "proven", "proven")
		case one.Lifecycle == "active" && status == "Degraded":
			return small(4, "bad", "broken at its Pods")
		case one.Lifecycle == "active" && (status == "Progressing" || status == "Blocked"):
			return small(3, tones[status], "at the rollout")
		}
	}
	return small(0, "later", "nothing is proven")
}
