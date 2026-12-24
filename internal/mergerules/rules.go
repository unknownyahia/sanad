// Package mergerules decides what may be merged. It has no state and talks to no server.
//
// contracts/tests/test_merge_rules.py is the reference. The tests here run the same cases.
package mergerules

import (
	"context"
	"fmt"
	"regexp"
	"slices"

	"sanad.internal/internal/git"
)

const bot = "platform-git-worker"

// Operation is what a proposal is built from: only values that the journal recorded.
type Operation struct {
	ID          string
	Type        string // create, update, rollback, decommission or archive
	App         string
	BaseRelease string // "" for a create
	Resource    map[string]any
	CreatedAt   int64 // seconds
}

// Path is the only file that an operation of this app may change.
func Path(app string) string { return "apps/" + app + ".yaml" }

// BaseCommit returns the commit a proposal starts from. It never depends on where main is
// now. history maps a release ID to its merge commit, and first is the repository's first
// commit, which holds only apps/README.md.
func BaseCommit(op Operation, history map[string]string, first string) (string, error) {
	if op.BaseRelease == "" {
		return first, nil
	}
	if commit := history[op.BaseRelease]; commit != "" {
		return commit, nil
	}
	return "", fmt.Errorf("no merge commit is recorded for the base release %s", op.BaseRelease)
}

// ProposalCommit builds the proposal from recorded inputs only, so every retry gives the
// same commit ID.
func ProposalCommit(ctx context.Context, r git.Repository, op Operation, history map[string]string, first string) (string, error) {
	parent, err := BaseCommit(op, history, first)
	if err != nil {
		return "", err
	}
	blob := ""
	if op.Type != "archive" {
		text, err := yamlText(op.Resource)
		if err != nil {
			return "", err
		}
		if blob, err = r.Write(ctx, text); err != nil {
			return "", err
		}
	}
	tree, err := r.TreeWith(ctx, parent, Path(op.App), blob)
	if err != nil {
		return "", err
	}
	message := fmt.Sprintf("%s %s: rel-%s\n\nOperation: %s\n", op.Type, op.App, op.ID, op.ID)
	return r.Commit(ctx, tree, []string{parent}, message, bot, op.CreatedAt)
}

var operationLine = regexp.MustCompile(`(?m)^Operation: ([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})$`)

// OperationOf returns the operation that a proposal's commit names, or "". The name only
// says where a proposal belongs. It is no proof, because anybody can write such a message.
func OperationOf(ctx context.Context, r git.Repository, commit string) (string, error) {
	message, err := r.Git(ctx, "log", "-1", "--format=%B", commit)
	if err != nil {
		return "", err
	}
	if found := operationLine.FindStringSubmatch(message); found != nil {
		return found[1], nil
	}
	return "", nil
}

// Review is one entry of the forge's list.
type Review struct {
	Account   int64 // the forge's number of the reviewer
	State     string
	Commit    string
	Dismissed bool
}

// Verdict is what the reviews of a proposal amount to.
type Verdict struct {
	Result string // "approved", "rejected", or the reason why it is neither
	Person string // the reviewer who approved or rejected
}

// ReviewResult judges the forge's reviews, oldest first, for one head.
//
// principalOf maps a forge account to a platform principal. Several accounts can map to
// one person, so a second account cannot approve its owner's request.
//
// Nothing is approved while the requester's own approval stands. The forge refuses a merge
// if the only approval is withdrawn after this look, but it cannot tell who made the
// request. It would take the requester's approval for the missing one.
func ReviewResult(reviews []Review, head, requester string, principalOf map[int64]string, maintainers map[string]bool) Verdict {
	latest, own := map[string]Review{}, map[int64]Review{}
	for _, review := range reviews {
		person, known := principalOf[review.Account]
		switch {
		case !known || review.State != "APPROVED" && review.State != "REQUEST_CHANGES": // comments change nothing
		case person == requester:
			own[review.Account] = review // the forge counts each account, not each person
		case maintainers[person]:
			latest[person] = review
		}
	}
	var people []string
	for person, review := range latest {
		if !review.Dismissed && review.Commit == head {
			people = append(people, person)
		}
	}
	slices.Sort(people) // the answer must not depend on the order of a map
	for _, person := range people {
		if latest[person].State == "REQUEST_CHANGES" {
			return Verdict{"rejected", person}
		}
	}
	for _, review := range own {
		if review.State == "APPROVED" && !review.Dismissed { // whatever head it was given for
			return Verdict{Result: "approval_not_independent"}
		}
	}
	if len(people) > 0 {
		return Verdict{"approved", people[0]}
	}
	return Verdict{Result: "awaiting_review"}
}

// ChangedOutside reports whether main no longer holds what the last recorded merge left
// there. Then nothing may be merged in this repository until the operator has put the
// content back. Before the first merge, lastMerge is the repository's first commit.
func ChangedOutside(ctx context.Context, r git.Repository, main, lastMerge string) (bool, error) {
	now, err := r.Tree(ctx, main)
	if err != nil {
		return false, err
	}
	want, err := r.Tree(ctx, lastMerge)
	return now != want, err
}

// CheckBeforeMerge returns "ok" and the tree that the merge has to produce, or the reason
// why the proposal must not be merged. Run it while holding the merge claim.
func CheckBeforeMerge(ctx context.Context, r git.Repository, op Operation, head, main string, history map[string]string, first string) (reason, tree string, err error) {
	want, err := ProposalCommit(ctx, r, op, history, first)
	if err != nil {
		return "", "", err
	}
	if head != want {
		return "proposal_changed", "", nil // covers content, path, parent, author and message at once
	}
	base, err := BaseCommit(op, history, first)
	if err != nil {
		return "", "", err
	}
	var blobs [3]string
	for i, commit := range []string{main, base, head} {
		if blobs[i], err = r.Blob(ctx, commit, Path(op.App)); err != nil {
			return "", "", err
		}
	}
	if blobs[0] != blobs[1] {
		return "base_changed", "", nil
	}
	tree, err = r.TreeWith(ctx, main, Path(op.App), blobs[2])
	return "ok", tree, err
}

// CheckAfterMerge reports whether the commit that the forge created is exactly the merge
// that was validated: main first, the reviewed head second, and the expected content.
func CheckAfterMerge(ctx context.Context, r git.Repository, merged, head, main, tree string) (bool, error) {
	parents, err := r.Git(ctx, "rev-parse", merged+"^@")
	if err != nil {
		return false, err
	}
	got, err := r.Tree(ctx, merged)
	return parents == main+"\n"+head && got == tree, err
}
