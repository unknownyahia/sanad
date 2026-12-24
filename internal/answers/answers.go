// Package answers holds what the command line and the portal read of the API's answers, and how
// they put it into words. Both use it, so nobody ever sees two different states of one app.
//
// contracts/openapi.yaml describes the answers in full.
package answers

import (
	"encoding/json/jsontext"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"sanad.internal/internal/reason"
)

// Page is one part of a list. Next is empty on the last one.
type Page[T any] struct {
	Items []T    `json:"items"`
	Next  string `json:"nextCursor"`
}

type Platform struct {
	Epoch string `json:"recoveryEpoch"`
	Mode  string `json:"writeMode"`
}

// Modes says what each write mode means.
var Modes = map[string]string{
	"open":       "Open: the platform takes new requests.",
	"restricted": "Restricted: the operator has paused all new work. What runs goes on, and reading works.",
	"recovery":   "Recovery: the platform is being restored. What runs goes on, and reading works.",
}

type Membership struct {
	Name  string   `json:"name"`
	Roles []string `json:"roles"`
}

type Operation struct {
	ID       string    `json:"id"`
	Tenant   string    `json:"tenant"`
	App      string    `json:"application"`
	Type     string    `json:"type"`
	State    string    `json:"state"`
	Final    bool      `json:"final"`
	Reason   string    `json:"reason"`
	Message  string    `json:"message"`
	Release  string    `json:"releaseId"`
	By       string    `json:"requestedBy"`
	Reviewer string    `json:"reviewedBy"`
	Review   string    `json:"reviewUrl"`
	Merge    string    `json:"mergeCommit"`
	Created  time.Time `json:"createdAt"`
	Updated  time.Time `json:"updatedAt"`
	Deadline time.Time `json:"deadlineAt"`
	Next     string    `json:"nextAction"`
	Events   []Event   `json:"events"`
}

// Reviewable reports whether a review is what is missing. After the approval, a request can stay
// in the same state for another reason, and a second approval would not help it.
func (o Operation) Reviewable() bool {
	return o.Review != "" && o.State == "AwaitingApproval" && (o.Reason == "" || o.Reason == "awaiting_review" || o.Reason == "approval_not_independent")
}

type Event struct {
	Operation string    `json:"operationId"`
	From      string    `json:"fromState"`
	To        string    `json:"toState"`
	Reason    string    `json:"reason"`
	Actor     string    `json:"actor"`
	At        time.Time `json:"occurredAt"`
}

type Application struct {
	Name      string         `json:"name"`
	Tenant    string         `json:"tenant"`
	Lifecycle string         `json:"lifecycleState"`
	Desired   string         `json:"desiredRelease"`
	Spec      jsontext.Value `json:"spec"` // of the desired release, and only in the answer for one app
	Serving   string         `json:"servingRelease"`
	Health    Health         `json:"health"`
	Latest    string         `json:"latestOperation"`
}

// Essence is everything about an app that is worth a new line. The time of the last look is not.
func (a Application) Essence() string {
	h := a.Health
	return fmt.Sprint(a.Lifecycle, a.Desired, a.Serving, h.Status, h.Reason, h.Last, h.Pods())
}

// Explain says how the app is, and who has to act. The second one can be empty. Nobody looks at an
// app before its first approval or after its end, so missing evidence is no fault there.
func (a Application) Explain() (message, next string) {
	switch {
	case a.Lifecycle == "pending":
		return "This app does not run yet. It starts after its first request is approved.", "Follow the open request."
	case a.Lifecycle == "archived" && a.Desired == "":
		return "This app never ran. Its first request ended before anything was installed.", ""
	case a.Lifecycle == "archived":
		return "This app was removed and archived. Nobody looks at it any more.", ""
	}
	return a.Health.explain()
}

func (a Application) Message() string { message, _ := a.Explain(); return message }

// Serves says which release does. If nobody has seen the app for a while, it can still be there.
func (a Application) Serves() string {
	switch {
	case a.Serving != "":
		return a.Serving
	case a.Lifecycle == "active" && a.Health.Status == "Unknown":
		return "unknown"
	}
	return "none"
}

type Health struct {
	Status   string    `json:"status"`
	Reason   string    `json:"reason"`
	Observed time.Time `json:"observedAt"`
	Last     string    `json:"lastKnown"`
	Replicas *struct {
		Desired   int `json:"desired"`
		Available int `json:"available"`
	} `json:"replicas"`
}

// alone says what a status means if the API has no reason for it.
var alone = map[string][2]string{
	"Progressing": {"New Pods are starting. The ones that are ready go on serving.", ""},
	"Degraded":    {"Fewer Pods serve than should.", "The developer looks whether the app still answers its health paths with 200."},
	"Deleted":     {"The app was removed. Its name stays reserved.", "A maintainer can archive it, which frees the name."},
}

func (h Health) explain() (message, next string) {
	message, next = reason.Explain("", "", h.Reason)
	if h.Reason == "" {
		message, next = alone[h.Status][0], alone[h.Status][1]
	}
	if h.Last != "" {
		message = strings.TrimSpace(message + " It was " + h.Last + " when it was last seen.")
	}
	return message, next
}

// Pods says how many there are. Nobody knows it before the first look at an app.
func (h Health) Pods() string {
	if h.Replicas == nil {
		return "unknown"
	}
	return fmt.Sprintf("%d of %d", h.Replicas.Available, h.Replicas.Desired)
}

type Release struct {
	ID        string    `json:"id"`
	Operation string    `json:"operationId"`
	State     string    `json:"state"`
	Image     string    `json:"image"`
	Created   time.Time `json:"createdAt"`
	Verified  time.Time `json:"verifiedAt"`
	Eligible  bool      `json:"rollbackEligible"`
}

// ShortImage leaves enough of the digest to tell two images apart.
func ShortImage(image string) string {
	name, digest, ok := strings.Cut(image, "@sha256:")
	if !ok || len(digest) <= 12 {
		return image
	}
	return name + "@" + digest[:12]
}

type Preview struct {
	Spec      jsontext.Value `json:"normalizedSpec"`
	Requested struct {
		Pods   int  `json:"pods"`
		CPU    int  `json:"cpuMillicores"`
		Memory int  `json:"memoryMebibytes"`
		Fits   bool `json:"withinQuota"`
	} `json:"requested"`
	Findings []Finding `json:"findings"`
}

// Needs says how much room the app needs in the quota of its tenant.
func (p Preview) Needs() string {
	fits := "fits into"
	if !p.Requested.Fits {
		fits = "does not fit into"
	}
	return fmt.Sprintf("A change starts one Pod more before it stops an old one. So this app needs room for %d Pods, %d millicores and %d MiB. That %s the tenant's quota.",
		p.Requested.Pods, p.Requested.CPU, p.Requested.Memory, fits)
}

type Finding struct {
	Violation
	Blocking bool `json:"blocking"`
}

type Violation struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// What only administrators see.

type WriteMode struct {
	Mode       string    `json:"mode"`
	Comment    string    `json:"comment"`
	By         string    `json:"changedBy"`
	At         time.Time `json:"changedAt"`
	Unfinished struct {
		Merges int `json:"merges"`
		Jobs   int `json:"jobs"`
	} `json:"unfinished"`
	Obstacles []struct {
		Message string `json:"message"`
	} `json:"obstacles"`
}

// Left says what has begun before a pause and has not ended.
func (m WriteMode) Left() string {
	if m.Unfinished.Merges+m.Unfinished.Jobs == 0 {
		return "nothing from before the pause"
	}
	return fmt.Sprintf("%d merges and %d proposals from before the pause", m.Unfinished.Merges, m.Unfinished.Jobs)
}

type Quota struct {
	Pods   int `json:"pods"`
	CPU    int `json:"cpuMillicores"`
	Memory int `json:"memoryMebibytes"`
}

func (q Quota) String() string {
	return fmt.Sprintf("%d Pods, %d millicores and %d MiB", q.Pods, q.CPU, q.Memory)
}

type Onboarding struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Reason  string `json:"reason"`
	Quota   Quota  `json:"quota"`
	InForce bool   `json:"quotaInForce"`
}

// Reached says how far a change of the tenant has come.
func (o Onboarding) Reached() string {
	switch {
	case o.Status != "Active":
		return o.Reason
	case !o.InForce:
		return "New requests are compared with it already, and the cluster gets it within seconds."
	}
	return "The cluster has this quota."
}

type Revocation struct {
	Image   string    `json:"image"`
	InForce bool      `json:"inForce"`
	Comment string    `json:"comment"`
	By      string    `json:"revokedBy"`
	At      time.Time `json:"revokedAt"`
	Apps    []struct {
		Tenant string `json:"tenant"`
		App    string `json:"application"`
	} `json:"applications"`
}

// NeededBy lists the apps that need a release with another image.
func (r Revocation) NeededBy() string {
	var names []string
	for _, a := range r.Apps {
		names = append(names, a.Tenant+"/"+a.App)
	}
	return strings.Join(names, ", ")
}

type Change struct {
	Kind    string         `json:"kind"`
	Change  string         `json:"change"`
	Tenant  string         `json:"tenant"`
	Person  string         `json:"person"`
	Before  map[string]any `json:"before"`
	After   map[string]any `json:"after"`
	Actor   string         `json:"actor"`
	Comment string         `json:"comment"`
	At      time.Time      `json:"occurredAt"`
}

// Title is such as "write mode changed".
func (e Change) Title() string { return strings.ReplaceAll(e.Kind, "_", " ") + " " + e.Change }

// Values names each value that is different, such as "quotaPods 30 -> 40".
func (e Change) Values() string {
	both := maps.Clone(e.Before)
	if both == nil {
		both = map[string]any{}
	}
	maps.Copy(both, e.After)
	var out []string
	for _, name := range slices.Sorted(maps.Keys(both)) {
		before, had := e.Before[name]
		after, has := e.After[name]
		switch {
		case had && has:
			out = append(out, fmt.Sprintf("%s %v -> %v", name, before, after))
		case had:
			out = append(out, fmt.Sprintf("%s %v -> none", name, before))
		default:
			out = append(out, fmt.Sprintf("%s %v", name, after))
		}
	}
	return strings.Join(out, ", ")
}
