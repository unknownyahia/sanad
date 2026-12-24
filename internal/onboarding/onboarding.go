// Package onboarding gives a tenant everything it needs, in the forge, the journal, the
// recovery store and the cluster, and later brings changes of its description into force.
//
// Each step looks first and changes only what differs. So a run that was interrupted is
// simply repeated, and one with nothing to do changes nothing.
//
// The order is the point. Somebody who loses a role loses it in the journal first, because
// the merge service asks there. Only then does the forge follow, and approvals that still
// stand are dismissed last, so that none can be given in between. Somebody who gets a role
// gets it in the journal at the very end, when the forge is ready for it. The same holds for
// a new tenant: no work can be done for it before everything is there.
package onboarding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/yaml"

	"sanad.internal/contracts"
	"sanad.internal/internal/forge"
	"sanad.internal/internal/journal"
	"sanad.internal/internal/ledger"
)

// The platform's own accounts in the forge. The Git worker needs no more than to read: a
// proposal is a push to refs/for/main, and whoever pushed one may close it again.
var processes = map[string]string{"git-worker": "read", "merge-service": "write", "status-observer": "read", Reader: "read"}

// Reader is the forge account whose tokens Argo CD gets, one for each tenant.
const Reader = "argo-reader"

// Description is a tenant as the operator writes it down. People have the names that they
// sign in with.
type Description struct {
	Name        string   `json:"name"`
	Developers  []string `json:"developers"`
	Maintainers []string `json:"maintainers"`
	Auditors    []string `json:"auditors"`
	Quota       struct {
		Pods   int               `json:"pods"`
		CPU    resource.Quantity `json:"cpu"`
		Memory resource.Quantity `json:"memory"`
	} `json:"quota"`
	// ForgeAccounts names the accounts of a person whose name is another one in the forge, or
	// who has more than one. All of them count as the same person.
	ForgeAccounts map[string][]string `json:"forgeAccounts"`

	// Without a quota in the file, a tenant keeps the one that it has. An administrator can have
	// changed it since the file was written.
	namesQuota bool
}

var nameForm = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,38}[a-z0-9])?$`)

// Read reads a description, fills in the usual quota, and refuses one that makes no sense.
func Read(text []byte) (d Description, err error) {
	d.Quota.Pods, d.Quota.CPU, d.Quota.Memory = 30, resource.MustParse("4"), resource.MustParse("8Gi")
	if err := yaml.UnmarshalStrict(text, &d); err != nil {
		return d, err
	}
	var fields map[string]any
	if err := yaml.Unmarshal(text, &fields); err != nil {
		return d, err
	}
	d.namesQuota = fields["quota"] != nil
	if !nameForm.MatchString(d.Name) {
		return d, fmt.Errorf("%q cannot be the name of a tenant", d.Name)
	}
	for role, people := range d.roles() {
		for i, name := range people {
			if name == "" || strings.ContainsAny(name, "/ \t\n") || slices.Contains(people[:i], name) {
				return d, fmt.Errorf("%q cannot be a %s here, or is named twice", name, role)
			}
		}
	}
	if len(d.Developers) == 0 || len(d.Maintainers) == 0 {
		return d, errors.New("a tenant needs a developer who asks for changes and a maintainer who approves them")
	}
	if everybody := d.people(); len(everybody) < 2 {
		return d, errors.New("a tenant needs two people, because nobody can approve their own request")
	}
	for name := range d.ForgeAccounts {
		if !slices.Contains(d.people(), name) {
			return d, fmt.Errorf("forgeAccounts names %s, who has no role", name)
		}
	}
	if d.Quota.Pods < 1 || d.Quota.CPU.MilliValue() < 100 || d.Quota.Memory.Value() < 128<<20 || d.Quota.Memory.Value()%(1<<20) != 0 {
		return d, errors.New("the quota needs at least 1 Pod, 100m of CPU and 128Mi of memory, in whole Mi")
	}
	return d, nil
}

func (d Description) roles() map[string][]string {
	return map[string][]string{"developer": d.Developers, "maintainer": d.Maintainers, "auditor": d.Auditors}
}

func (d Description) people() []string {
	all := slices.Concat(d.Developers, d.Maintainers, d.Auditors)
	slices.Sort(all)
	return slices.Compact(all)
}

func (d Description) accounts(person string) []string {
	if names := d.ForgeAccounts[person]; len(names) > 0 {
		return names
	}
	return []string{person}
}

// Setup is the way to every store, with the operator's rights.
type Setup struct {
	Forge     *forge.Client                        // as a site administrator, with a token
	Admin     *forge.Client                        // the same with a password, because the forge wants one for a new token
	InCluster string                               // the forge's address for Argo CD
	Password  func(account string) (string, error) // the first password of a new account in the forge
	Journal   *journal.Journal
	Mirrors   string // where the recovery store keeps the copies of the tenants' repositories
	Cluster   Cluster
	Issuer    string                                                 // who signs people in
	Subject   func(ctx context.Context, name string) (string, error) // the ID that the issuer gives a person
	Say       func(format string, args ...any)                       // gets every change
}

// Apply brings a description into force.
func (s Setup) Apply(ctx context.Context, d Description) error {
	unlock, err := s.Journal.Lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	// Everything that can be wrong with people is found before anything is changed.
	who := map[string]string{}
	for _, name := range d.people() {
		if who[name], err = s.Subject(ctx, name); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	t, status, created, err := s.Journal.StartTenant(ctx, d.Name, journal.NewRepository(d.Name))
	if err != nil {
		return err
	}
	if created {
		s.Say("journal: created the tenant %s", d.Name)
	}
	if err = s.apply(ctx, d, t, who); err != nil && status != "Active" {
		_ = s.Journal.FailTenant(context.WithoutCancel(ctx), t.ID, err.Error())
	}
	return err
}

func (s Setup) apply(ctx context.Context, d Description, t journal.Tenant, who map[string]string) error {
	accounts := map[string]bool{} // of everybody who has a role
	for name, subject := range who {
		person, err := s.Journal.Principal(ctx, s.Issuer, subject, name)
		if err != nil {
			return err
		}
		who[name] = person
		for _, account := range d.accounts(name) {
			accounts[account] = true
			number, err := s.account(ctx, account)
			if err != nil {
				return err
			}
			if changed, err := s.Journal.LinkAccount(ctx, number, account, person); err != nil {
				return fmt.Errorf("the forge account %s: %w", account, err)
			} else if changed {
				s.Say("journal: the forge account %s belongs to %s", account, name)
			}
		}
	}

	now, err := s.Journal.Roles(ctx, t.ID)
	if err != nil {
		return err
	}
	wanted := map[journal.Role]string{}
	for role, people := range d.roles() {
		for _, name := range people {
			wanted[journal.Role{Person: who[name], Role: role}] = name
		}
	}
	for role := range now {
		if wanted[role] == "" {
			if err := s.Journal.RemoveRole(ctx, t.ID, role); err != nil {
				return err
			}
			s.Say("journal: one %s less", role.Role)
		}
	}

	mirror := s.Mirrors + "/" + d.Name + ".git"
	if err := ledger.CreateStore(ctx, mirror); err != nil {
		return fmt.Errorf("the recovery store: %w", err)
	}
	if t.FirstCommit, err = Repository(ctx, s.Forge, t.Repository, mirror, s.Say); err != nil {
		return fmt.Errorf("the repository: %w", err)
	}
	if err := s.protect(ctx, d, t, accounts); err != nil {
		return fmt.Errorf("the forge: %w", err)
	}
	if d.namesQuota {
		t.Pods, t.Millicores, t.Mebibytes = d.Quota.Pods, int(d.Quota.CPU.MilliValue()), int(d.Quota.Memory.Value()>>20)
		if changed, err := s.Journal.ChangeQuota(ctx, t); err != nil {
			return err
		} else if changed {
			s.Say("journal: the quota is %d Pods, %dm of CPU and %d Mi of memory", t.Pods, t.Millicores, t.Mebibytes)
		}
	}
	if err := s.cluster(ctx, t); err != nil {
		return fmt.Errorf("the cluster: %w", err)
	}

	for role, name := range wanted {
		if !now[role] {
			if err := s.Journal.AddRole(ctx, t.ID, role); err != nil {
				return err
			}
			s.Say("journal: %s is a %s", name, role.Role)
		}
	}
	changed, err := s.Journal.FinishTenant(ctx, t)
	if changed {
		s.Say("journal: the tenant is active, with %d Pods, %dm of CPU and %d Mi of memory", t.Pods, t.Millicores, t.Mebibytes)
	}
	return err
}

// account returns the number of an account in the forge, which is created if it is missing.
func (s Setup) account(ctx context.Context, name string) (int64, error) {
	number, err := s.Forge.Account(ctx, name)
	if !forge.IsMissing(err) {
		return number, err
	}
	password, err := s.Password(name)
	if err != nil {
		return 0, err
	}
	if err := s.Forge.CreateAccount(ctx, name, password); err != nil {
		return 0, err
	}
	s.Say("forge: created the account %s", name)
	return s.Forge.Account(ctx, name)
}

// Repository creates a tenant's repository, and returns its first commit. That commit holds only
// apps/README.md, so that the folder never disappears, and every create starts from it.
//
// If the tenant has a mirror with a history, the forge has lost the repository, and it gets that
// history back.
func Repository(ctx context.Context, f *forge.Client, repo, mirror string, say func(string, ...any)) (string, error) {
	if removed, err := f.SetOwner(ctx, repo); err != nil {
		return "", err
	} else if len(removed) > 0 {
		say("forge: %s no longer owns %s", strings.Join(removed, ", "), repo)
	}
	if changed, err := f.SetRepository(ctx, repo); err != nil {
		return "", err
	} else if changed {
		say("forge: the repository %s has its settings", repo)
	}
	work, err := os.MkdirTemp("", "sanad-onboarding-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(work)
	local, err := f.Clone(ctx, filepath.Join(work, "apps.git"), repo)
	if err != nil {
		return "", err
	}
	first, err := local.First(ctx)
	if err != nil {
		return "", err
	}
	if first == "" {
		main, err := ledger.Mirrored(ctx, local.Repository, mirror)
		if err != nil {
			return "", err
		}
		if main != "" {
			if err := local.Push(ctx, main); err != nil {
				return "", err
			}
			if first, err = local.First(ctx); err != nil {
				return "", err
			}
			say("forge: main of %s has its history from the mirror again, up to %s", repo, main)
		}
	}
	if first == "" {
		readme, err := local.Write(ctx, "One file per app.\n")
		if err != nil {
			return "", err
		}
		empty, err := local.Git(ctx, "hash-object", "-w", "-t", "tree", os.DevNull)
		if err != nil {
			return "", err
		}
		tree, err := local.TreeWith(ctx, empty, "apps/README.md", readme)
		if err != nil {
			return "", err
		}
		if first, err = local.Commit(ctx, tree, nil, "Start\n", "platform-operator", time.Now().Unix()); err != nil {
			return "", err
		}
		if err := local.Push(ctx, first); err != nil {
			return "", err
		}
		say("forge: main of %s has its first commit", repo)
	}
	if holds, err := local.Git(ctx, "ls-tree", "-r", "--name-only", first); err != nil || holds != "apps/README.md" {
		return "", errors.Join(err, fmt.Errorf("main of %s did not begin with apps/README.md alone", repo))
	}
	return first, f.HasBegun(ctx, repo)
}

// protect makes sure that the processes have their accounts, and then protects the repository.
func (s Setup) protect(ctx context.Context, d Description, t journal.Tenant, accounts map[string]bool) error {
	for account := range processes {
		if _, err := s.account(ctx, account); err != nil {
			return err
		}
	}
	var names []string
	for _, person := range d.Maintainers {
		names = append(names, d.accounts(person)...)
	}
	return Protect(ctx, s.Forge, t.Repository, accounts, names, s.Say)
}

// Rule is the protection of main, with these accounts as the ones whose approval counts.
func Rule(maintainers []string) (rule map[string]any, err error) {
	names := slices.Clone(maintainers)
	slices.Sort(names)
	list, err := json.Marshal(names)
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal([]byte(strings.ReplaceAll(string(contracts.ForgeRule), `["MAINTAINERS"]`, string(list))), &rule)
	return rule, err
}

// Protect gives everybody the right that they need in a repository, and no more, and brings the
// rule on main into force. people are the accounts of everybody who has a role in the tenant.
func Protect(ctx context.Context, f *forge.Client, repo string, people map[string]bool, maintainers []string, say func(string, ...any)) error {
	wanted := maps.Clone(processes)
	for account := range people {
		wanted[account] = "read" // enough to look at a proposal and to approve it
	}
	now, err := f.Members(ctx, repo)
	if err != nil {
		return err
	}
	for account, right := range wanted {
		if now[account] != right {
			if err := f.SetMember(ctx, repo, account, right); err != nil {
				return err
			}
			say("forge: %s may %s in %s", account, right, repo)
		}
	}
	// The rule comes before the rights are taken away. The forge refuses it if it names
	// somebody who cannot read the repository.
	rule, err := Rule(maintainers)
	if err != nil {
		return err
	}
	if changed, err := f.SetRule(ctx, repo, rule); err != nil {
		return err
	} else if changed {
		say("forge: the rule on main counts the approvals of %s", strings.Join(slices.Sorted(slices.Values(maintainers)), ", "))
	}
	for account := range now {
		if wanted[account] == "" {
			if err := f.SetMember(ctx, repo, account, ""); err != nil {
				return err
			}
			say("forge: %s has no right in %s any more", account, repo)
		}
	}
	return dismiss(ctx, f, repo, maintainers, say)
}

// dismiss takes the effect from every approval by somebody who is no maintainer. The forge
// decides whether an approval counts when it is given, and a later change of the rule does
// not touch it.
func dismiss(ctx context.Context, f *forge.Client, repo string, maintainers []string, say func(string, ...any)) error {
	may := map[int64]bool{}
	for _, name := range maintainers {
		number, err := f.Account(ctx, name)
		if err != nil {
			return err
		}
		may[number] = true
	}
	proposals, err := f.OpenProposals(ctx, repo)
	if err != nil {
		return err
	}
	for _, p := range proposals {
		reviews, err := f.Reviews(ctx, repo, p.Number)
		if err != nil {
			return err
		}
		for _, r := range reviews {
			if r.State == "APPROVED" && r.Official && !r.Dismissed && !may[r.User.ID] {
				if err := f.Dismiss(ctx, repo, p.Number, r.ID, r.User.Name+" is no maintainer of this tenant any more."); err != nil {
					return err
				}
				say("forge: the approval of %s for proposal %d no longer counts", r.User.Name, p.Number)
			}
		}
	}
	return nil
}

// Administrators makes exactly these people administrators of the platform. They have the names that
// they sign in with.
func (s Setup) Administrators(ctx context.Context, names []string) error {
	unlock, err := s.Journal.Lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	people := []string{}
	for _, name := range names {
		subject, err := s.Subject(ctx, name)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		person, err := s.Journal.Principal(ctx, s.Issuer, subject, name)
		if err != nil {
			return err
		}
		people = append(people, person)
	}
	added, removed, err := s.Journal.SetAdministrators(ctx, people)
	if added+removed > 0 {
		s.Say("journal: %d administrators more and %d less. They are now: %s", added, removed, strings.Join(names, ", "))
	}
	return err
}
