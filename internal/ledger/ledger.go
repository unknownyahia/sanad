// Package ledger reads and appends to the recovery ledger. That is a Git repository on
// storage that survives the lab host. Its main branch only moves forward, so a push is a
// compare-and-set, and an old copy cannot overwrite a newer one.
//
// contracts/tests/test_ledger.py is the reference, and it shows what the files look like.
package ledger

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"sanad.internal/internal/git"
	"sanad.internal/internal/remote"
)

// ErrRefused means that the ledger must not change that way, or must not be used. A retry
// cannot help. Somebody has to look, and after a loss that is the recovery approver.
var ErrRefused = errors.New("the ledger refuses this")

// ErrBehind is the refusal of a ledger that lacks something the platform has already relied
// on. Somebody has put an old copy in its place, and that could bring back a revoked image or
// a retired app.
var ErrBehind = refuse("it is behind the last position that this platform relied on")

// ErrExists is the refusal to create a ledger where there is one.
var ErrExists = refuse("it exists already")

func refuse(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrRefused, fmt.Sprintf(format, args...))
}

type record = map[string]any

// Ledger is one process's way to the ledger. Many goroutines can use it.
type Ledger struct {
	repo   git.Repository // a local copy, which can always be rebuilt
	remote string
	writer string     // who writes the records, as the history names them
	turn   sync.Mutex // the loops of all tenants share the copy
	seen   string     // the last position that this process has relied on
}

// settings are the variables for every Git command. A process that has a key of its own sets the
// SSH command, and everybody else signs in like the user who runs it.
func settings() []string {
	out := []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=gc.auto", "GIT_CONFIG_VALUE_0=0"}
	if os.Getenv("GIT_SSH_COMMAND") == "" {
		out = append(out, "GIT_SSH_COMMAND="+remote.Login("").Git())
	}
	return out
}

// CreateStore makes an empty repository on the recovery store, or keeps the one that is there and
// only sets its rules again. From then on nobody can rewrite or delete its history with a push.
// On a hosted forge, protect the branch and refuse force pushes instead.
//
// Only main can be pushed. With a replacement beside it (refs/replace), Git takes a forged commit
// for a successor of main. And a disk that ignores upper and lower case, like the one of a Mac,
// takes refs/heads/MAIN for main.
func CreateStore(ctx context.Context, address string) error {
	folder, err := remote.Parse(address)
	if err != nil {
		return refuse("%s", err)
	}
	_, err = folder.Run(ctx, nil, `
umask 077
git init -q --bare -b main "$folder" &&
git -C "$folder" config receive.denyNonFastForwards true &&
git -C "$folder" config receive.denyDeletes true &&
git -C "$folder" config --replace-all receive.hideRefs refs &&
git -C "$folder" config --add receive.hideRefs "!refs/heads/main"`)
	if err != nil {
		return fmt.Errorf("cannot create %s: %w", address, err)
	}
	return nil
}

// Create makes an empty ledger, as the operator does once for each environment.
func Create(ctx context.Context, remote, environment string) error {
	if err := CreateStore(ctx, remote); err != nil {
		return err
	}
	work, err := os.MkdirTemp("", "sanad-ledger-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	repo, err := git.Init(ctx, work+"/new.git", settings()...)
	if err != nil {
		return err
	}
	// The script changes nothing in a ledger that is there. Only one without a first commit
	// goes on from here, for example after a crash.
	if found, err := repo.Git(ctx, "ls-remote", remote, "refs/heads/main"); err != nil {
		return err
	} else if found != "" {
		return ErrExists
	}
	head, err := repo.Git(ctx, "hash-object", "-w", "-t", "tree", os.DevNull) // the empty tree
	if err != nil {
		return err
	}
	var parents []string
	for _, first := range []struct {
		name, message string
		record        record
	}{
		{"environment.json", "Create the ledger", record{"environment": environment}},
		{"epoch.json", "First epoch", record{"epoch": newEpoch(1)}},
	} {
		if head, err = commit(ctx, repo, head, parents, first.name, first.record, first.message, "operator"); err != nil {
			return err
		}
		parents = []string{head}
	}
	_, err = repo.Git(ctx, "push", "-q", "--force-with-lease=refs/heads/main:", remote, head+":refs/heads/main")
	return err
}

// commit adds one record to a tree and returns the new commit.
func commit(ctx context.Context, repo git.Repository, tree string, parents []string, name string, r record, message, who string) (string, error) {
	text, err := encode(r)
	if err != nil {
		return "", err
	}
	blob, err := repo.Write(ctx, text)
	if err != nil {
		return "", err
	}
	if tree, err = repo.TreeWith(ctx, tree, name, blob); err != nil {
		return "", err
	}
	return repo.Commit(ctx, tree, parents, message+"\n", who, time.Now().Unix())
}

// encode writes a record as the reference does: json.dumps(record, indent=1, sort_keys=True).
func encode(r record) (string, error) {
	var text strings.Builder
	encoder := json.NewEncoder(&text)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", " ")
	err := encoder.Encode(r)
	return text.String(), err
}

// Open makes a local copy if there is none. It refuses the ledger of another environment.
func Open(ctx context.Context, path, remote, environment string) (*Ledger, error) {
	repo, err := git.Init(ctx, path, settings()...)
	if err != nil {
		return nil, err
	}
	l := &Ledger{repo: repo, remote: remote, writer: "merge-service"}
	found, err := l.look(ctx, "environment.json")
	if err != nil {
		return nil, err
	}
	if found["environment"] != environment {
		return nil, refuse("this ledger belongs to %v, not %s", found["environment"], environment)
	}
	return l, nil
}

// As says who writes from now on. Without it, the history names the merge service.
func (l *Ledger) As(writer string) *Ledger {
	l.writer = writer
	return l
}

// refresh returns the newest commit of the remote. It also drops one that a crash left behind.
func (l *Ledger) refresh(ctx context.Context) (string, error) {
	if _, err := l.repo.Git(ctx, "fetch", "-q", "--no-tags", l.remote, "+refs/heads/main:refs/heads/main"); err != nil {
		return "", err
	}
	head, err := l.repo.Git(ctx, "rev-parse", "refs/heads/main")
	if err != nil {
		return "", err
	}
	if l.seen != "" && l.seen != head && !contains(ctx, l.repo, head, l.seen) {
		return "", cmp.Or(ctx.Err(), ErrBehind)
	}
	l.seen = head
	return head, nil
}

// Head returns the newest commit of the ledger.
func (l *Ledger) Head(ctx context.Context) (string, error) {
	l.turn.Lock()
	defer l.turn.Unlock()
	return l.refresh(ctx)
}

// look reads the newest version of a record. It is nil if there is none.
func (l *Ledger) look(ctx context.Context, name string) (record, error) {
	l.turn.Lock()
	defer l.turn.Unlock()
	head, err := l.refresh(ctx)
	if err != nil {
		return nil, err
	}
	return l.read(ctx, head, name)
}

func (l *Ledger) read(ctx context.Context, commit, name string) (found record, err error) {
	blob, err := l.repo.Blob(ctx, commit, name)
	if err != nil || blob == "" {
		return nil, err
	}
	text, err := l.repo.Git(ctx, "cat-file", "blob", blob)
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal([]byte(text), &found)
	return found, err
}

// The only files that a ledger has besides environment.json. Names come from requests, so
// they are checked before one becomes a path.
var fileForm = regexp.MustCompile(`^(epoch|images/[0-9a-f]{64}|(lifecycles|merges)/[a-z0-9-]+/[a-z0-9-]+)\.json$`)

// append writes one record, and returns a commit of the ledger that contains it. The record
// counts only once the remote has accepted the push.
func (l *Ledger) append(ctx context.Context, name string, next record, message string, allowed func(old, next record) bool) (string, error) {
	if !fileForm.MatchString(name) {
		return "", refuse("%q is no name of a record", name)
	}
	// Reading gives plain JSON values, so the comparison needs them on both sides.
	text, err := encode(next)
	if err != nil {
		return "", err
	}
	next = nil
	if err := json.Unmarshal([]byte(text), &next); err != nil {
		return "", err
	}
	l.turn.Lock()
	defer l.turn.Unlock()
	var last string
	for alone := 0; ; {
		head, err := l.refresh(ctx)
		if err != nil {
			return "", err
		}
		if head != last {
			last, alone = head, 0
		}
		old, err := l.read(ctx, head, name)
		if err != nil {
			return "", err
		}
		if reflect.DeepEqual(old, next) {
			return head, nil // the remote already has it: a retry after a lost answer
		}
		if !allowed(old, next) {
			return "", refuse("%s cannot change from %v to %v", name, old, next)
		}
		made, err := commit(ctx, l.repo, head, []string{head}, name, next, message, l.writer)
		if err != nil {
			return "", err
		}
		if _, err = l.repo.Git(ctx, "push", "-q", l.remote, made+":refs/heads/main"); err == nil {
			l.seen = made
			// If the remote is lost right now, this copy is the only one with the new record.
			_, err := l.repo.Git(ctx, "update-ref", "refs/heads/main", made)
			return made, err
		}
		// Another writer appended first, and then the next refresh brings a new head. If it does
		// not, another writer may just be at it. After a few times, something else is wrong.
		if alone++; alone == 5 || ctx.Err() != nil {
			return "", err
		}
	}
}

func isNew(old, _ record) bool { return old == nil }

// --- lifecycles --------------------------------------------------------------------

var steps = []string{"active", "retired", "archived"}

// RecordLifecycle writes that an app is active, retired or archived. It only moves forward.
func (l *Ledger) RecordLifecycle(ctx context.Context, tenant, lifecycle, app, state, operation string) (string, error) {
	return l.append(ctx, "lifecycles/"+tenant+"/"+lifecycle+".json", record{"app": app, "state": state, "operation": operation},
		fmt.Sprintf("%s: %s is %s", app, lifecycle, state), func(old, next record) bool {
			if state == "active" {
				return old == nil
			}
			before, _ := old["state"].(string)
			return old != nil && old["app"] == app && slices.Index(steps, state) == slices.Index(steps, before)+1
		})
}

// Lifecycle returns the app and the state of a lifecycle, or "" if the ledger does not know it.
func (l *Ledger) Lifecycle(ctx context.Context, tenant, lifecycle string) (app, state string, err error) {
	found, err := l.look(ctx, "lifecycles/"+tenant+"/"+lifecycle+".json")
	app, _ = found["app"].(string)
	state, _ = found["state"].(string)
	return app, state, err
}

// Register returns the lifecycles of a tenant as the ConfigMap app-lifecycles holds them.
func (l *Ledger) Register(ctx context.Context, tenant string) (map[string]string, error) {
	return l.list(ctx, "lifecycles/"+tenant+"/", func(r record) string { return fmt.Sprintf("%v:%v", r["app"], r["state"]) })
}

// list reads every record in a folder.
func (l *Ledger) list(ctx context.Context, folder string, value func(record) string) (map[string]string, error) {
	l.turn.Lock()
	defer l.turn.Unlock()
	head, err := l.refresh(ctx)
	if err != nil {
		return nil, err
	}
	files, err := l.repo.Git(ctx, "ls-tree", "-r", "--name-only", head, "--", folder)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, name := range strings.Fields(files) {
		found, err := l.read(ctx, head, name)
		if err != nil {
			return nil, err
		}
		out[strings.TrimSuffix(strings.TrimPrefix(name, folder), ".json")] = value(found)
	}
	return out, nil
}

// --- images ------------------------------------------------------------------------

// Image returns "approved", "revoked", or "" for a digest without a decision.
func (l *Ledger) Image(ctx context.Context, digest string) (string, error) {
	found, err := l.look(ctx, "images/"+digest+".json")
	state, _ := found["state"].(string)
	return state, err
}

// RecordImage writes a decision. Approval follows a successful signature check, and
// revocation is final.
func (l *Ledger) RecordImage(ctx context.Context, digest, state string, details map[string]any) (string, error) {
	next := record{"state": state}
	for name, value := range details {
		next[name] = value
	}
	return l.append(ctx, "images/"+digest+".json", next, fmt.Sprintf("Image %.12s is %s", digest, state), func(old, next record) bool {
		return old == nil || old["state"] == "approved" && next["state"] == "revoked"
	})
}

// ImageDecisions returns every decision as the ConfigMap image-decisions holds them.
func (l *Ledger) ImageDecisions(ctx context.Context) (map[string]string, error) {
	return l.list(ctx, "images/", func(r record) string { return fmt.Sprint(r["state"]) })
}

// --- merges ------------------------------------------------------------------------

// Merge is the evidence of one merge. Together with the spec in Git it is enough to rebuild
// the operation in the journal, with the function restore_operation.
type Merge struct {
	Operation       string    `json:"operation"`
	Type            string    `json:"type"`
	App             string    `json:"app"`
	Lifecycle       string    `json:"lifecycle"`
	BaseRelease     *string   `json:"base_release"` // nil for a create
	Requester       string    `json:"requester"`
	Reviewer        string    `json:"reviewer"`
	RecoveryEpoch   string    `json:"recovery_epoch"`
	IdempotencyKey  string    `json:"idempotency_key"`
	IntentHash      string    `json:"intent_hash"`
	SpecFingerprint *string   `json:"spec_fingerprint"` // nil for an archive
	ReviewedHead    string    `json:"reviewed_head"`
	MergeCommit     string    `json:"merge_commit"`
	MergeTree       string    `json:"merge_tree"`
	PolicyVersion   string    `json:"policy_version"`
	ImageDigests    []string  `json:"image_digests"` // none for a decommission or an archive
	AcceptedAt      time.Time `json:"accepted_at"`
	MergedAt        time.Time `json:"merged_at"`
}

// RecordMerge writes the evidence of a merge. A retry has to bring the same values.
func (l *Ledger) RecordMerge(ctx context.Context, tenant string, m Merge) (string, error) {
	if m.ImageDigests == nil {
		m.ImageDigests = []string{}
	}
	text, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	var r record
	if err := json.Unmarshal(text, &r); err != nil {
		return "", err
	}
	for name, value := range r {
		if value == "" || value == "0001-01-01T00:00:00Z" {
			return "", refuse("a merge record needs %s", name)
		}
	}
	return l.append(ctx, "merges/"+tenant+"/"+m.Operation+".json", r, "Merge "+m.Operation, isNew)
}

// HasMerge reports whether the ledger has the evidence of an operation's merge.
func (l *Ledger) HasMerge(ctx context.Context, tenant, operation string) (bool, error) {
	found, err := l.look(ctx, "merges/"+tenant+"/"+operation+".json")
	return found != nil, err
}

// Merges returns every merge of a tenant that the ledger can prove, by its merge commit.
func (l *Ledger) Merges(ctx context.Context, tenant string) (map[string]Merge, error) {
	l.turn.Lock()
	defer l.turn.Unlock()
	head, err := l.refresh(ctx)
	if err != nil {
		return nil, err
	}
	folder := "merges/" + tenant + "/"
	files, err := l.repo.Git(ctx, "ls-tree", "-r", "--name-only", head, "--", folder)
	if err != nil {
		return nil, err
	}
	found := map[string]Merge{}
	for _, name := range strings.Fields(files) {
		text, err := l.repo.Git(ctx, "cat-file", "blob", head+":"+name)
		if err != nil {
			return nil, err
		}
		var m Merge
		if err := json.Unmarshal([]byte(text), &m); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		found[m.MergeCommit] = m
	}
	return found, nil
}

// Tenants names every tenant that has a merge or an app in the ledger.
func (l *Ledger) Tenants(ctx context.Context) ([]string, error) {
	l.turn.Lock()
	defer l.turn.Unlock()
	head, err := l.refresh(ctx)
	if err != nil {
		return nil, err
	}
	folders, err := l.repo.Git(ctx, "ls-tree", "-d", "--name-only", head, "--", "lifecycles/", "merges/")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, folder := range strings.Fields(folders) {
		names = append(names, folder[strings.LastIndex(folder, "/")+1:])
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

// Mirror brings a commit of a tenant's main, with everything before it, to the copy of the
// repository on the recovery store. That copy only moves forward as well.
func Mirror(ctx context.Context, repo git.Repository, commit, address string) error {
	_, err := repo.Run(ctx, "", settings(), "push", "-q", address, commit+":refs/heads/main")
	return err
}

// Mirrored fetches the copy of a tenant's repository into a local one, and returns its main, or ""
// if nothing was merged yet. A copy that does not exist is an error.
func Mirrored(ctx context.Context, repo git.Repository, address string) (string, error) {
	found, err := repo.Run(ctx, "", settings(), "ls-remote", address, "refs/heads/main")
	if err != nil || found == "" {
		return "", err
	}
	if _, err := repo.Run(ctx, "", settings(), "fetch", "-q", "--no-tags", address, "+refs/heads/main:refs/recovery/mirror"); err != nil {
		return "", err
	}
	return repo.Git(ctx, "rev-parse", "refs/recovery/mirror")
}

// --- recovery ----------------------------------------------------------------------

func newEpoch(number int) string {
	random := make([]byte, 16) // never given out again, even if the number is
	rand.Read(random)
	return strconv.Itoa(number) + "-" + hex.EncodeToString(random)
}

// Epoch returns the active recovery epoch.
func (l *Ledger) Epoch(ctx context.Context) (string, error) {
	found, err := l.look(ctx, "epoch.json")
	epoch, _ := found["epoch"].(string)
	if err == nil && epoch == "" {
		err = refuse("it has no epoch")
	}
	return epoch, err
}

// AdvanceEpoch begins a new epoch. Run it once for each recovery, before writes open. seen
// is the epoch that this recovery has found, so of two recoveries at once only one goes on.
func (l *Ledger) AdvanceEpoch(ctx context.Context, seen, reason string) (string, error) {
	number, err := strconv.Atoi(strings.Split(seen, "-")[0])
	if err != nil {
		return "", refuse("%q is no epoch", seen)
	}
	next := newEpoch(number + 1)
	_, err = l.append(ctx, "epoch.json", record{"epoch": next, "previous": seen, "reason": reason}, "Epoch "+next, func(old, next record) bool {
		return old["epoch"] == next["previous"]
	})
	if err != nil {
		return "", err
	}
	return next, nil
}

// Unused reports whether nothing has been recorded since the ledger was created.
func (l *Ledger) Unused(ctx context.Context) (bool, error) {
	l.turn.Lock()
	defer l.turn.Unlock()
	head, err := l.refresh(ctx)
	if err != nil {
		return false, err
	}
	commits, err := l.repo.Git(ctx, "rev-list", "--count", head)
	return commits == "2", err // the environment and the first epoch
}

// Require refuses a ledger that is behind something the platform has already relied on.
func (l *Ledger) Require(ctx context.Context, seen string) error {
	l.turn.Lock()
	defer l.turn.Unlock()
	head, err := l.refresh(ctx)
	if err != nil {
		return err
	}
	if !contains(ctx, l.repo, head, seen) {
		return cmp.Or(ctx.Err(), ErrBehind)
	}
	return nil
}

// contains reports whether a commit is part of the history that ends with head.
func contains(ctx context.Context, repo git.Repository, head, commit string) bool {
	_, err := repo.Git(ctx, "merge-base", "--is-ancestor", commit, head)
	return err == nil
}

// Newest returns the address of the copy that contains all others. Copies that have
// diverged stop a recovery, because somebody has to decide between them.
func Newest(ctx context.Context, copies []string) (string, error) {
	work, err := os.MkdirTemp("", "sanad-ledger-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(work)
	repo, err := git.Init(ctx, work+"/all.git", settings()...)
	if err != nil {
		return "", err
	}
	name := func(i int) string { return "refs/copies/" + strconv.Itoa(i) }
	for i, address := range copies {
		if _, err := repo.Git(ctx, "fetch", "-q", "--no-tags", address, "+refs/heads/main:"+name(i)); err != nil {
			return "", err
		}
	}
	for i, address := range copies {
		all := true
		for other := range copies {
			all = all && contains(ctx, repo, name(i), name(other))
		}
		if all {
			return address, ctx.Err()
		}
	}
	return "", errors.Join(ctx.Err(), refuse("the surviving copies have diverged"))
}

// Forward brings the ledger in one copy to what another one holds. Only a copy that is part of the
// other one can take that. The first may be empty, for example on a new recovery store.
func Forward(ctx context.Context, from, to string) error {
	work, err := os.MkdirTemp("", "sanad-ledger-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	repo, err := git.Init(ctx, work+"/all.git", settings()...)
	if err != nil {
		return err
	}
	if _, err := repo.Git(ctx, "fetch", "-q", "--no-tags", from, "+refs/heads/main:refs/heads/main"); err != nil {
		return err
	}
	_, err = repo.Git(ctx, "push", "-q", to, "refs/heads/main:refs/heads/main")
	return err
}

// Merged is what the recovery point needs to know about one merge.
type Merged struct {
	At      time.Time
	Commit  string
	Digests []string
}

// RecoveryPoint returns the latest time through which every store can be rebuilt together. A
// merge counts only if the mirror has its commit, the ledger has its record, and the
// recovery store has every image.
func RecoveryPoint(cutoff, journalUntil time.Time, merges []Merged, mirrored, recorded, artifacts map[string]bool) time.Time {
	point := cutoff
	if journalUntil.Before(point) {
		point = journalUntil
	}
	for _, m := range merges {
		missing := !mirrored[m.Commit] || !recorded[m.Commit] || slices.ContainsFunc(m.Digests, func(d string) bool { return !artifacts[d] })
		if missing && m.At.Before(point) {
			point = m.At
		}
	}
	return point
}
