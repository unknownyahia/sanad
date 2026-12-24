// Package reason says in plain words why an operation is where it is, and who has to act. The
// API and the merge service use the same words, so a reviewer reads in the forge what the
// developer reads on the command line.
package reason

// Explain returns what a state means and who has to do what next. kind is the type of the
// operation. An empty reason is fine.
func Explain(kind, state, reason string) (message, next string) {
	if words, ok := reasons[reason]; ok {
		message, next = words[0], words[1]
	}
	if words, ok := states[state]; ok {
		if message == "" {
			message = words[0]
		}
		// A final state has its own way out. In an open one, the reason says who has to act.
		if next == "" || final[state] {
			next = words[1]
		}
	}
	switch {
	case state == "Ready" || state == "Archived":
		message = states[state][0]
	case (state == "Failed" || state == "Degraded") && (kind == "decommission" || kind == "archive"):
		next = "A maintainer requests the " + kind + " again."
	case state == "Cancelled" && reason == "review_expired":
		next = reasons[reason][1]
	}
	return message, next
}

const nobody = "Nobody has to act. "

var states = map[string][2]string{
	"Accepted":               {"The request is stored.", nobody + "The platform is about to prepare the proposal."},
	"PreparingChange":        {"The platform is preparing the proposal.", nobody + "The proposal appears in the forge in a moment."},
	"AwaitingApproval":       {"The proposal waits for a review.", "A maintainer who did not make the request reviews the proposal."},
	"Merging":                {"The merge is running.", nobody + "Read the operation again in a moment."},
	"ReconciliationRequired": {"The answer to the merge was lost, so nobody knows yet whether it took place.", nobody + "The platform looks at main once no old call can still arrive. That takes about a minute."},
	"Approved":               {"The change is merged.", nobody + "The platform is recording the merge in the recovery store."},
	"Syncing":                {"The merged change is on its way into the cluster.", nobody + "Read the operation again in a moment."},
	"Progressing":            {"The cluster has the change and is carrying it out.", nobody + "Read the operation again in a moment."},
	"Blocked":                {"Something keeps the change from being carried out.", "The operator finds out what is in the way."},
	"ObservationUnknown":     {"Nobody can see the current state of the app.", "The operator brings the observation back."},
	"Ready":                  {"The change is complete, and all Pods of its release were ready.", "Nothing is left to do."},
	"Deleted":                {"The workload is removed.", "A maintainer can archive the app, which frees its name."},
	"Archived":               {"The app is archived.", "Nothing is left to do. The name can be used again."},
	"Rejected":               {"A maintainer has asked for changes.", "The developer reads the review and sends a new request."},
	"Cancelled":              {"The request was withdrawn.", "Nothing is left to do."},
	"Conflict":               {"The app has changed since the request was made.", "The developer reads the app again and sends a new request against its current release."},
	"Failed":                 {"The request has failed.", "The developer corrects the cause and sends a new request."},
	"Degraded":               {"The release has reached the cluster but does not serve completely.", "The developer sends a fix, or rolls back if there is an earlier release. Until then the merged spec stays in force."},
	"Superseded":             {"An administrator's change in Git has replaced this release.", "Nothing is left to do."},
}

var final = map[string]bool{"Ready": true, "Deleted": true, "Archived": true, "Rejected": true, "Cancelled": true, "Conflict": true,
	"Failed": true, "Degraded": true, "Superseded": true}

var reasons = map[string][2]string{
	"awaiting_review":          {"No current approval of an eligible maintainer.", "A maintainer who did not make the request reviews the proposal."},
	"approval_not_independent": {"The requester has approved the proposal, so it cannot be merged.", "The requester opens the proposal again, presses Finish review, and chooses Request changes. That takes the approval back. Then another maintainer approves."},
	"proposal_changed":         {"The proposal in the forge is closed, or it is no longer the one that was requested.", "The requester withdraws the request and sends it again. Only the operator can open a closed proposal again."},
	"repository_busy":          {"Another merge is running in this tenant's repository.", nobody + "It goes on by itself."},
	"outside_change":           {"main was changed outside the platform, so nothing is merged.", "The operator puts main back to its last recorded content."},
	"forge_unavailable":        {"The forge cannot be reached.", "The operator brings the forge back. The operation then goes on by itself, at the latest after about five minutes."},
	"merge_unresolved":         {"The answer to the merge was lost.", nobody + "The platform looks at main once no old call can still arrive. That takes about a minute."},
	"restricted_mode":          {"All new work is paused, so nothing is merged.", "The operator opens the platform again. The operation then goes on by itself."},
	"evidence_pending":         {"The record of this change is not complete yet.", "The operator brings the recovery store and the cluster back. The operation then goes on by itself."},
	"image_unverified":         {"The proposal is approved, and the platform is still checking and copying the image.", "Nobody has to act at first, because a large image takes time. After 15 minutes, the operator looks whether the registry, the recovery store or the cluster is away. The operation then goes on by itself."},
	"policy_blocked":           {"The platform's rules do not allow this release, or its image has no valid signature and provenance.", "The developer requests a release that the rules allow."},
	"metrics_unavailable":      {"The autoscaler gets no load figures, so the number of Pods stays as it is.", "The operator brings metrics-server back."},
	"image_revoked":            {"The image was revoked, so no new Pod can start with it.", "The developer requests a release with another image."},
	"sync_denied":              {"The cluster's admission has refused the change.", "The operator finds out why."},
	"sync_failed":              {"Argo CD or the controller could not apply the change.", "The operator finds out why."},
	"quota_exceeded":           {"The tenant's quota has no room for the new Pods.", "The developer makes room, or the operator raises the quota. Then the Pods start by themselves, at the latest after about 17 minutes."},
	"unschedulable":            {"No worker has room for the new Pods.", "The operator adds capacity."},
	"image_pull_failed":        {"The image cannot be pulled.", "The developer checks the image, and the operator the registry."},
	"not_healthy":              {"The new Pods do not become ready.", "The developer looks for the cause in the image, the port, the variables and the health paths. While the request is open, a maintainer can stop waiting for it. Then a fix or a rollback is possible."},
	"observation_stale":        {"There is no current evidence of the app's state.", "The operator brings the observation back."},
	"cleanup_incomplete":       {"Some of the workload is still there.", "The operator finds out what keeps it."},
	"withdrawn":                {"The request was withdrawn.", "Nothing is left to do."},
	"rejected_by_reviewer":     {"A maintainer has asked for changes.", "The developer reads the review and sends a new request."},
	"review_expired":           {"Nobody approved the request in time.", "The developer sends the request again."},
	"base_changed":             {"The app has changed since the request was made.", "The developer sends a new request against the current release."},
	"closed_by_maintainer":     {"A maintainer has stopped waiting.", "The developer sends a fix, or rolls back if there is an earlier release."},
	"rollout_deadline":         {"The change was not complete in time.", "The developer sends a fix, or rolls back if there is an earlier release."},
	"replaced_by_admin_change": {"An administrator's change in Git has replaced this release.", "Nothing is left to do."},
	"outcome_lost":             {"A loss has taken the record of how this release ended. A later one was merged since then.", "Nothing is left to do."},
}
