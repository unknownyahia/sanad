// Package emergency is the way past the merge service, for a day on which it does not work
// (docs/internals.md, Emergency change). It lets one person push to main of one tenant for a while. Later it
// puts the content of the last merge back, so that the merge service can go on from there.
//
// It uses the operator's own rights, so no process of the platform can do any of this.
package emergency

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"sanad.internal/internal/forge"
	"sanad.internal/internal/journal"
	"sanad.internal/internal/mergerules"
	"sanad.internal/internal/onboarding"
)

// Desk is what the operator needs for it.
type Desk struct {
	Forge   *forge.Client // as a site administrator
	Account string        // the name of that administrator
	Journal *journal.Journal
	Say     func(format string, args ...any) // gets every change of a right
}

// Give lets the owner of an account push to main of a tenant, and returns its repository. The
// journal knows it first, and from then on nobody can open the platform before End. Nobody but the
// merge service can merge a proposal at any time.
func (d Desk) Give(ctx context.Context, tenant, account, reason string, lasts time.Duration) (repository string, until time.Time, err error) {
	t, err := d.tenant(ctx, tenant)
	if err != nil {
		return "", until, err
	}
	number, err := d.Forge.Account(ctx, account)
	if err != nil {
		return "", until, fmt.Errorf("the forge account %s: %w", account, err)
	}
	person, err := d.Journal.Owner(ctx, number)
	if errors.Is(err, journal.ErrNotFound) {
		return "", until, fmt.Errorf("nobody knows whose account %s is, so nobody could say later who made the change", account)
	} else if err != nil {
		return "", until, err
	}
	until = time.Now().Add(lasts)
	result, err := d.Journal.GiveEmergencyAccess(ctx, t.ID, person, reason, lasts)
	switch {
	case err != nil:
		return "", until, err
	case result == "not_restricted":
		return "", until, errors.New("the platform takes new work. Pause it first, with sanad admin restrict")
	case result == "given_before":
		return "", until, fmt.Errorf("somebody has emergency access to %s already. End it first, with make emergency-end", tenant)
	}
	if err = d.Forge.SetMember(ctx, t.Repository, account, "write"); err == nil {
		err = d.letPush(ctx, t, account)
	}
	if err != nil {
		_, undone := d.End(context.WithoutCancel(ctx), tenant)
		err = errors.Join(err, undone)
	}
	return t.Repository, until, err
}

// letPush brings the whole rule on main into force, with one account that may push past it.
func (d Desk) letPush(ctx context.Context, t journal.Onboarding, account string) error {
	_, maintainers, err := d.accounts(ctx, t)
	if err != nil {
		return err
	}
	rule, err := onboarding.Rule(maintainers)
	if err != nil {
		return err
	}
	rule["enable_push"], rule["enable_push_whitelist"], rule["push_whitelist_usernames"] = true, true, []string{account}
	_, err = d.Forge.SetRule(ctx, t.Repository, rule)
	return err
}

// End takes the right back, and returns false if there was none. It gives the repository the
// protection that every tenant gets at its onboarding, so it also repairs what somebody else has
// changed about it. The journal hears of it last. If something fails before that, the platform
// stays closed, and End can be repeated.
func (d Desk) End(ctx context.Context, tenant string) (ended bool, err error) {
	t, err := d.tenant(ctx, tenant)
	if err != nil {
		return false, err
	}
	people, maintainers, err := d.accounts(ctx, t)
	if err != nil {
		return false, err
	}
	if err := onboarding.Protect(ctx, d.Forge, t.Repository, people, maintainers, d.Say); err != nil {
		return false, err
	}
	return d.Journal.EndEmergencyAccess(ctx, t.ID)
}

// accounts returns the forge accounts of everybody with a role in the tenant, and of its maintainers.
func (d Desk) accounts(ctx context.Context, t journal.Onboarding) (people map[string]bool, maintainers []string, err error) {
	roles, err := d.Journal.Roles(ctx, t.ID)
	people = map[string]bool{}
	for role := range roles {
		numbers, err := d.Journal.Accounts(ctx, []string{role.Person})
		if err != nil {
			return nil, nil, err
		}
		for _, number := range numbers {
			name, err := d.Forge.AccountName(ctx, number)
			if err != nil {
				return nil, nil, err
			}
			if name == "" {
				continue // an account that is gone needs no right
			}
			people[name] = true
			if role.Role == "maintainer" {
				maintainers = append(maintainers, name)
			}
		}
	}
	if err == nil && len(maintainers) == 0 {
		err = fmt.Errorf("nobody of %s could approve anything after this, so its accounts have to be looked at first", t.Name)
	}
	return people, maintainers, err
}

// EndExpired takes back what is still there although its time is over, for example because the
// computer stopped before the command could do it. It returns the names of those tenants.
func (d Desk) EndExpired(ctx context.Context) (tenants []string, err error) {
	open, err := d.Journal.ExpiredAccess(ctx)
	for _, tenant := range open {
		if _, err := d.End(ctx, tenant); err != nil {
			return tenants, fmt.Errorf("%s: %w", tenant, err)
		}
		tenants = append(tenants, tenant)
	}
	return tenants, err
}

// PutBack gives main the content of the last merge again, in a new commit, and ends an emergency
// access. The history stays, so everybody can see later what was changed in the meantime. It
// returns "" if main held that content already.
func (d Desk) PutBack(ctx context.Context, tenant string) (commit string, err error) {
	t, err := d.tenant(ctx, tenant)
	if err != nil {
		return "", err
	}
	// Otherwise a merge could reach main between the look and the push. In the mode recovery, the
	// journal may not know the last merge yet.
	if settings, err := d.Journal.Settings(ctx); err != nil {
		return "", err
	} else if settings.WriteMode != "restricted" {
		return "", fmt.Errorf("the platform is in the mode %s. Pause it first, with sanad admin restrict", settings.WriteMode)
	}
	unsettled, err := d.Journal.InState(ctx, t.ID, "Merging", "ReconciliationRequired")
	if err != nil {
		return "", err
	}
	for _, op := range unsettled {
		if op.Reason != "outside_change" { // the answer was lost, and the merge may be a good one
			return "", fmt.Errorf("the merge service is still finding out what has become of the merge of %s (operation %s). Wait for that, and then repeat this", op.App, op.ID)
		}
	}
	last, err := d.Journal.LastMerge(ctx, t.ID)
	if err != nil {
		return "", err
	}
	if last == "" {
		last = t.FirstCommit
	}
	folder, err := os.MkdirTemp("", "sanad-put-back-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(folder)
	clone, err := d.Forge.Clone(ctx, filepath.Join(folder, "apps.git"), t.Repository)
	if err != nil {
		return "", err
	}
	main, err := clone.Fetch(ctx)
	if err != nil {
		return "", err
	}
	if !clone.Has(ctx, last) {
		return "", fmt.Errorf("main no longer has the last merge %s in its history. The copy on the recovery store has it, see docs/runbooks/emergency-change.md", last)
	}
	if outside, err := mergerules.ChangedOutside(ctx, clone.Repository, main, last); err != nil {
		return "", err
	} else if outside {
		tree, err := clone.Tree(ctx, last)
		if err != nil {
			return "", err
		}
		if commit, err = clone.Commit(ctx, tree, []string{main}, "Put back the content of the last merge "+last+"\n", d.Account, time.Now().Unix()); err != nil {
			return "", err
		}
		if err := d.push(ctx, t, clone, commit); err != nil {
			_, undone := d.End(context.WithoutCancel(ctx), tenant)
			return "", errors.Join(err, undone)
		}
		main = commit
	}
	if _, err := d.End(ctx, tenant); err != nil {
		return commit, err
	}
	// A merge that nobody had validated is undone now. Its request waits for a review again, and
	// because its proposal is closed, the requester has to send it again.
	for _, op := range unsettled {
		if op.State == "Merging" {
			if _, err := d.Journal.Move(ctx, op.ID, "Merging", "ReconciliationRequired", "outside_change", nil); err != nil {
				return commit, err
			}
		}
		if _, err := d.Journal.Move(ctx, op.ID, "ReconciliationRequired", "AwaitingApproval", "", journal.Evidence{"main_commit": main}); err != nil {
			return commit, err
		}
	}
	return commit, nil
}

// Forward gives main of a tenant a later commit of its own history, for example after the forge came
// back from an old copy. Then it gives the repository its whole protection again.
func (d Desk) Forward(ctx context.Context, tenant string, clone *forge.Clone, commit string) error {
	t, err := d.tenant(ctx, tenant)
	if err != nil {
		return err
	}
	pushed := d.push(ctx, t, clone, commit)
	_, err = d.End(context.WithoutCancel(ctx), tenant)
	return errors.Join(pushed, err)
}

// push needs the same right for a moment, because the rule on main also holds for administrators.
// The caller takes it back with End.
func (d Desk) push(ctx context.Context, t journal.Onboarding, clone *forge.Clone, commit string) error {
	if err := d.letPush(ctx, t, d.Account); err != nil {
		return err
	}
	return clone.Push(ctx, commit)
}

func (d Desk) tenant(ctx context.Context, name string) (journal.Onboarding, error) {
	t, err := d.Journal.Onboarding(ctx, name)
	if errors.Is(err, journal.ErrNotFound) {
		return t, fmt.Errorf("there is no tenant %s", name)
	}
	if err == nil && t.Status != "Active" {
		err = fmt.Errorf("the tenant %s is not set up yet", name)
	}
	return t, err
}
