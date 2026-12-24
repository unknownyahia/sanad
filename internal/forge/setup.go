package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"time"
)

// This file is what the operator needs to give a tenant its repository. The platform's own
// processes use none of it, and their accounts could not either.

// IsMissing reports whether the forge says that there is no such thing.
func IsMissing(err error) bool {
	var answer *StatusError
	return errors.As(err, &answer) && answer.Status == 404
}

// Account returns the number of an account. The forge keeps it when the name changes.
func (c *Client) Account(ctx context.Context, name string) (number int64, err error) {
	var found struct {
		ID int64 `json:"id"`
	}
	err = c.call(ctx, "GET", "/users/"+url.PathEscape(name), nil, &found)
	return found.ID, err
}

// AccountName is the opposite of Account. It returns "" if there is no such account any more.
func (c *Client) AccountName(ctx context.Context, number int64) (string, error) {
	var found struct {
		Data []struct {
			ID   int64  `json:"id"`
			Name string `json:"login"`
		} `json:"data"`
	}
	err := c.call(ctx, "GET", fmt.Sprintf("/users/search?uid=%d", number), nil, &found)
	if err == nil && len(found.Data) == 1 && found.Data[0].ID == number {
		return found.Data[0].Name, nil
	}
	return "", err
}

// CreateAccount makes an account that signs in with a password.
func (c *Client) CreateAccount(ctx context.Context, name, password string) error {
	return c.call(ctx, "POST", "/admin/users", map[string]any{
		"username": name, "email": name + "@platform.invalid", "password": password, "must_change_password": false}, nil)
}

// CreateToken makes a token for an account. With a repository, the token can do nothing
// anywhere else. The forge wants the password of the account or of an administrator for this.
func (c *Client) CreateToken(ctx context.Context, account, name, repo string, scopes ...string) (string, error) {
	wanted := map[string]any{"name": fmt.Sprintf("%s %d", name, time.Now().UnixNano()), "scopes": scopes}
	if repo != "" {
		owner, short := split(repo)
		wanted["repositories"] = []map[string]string{{"owner": owner, "name": short}}
	}
	var made struct {
		Token        string `json:"sha1"`
		Repositories []any  `json:"repositories"`
	}
	err := c.call(ctx, "POST", "/users/"+url.PathEscape(account)+"/tokens", wanted, &made)
	if err == nil && (repo != "") != (len(made.Repositories) == 1) {
		return "", errors.New("the forge made a token with other limits")
	}
	return made.Token, err
}

// settings of a tenant's repository. It holds specs and nothing else, and only a merge commit
// keeps the head that was reviewed.
var settings = map[string]any{
	"private": true, "default_branch": "main", "has_issues": false, "has_wiki": false, "has_projects": false, "has_packages": false, "has_releases": false,
	"allow_merge_commits": true, "allow_rebase": false, "allow_rebase_explicit": false, "allow_squash_merge": false,
	"allow_fast_forward_only_merge": false, "default_merge_style": "merge",
}

// The forge takes these two, and does not show them again.
var hidden = map[string]any{"allow_manual_merge": false, "autodetect_manual_merge": false}

// SetOwner creates the organization that a repository belongs to, for this client alone.
// Whoever belongs to it has every right in the repository, also to change its rule. So
// everybody else is taken out of one that is there already, and their names are returned.
// One that belongs only to others is refused.
func (c *Client) SetOwner(ctx context.Context, repo string) (removed []string, err error) {
	type account struct {
		Name string `json:"login"`
	}
	owner, _ := split(repo)
	if err := c.call(ctx, "GET", "/orgs/"+owner, nil, nil); IsMissing(err) {
		return nil, c.call(ctx, "POST", "/orgs", map[string]any{"username": owner, "visibility": "private"}, nil)
	} else if err != nil {
		return nil, err
	}
	var self account
	if err := c.call(ctx, "GET", "/user", nil, &self); err != nil {
		return nil, err
	}
	members, err := pages[account](ctx, c, "/orgs/"+owner+"/members?")
	if err != nil {
		return nil, err
	}
	if !slices.Contains(members, self) {
		return nil, fmt.Errorf("the organization %s belongs to somebody else", owner)
	}
	for _, one := range members {
		if one == self {
			continue
		}
		if err := c.call(ctx, "DELETE", "/orgs/"+owner+"/members/"+url.PathEscape(one.Name), nil, nil); err != nil {
			return removed, err
		}
		removed = append(removed, one.Name)
	}
	return removed, nil
}

// SetRepository creates a private repository in its organization, and gives it the settings
// that every tenant's repository has. It says whether it has changed anything.
func (c *Client) SetRepository(ctx context.Context, repo string) (changed bool, err error) {
	owner, name := split(repo)
	var now map[string]any
	if err := c.call(ctx, "GET", "/repos/"+repo, nil, &now); IsMissing(err) {
		err, changed = c.call(ctx, "POST", "/orgs/"+owner+"/repos", map[string]any{"name": name, "private": true, "default_branch": "main"}, &now), true
		if err != nil {
			return false, err
		}
	} else if err != nil {
		return false, err
	}
	if !changed && contains(now, settings) {
		return false, nil
	}
	wanted := maps.Clone(settings)
	maps.Copy(wanted, hidden)
	return true, c.call(ctx, "PATCH", "/repos/"+repo, wanted, nil)
}

// Members returns who can use a repository, and with which right: read, write or admin.
// Those who belong to its organization are not among them, see SetOwner.
func (c *Client) Members(ctx context.Context, repo string) (map[string]string, error) {
	found, err := pages[struct {
		Name string `json:"login"`
	}](ctx, c, "/repos/"+repo+"/collaborators?")
	members := map[string]string{}
	for _, one := range found {
		var right struct {
			Permission string `json:"permission"`
		}
		if err := c.call(ctx, "GET", "/repos/"+repo+"/collaborators/"+url.PathEscape(one.Name)+"/permission", nil, &right); err != nil {
			return nil, err
		}
		members[one.Name] = right.Permission
	}
	return members, err
}

// SetMember gives an account a right in a repository, or takes every right away if it is "".
func (c *Client) SetMember(ctx context.Context, repo, account, right string) error {
	path := "/repos/" + repo + "/collaborators/" + url.PathEscape(account)
	if right == "" {
		return c.call(ctx, "DELETE", path, nil, nil)
	}
	return c.call(ctx, "PUT", path, map[string]string{"permission": right}, nil)
}

// SetRule brings the protection of main into the wanted form, and says whether it had to.
// The forge leaves out names that it does not know and accounts that cannot use the
// repository. So the answer is compared with what was wanted.
func (c *Client) SetRule(ctx context.Context, repo string, rule map[string]any) (changed bool, err error) {
	var all []map[string]any
	if err := c.call(ctx, "GET", "/repos/"+repo+"/branch_protections", nil, &all); err != nil {
		return false, err
	}
	at := slices.IndexFunc(all, func(r map[string]any) bool { return r["rule_name"] == rule["rule_name"] })
	if at >= 0 && len(all) == 1 && contains(all[at], rule) {
		return false, nil
	}
	var now map[string]any
	if at >= 0 {
		err = c.call(ctx, "PATCH", "/repos/"+repo+"/branch_protections/"+url.PathEscape(rule["rule_name"].(string)), rule, &now)
	} else {
		err = c.call(ctx, "POST", "/repos/"+repo+"/branch_protections", rule, &now)
	}
	if err != nil {
		return false, err
	}
	if !contains(now, rule) {
		return false, errors.New("the forge made another rule for main than the wanted one")
	}
	// Another rule could match main first, and then this one would not count.
	for i, other := range all {
		if i != at {
			if err := c.call(ctx, "DELETE", "/repos/"+repo+"/branch_protections/"+url.PathEscape(fmt.Sprint(other["rule_name"])), nil, nil); err != nil {
				return false, err
			}
		}
	}
	return true, nil
}

// Dismiss takes the effect from a review. The forge then no longer counts it.
func (c *Client) Dismiss(ctx context.Context, repo string, number, review int64, why string) error {
	return c.call(ctx, "POST", fmt.Sprintf("/repos/%s/pulls/%d/reviews/%d/dismissals", repo, number, review), map[string]any{"message": why, "priors": false}, nil)
}

// First returns the first commit of main, or "" if the repository is empty.
func (c *Clone) First(ctx context.Context) (string, error) {
	if found, err := c.remote(ctx, "ls-remote", c.address, "refs/heads/main"); err != nil || found == "" {
		return "", err
	}
	if _, err := c.Fetch(ctx); err != nil {
		return "", err
	}
	return c.Git(ctx, "rev-list", "--max-parents=0", "refs/heads/main")
}

// Push brings a commit to main without a proposal. The rule on main refuses that, except in an
// empty repository, which gets its first commit this way.
func (c *Clone) Push(ctx context.Context, commit string) error {
	_, err := c.remote(ctx, "push", "-q", c.address, commit+":refs/heads/main")
	return err
}

// HasBegun waits until the forge has noticed the first push. Until then it knows no proposals
// in the repository, not even that there are none.
func (c *Client) HasBegun(ctx context.Context, repo string) error {
	for range 300 {
		var now struct {
			Empty bool `json:"empty"`
		}
		if err := c.call(ctx, "GET", "/repos/"+repo, nil, &now); err != nil || !now.Empty {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return errors.New("the forge does not notice the first commit of " + repo)
}

// CanRead reports whether a token can read a repository.
func (c *Client) CanRead(ctx context.Context, repo string) (bool, error) {
	return c.answers(ctx, "/repos/"+repo)
}

// Works reports whether the forge accepts a token at all.
func (c *Client) Works(ctx context.Context) (bool, error) {
	return c.answers(ctx, "/repos/search?limit=1")
}

func (c *Client) answers(ctx context.Context, path string) (bool, error) {
	err := c.call(ctx, "GET", path, nil, nil)
	var answer *StatusError
	if errors.As(err, &answer) && answer.Status < 500 {
		return false, nil
	}
	return err == nil, err
}

func split(repo string) (owner, name string) {
	owner = repo[:slices.Index([]byte(repo), '/')]
	return owner, repo[len(owner)+1:]
}

// contains reports whether an answer has every wanted value. The order of names in a list
// does not count, because the forge sorts them its own way.
func contains(answer, wanted map[string]any) bool {
	for key, value := range wanted {
		if normal(answer[key]) != normal(value) {
			return false
		}
	}
	return true
}

func normal(value any) string {
	text, _ := json.Marshal(value)
	var names []string
	if json.Unmarshal(text, &names) == nil && names != nil {
		slices.Sort(names)
		text, _ = json.Marshal(names)
	}
	return string(text)
}
