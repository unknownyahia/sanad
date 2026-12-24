package mergerules

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"strings"
	"testing"

	"sanad.internal/internal/git"
)

// The cases of contracts/tests/test_merge_rules.py, in the same order, and the exact bytes
// and commit IDs that the Python reference produces (testdata/generate.py).

var ctx = context.Background()

func TestMain(m *testing.M) {
	os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	os.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	os.Exit(m.Run())
}

func must[T any](t *testing.T) func(T, error) T {
	return func(value T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

type step struct {
	Operation struct {
		ID          string         `json:"id"`
		Type        string         `json:"type"`
		App         string         `json:"app"`
		BaseRelease *string        `json:"base_release"`
		Resource    map[string]any `json:"resource"`
		CreatedAt   int64          `json:"created_at"`
	} `json:"operation"`
	History              map[string]string `json:"history"`
	Main, Commit, Merged string
}

func reference(t *testing.T) (out struct {
	Texts, Documents [][2]any
	Commits          struct {
		First string
		Steps []step
	}
}) {
	t.Helper()
	text := must[[]byte](t)(os.ReadFile("testdata/reference.json"))
	if err := json.Unmarshal(text, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestYAMLIsWhatPyYAMLWrites(t *testing.T) {
	want := reference(t)
	for _, pair := range want.Texts {
		got, err := yamlText(map[string]any{"k": pair[0]})
		if err != nil || got != pair[1] {
			t.Errorf("%q: got %q, %v, want %q", pair[0], got, err, pair[1])
		}
	}
	for i, pair := range want.Documents {
		if got, err := yamlText(pair[0]); err != nil || got != pair[1] {
			t.Errorf("document %d: %v\ngot:\n%s\nwant:\n%s", i, err, got, pair[1])
		}
	}
	for _, text := range []string{"a\nb", "a\tb", "é", "\x00", "a\r"} {
		if got, err := yamlText(text); err == nil {
			t.Errorf("%q was written as %q, but PyYAML would use double quotes", text, got)
		}
	}
}

// tenant is a tenant repository and the small part of the journal that the rules read.
type tenant struct {
	*testing.T
	repo    git.Repository
	first   string
	history map[string]string
	release map[string]string
	count   int
	image   map[string]any
}

func newTenant(t *testing.T) *tenant {
	t.Helper()
	repo := must[git.Repository](t)(git.Init(ctx, t.TempDir()))
	one := must[string](t)
	readme := one(repo.Run(ctx, "One file per app.\n", nil, "hash-object", "-w", "--stdin"))
	empty := one(repo.Run(ctx, "", nil, "mktree"))
	first := one(repo.Commit(ctx, one(repo.TreeWith(ctx, empty, "apps/README.md", readme)), nil, "Start\n", "platform-operator", 1))
	one(repo.Git(ctx, "update-ref", "refs/heads/main", first))
	return &tenant{T: t, repo: repo, first: first, history: map[string]string{}, release: map[string]string{}}
}

func (t *tenant) one(value string, err error) string {
	t.Helper()
	return must[string](t.T)(value, err)
}
func (t *tenant) main() string { t.Helper(); return t.one(t.repo.Git(ctx, "rev-parse", "main")) }

func (t *tenant) request(app, kind, image string) Operation {
	t.count++
	number := fmt.Sprintf("00000000-0000-4000-8000-%012d", t.count)
	op := Operation{ID: number, Type: kind, App: app, CreatedAt: 1_800_000_000 + int64(t.count), Resource: map[string]any{
		"kind": "Application", "metadata": map[string]any{"name": app}, "spec": map[string]any{"image": strings.Repeat(image, 64), "release": "rel-" + number}}}
	if kind != "create" {
		op.BaseRelease = t.release[app]
	}
	return op
}

func (t *tenant) proposal(op Operation) string {
	t.Helper()
	return t.one(ProposalCommit(ctx, t.repo, op, t.history, t.first))
}

func (t *tenant) before(op Operation, head, main string) (string, string) {
	t.Helper()
	reason, tree, err := CheckBeforeMerge(ctx, t.repo, op, head, main, t.history, t.first)
	if err != nil {
		t.Fatal(err)
	}
	return reason, tree
}

// outside is a change that bypassed the platform.
func (t *tenant) outside(path, text string) {
	t.Helper()
	blob := t.one(t.repo.Run(ctx, text, nil, "hash-object", "-w", "--stdin"))
	commit := t.one(t.repo.Commit(ctx, t.one(t.repo.TreeWith(ctx, "main", path, blob)), []string{t.main()}, "Emergency change\n", "on-call", 5))
	t.one(t.repo.Git(ctx, "update-ref", "refs/heads/main", commit))
}

// merge does what the forge does: a merge commit with main first and the head second.
func (t *tenant) merge(op Operation) string {
	t.Helper()
	main, head := t.main(), t.proposal(op)
	reason, tree := t.before(op, head, main)
	if reason != "ok" {
		t.Fatal(reason)
	}
	if byGit := t.one(t.repo.Git(ctx, "merge-tree", "--write-tree", main, head)); byGit != tree {
		t.Fatal("Git's own merge gives another tree")
	}
	merged := t.one(t.repo.Commit(ctx, tree, []string{main, head}, "Merge\n", "forge", 1_900_000_000+int64(t.count)))
	t.one(t.repo.Git(ctx, "update-ref", "refs/heads/main", merged, main))
	if !must[bool](t.T)(CheckAfterMerge(ctx, t.repo, merged, head, main, tree)) {
		t.Fatal("the merge that was just made is not the validated one")
	}
	t.history["rel-"+op.ID], t.release[op.App] = merged, "rel-"+op.ID
	return merged
}

func TestCommitIDsAreThoseOfTheReference(t *testing.T) {
	want, mine := reference(t).Commits, newTenant(t)
	if mine.first != want.First {
		t.Fatalf("the first commit is %s, want %s", mine.first, want.First)
	}
	for _, s := range want.Steps {
		op := Operation{ID: s.Operation.ID, Type: s.Operation.Type, App: s.Operation.App, Resource: s.Operation.Resource, CreatedAt: s.Operation.CreatedAt}
		if s.Operation.BaseRelease != nil {
			op.BaseRelease = *s.Operation.BaseRelease
		}
		if !maps.Equal(mine.history, s.History) || mine.main() != s.Main {
			t.Fatalf("%s %s: another history", op.Type, op.App)
		}
		if got := mine.proposal(op); got != s.Commit {
			t.Fatalf("%s %s: commit %s, want %s", op.Type, op.App, got, s.Commit)
		}
		mine.count++ // the merge time of the reference
		if got := mine.merge(op); got != s.Merged {
			t.Fatalf("%s %s: merge %s, want %s", op.Type, op.App, got, s.Merged)
		}
	}
}

func TestRetryBuildsTheSameCommitOnAnotherClone(t *testing.T) {
	a := newTenant(t)
	a.merge(a.request("web", "create", "1"))
	op := a.request("web", "update", "2")
	first := a.proposal(op)
	a.merge(a.request("other", "create", "1"))
	second := git.Repository{Path: t.TempDir()}
	if out, err := exec.Command("git", "clone", "-q", "--bare", a.repo.Path, second.Path).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got := a.one(ProposalCommit(ctx, second, op, a.history, a.first)); got != first {
		t.Fatalf("got %s, want %s", got, first)
	}
	a.merge(op)
}

func TestAProposalNamesItsOperation(t *testing.T) {
	a := newTenant(t)
	op := a.request("web", "create", "1")
	for commit, want := range map[string]string{a.proposal(op): op.ID, a.first: ""} {
		if got := a.one(OperationOf(ctx, a.repo, commit)); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestEveryOtherProposalIsRefused(t *testing.T) {
	a := newTenant(t)
	a.merge(a.request("web", "create", "1"))
	a.merge(a.request("other", "create", "1"))
	op, main := a.request("web", "update", "2"), a.main()
	good := a.proposal(op)
	parent := a.one(a.repo.Git(ctx, "rev-parse", good+"^"))
	blob := a.one(a.repo.Run(ctx, "kind: Secret\n", nil, "hash-object", "-w", "--stdin"))
	message := a.one(a.repo.Git(ctx, "log", "-1", "--format=%B", good)) + "\n"
	forged := func(tree string, parents ...string) string {
		return a.one(a.repo.Commit(ctx, tree, parents, message, bot, op.CreatedAt))
	}
	with := func(commit, path string) string { return a.one(a.repo.TreeWith(ctx, commit, path, blob)) }
	for what, head := range map[string]string{
		"another app's file as well":        forged(with(good, "apps/other.yaml"), parent),
		"a file outside apps":               forged(with(good, "bootstrap.yaml"), parent),
		"other content":                     forged(with(good, "apps/web.yaml"), parent),
		"a second commit on top":            forged(a.one(a.repo.Tree(ctx, good)), good),
		"the same change rebased onto main": forged(a.one(a.repo.TreeWith(ctx, main, "apps/web.yaml", a.one(a.repo.Blob(ctx, good, "apps/web.yaml")))), main),
	} {
		if reason, _ := a.before(op, head, main); reason != "proposal_changed" {
			t.Errorf("%s: %s", what, reason)
		}
	}
	if reason, _ := a.before(op, good, main); reason != "ok" {
		t.Error(reason)
	}
}

func TestChangedBaseIsAConflictAndAnotherAppIsNot(t *testing.T) {
	a := newTenant(t)
	a.merge(a.request("web", "create", "1"))
	waiting := a.request("web", "update", "2")
	head := a.proposal(waiting)
	a.merge(a.request("other", "create", "1"))
	if reason, _ := a.before(waiting, head, a.main()); reason != "ok" {
		t.Error(reason)
	}
	a.outside("apps/web.yaml", "changed: outside\n")
	if reason, _ := a.before(waiting, head, a.main()); reason != "base_changed" {
		t.Error(reason)
	}
}

func TestOutsideChangeIsNoticedUntilTheContentIsBack(t *testing.T) {
	a := newTenant(t)
	expect := func(last string, want bool) {
		t.Helper()
		if got := must[bool](t)(ChangedOutside(ctx, a.repo, a.main(), last)); got != want {
			t.Errorf("changed outside: %v, want %v", got, want)
		}
	}
	expect(a.first, false)
	last := a.merge(a.request("web", "create", "1"))
	before := a.one(a.repo.Git(ctx, "show", "main:apps/web.yaml")) + "\n"
	expect(last, false)
	a.outside("apps/web.yaml", "changed: outside\n")
	expect(last, true)
	a.outside("apps/web.yaml", before)
	expect(last, false)
}

func TestAnotherMergeCommitIsNoticed(t *testing.T) {
	a := newTenant(t)
	a.merge(a.request("web", "create", "1"))
	op, main := a.request("web", "update", "2"), a.main()
	head := a.proposal(op)
	_, tree := a.before(op, head, main)
	blob := a.one(a.repo.Run(ctx, "kind: Secret\n", nil, "hash-object", "-w", "--stdin"))
	commit := func(tree string, parents ...string) string {
		return a.one(a.repo.Commit(ctx, tree, parents, "Merge\n", "forge", 9))
	}
	extra := commit(a.one(a.repo.TreeWith(ctx, tree, "apps/extra.yaml", blob)), main, head)
	for merged, want := range map[string]bool{extra: false, commit(tree, main): false,
		commit(tree, commit(tree, main), head): false, commit(tree, main, head): true} {
		if got := must[bool](t)(CheckAfterMerge(ctx, a.repo, merged, head, main, tree)); got != want {
			t.Errorf("%s: %v, want %v", merged, got, want)
		}
	}
}

func TestArchiveRemovesOneFileAndTheNameCanReturn(t *testing.T) {
	a := newTenant(t)
	files := func(want string) {
		t.Helper()
		if got := a.one(a.repo.Git(ctx, "ls-tree", "-r", "--name-only", "main")); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	a.merge(a.request("web", "create", "1"))
	a.merge(a.request("web", "update", "2"))
	a.merge(a.request("web", "archive", "1"))
	files("apps/README.md")
	a.merge(a.request("web", "create", "3"))
	files("apps/README.md\napps/web.yaml")
}

func TestAnArchiveThatDidNotComeToItsEndCanBeRequestedAgain(t *testing.T) {
	a := newTenant(t)
	a.merge(a.request("web", "create", "1"))
	late := a.request("web", "archive", "1")
	a.merge(a.request("web", "archive", "1"))
	a.merge(a.request("other", "create", "1")) // to Git, this looks as if web had been renamed
	if reason, _ := a.before(late, a.proposal(late), a.main()); reason != "base_changed" {
		t.Errorf("an archive that starts from a release which is gone: %s", reason)
	}
	before := a.one(a.repo.Tree(ctx, "main"))
	a.merge(a.request("web", "archive", "1"))
	if after := a.one(a.repo.Tree(ctx, "main")); after != before {
		t.Error("the second archive changed main")
	}
}

func TestOnlyTheNewestIndependentReviewAtTheHeadCounts(t *testing.T) {
	const dev1, dev2, mona, omar, guest, unknown = 1, 2, 3, 4, 5, 99
	people := map[int64]string{dev1: "dana", dev2: "dana", mona: "mona", omar: "omar", guest: "guest"}
	maintainers := map[string]bool{"dana": true, "mona": true, "omar": true} // dana requests, and is a maintainer too
	yes := func(who int64) Review { return Review{who, "APPROVED", "h1", false} }
	no := func(who int64) Review { return Review{who, "REQUEST_CHANGES", "h1", false} }
	waiting := Verdict{Result: "awaiting_review"}
	own := Verdict{Result: "approval_not_independent"}
	for what, c := range map[string]struct {
		reviews []Review
		want    Verdict
	}{
		"no review":                      {nil, waiting},
		"a maintainer":                   {[]Review{yes(mona)}, Verdict{"approved", "mona"}},
		"the requester":                  {[]Review{yes(dev1)}, own},
		"the requester's second account": {[]Review{yes(dev2)}, own},
		"someone else":                   {[]Review{yes(guest)}, waiting},
		"an unknown account":             {[]Review{yes(unknown)}, waiting},
		"an earlier head":                {[]Review{{mona, "APPROVED", "h0", false}}, waiting},
		"a dismissed approval":           {[]Review{{mona, "APPROVED", "h1", true}}, waiting},
		"a comment afterwards":           {[]Review{yes(mona), {mona, "COMMENT", "h1", false}}, Verdict{"approved", "mona"}},
		"changed to a rejection":         {[]Review{yes(mona), no(mona)}, Verdict{"rejected", "mona"}},
		"changed to an approval":         {[]Review{no(mona), yes(mona)}, Verdict{"approved", "mona"}},
		"one approves, one rejects":      {[]Review{yes(mona), no(omar)}, Verdict{"rejected", "omar"}},
		"the requester requests changes": {[]Review{yes(mona), no(dev1)}, Verdict{"approved", "mona"}}, // she withdraws instead
	} {
		if got := ReviewResult(c.reviews, "h1", "dana", people, maintainers); got != c.want {
			t.Errorf("%s: %v, want %v", what, got, c.want)
		}
	}
}

func TestNothingIsApprovedWhileTheRequestersOwnApprovalStands(t *testing.T) {
	const dev1, dev2, mona = 1, 2, 3
	people := map[int64]string{dev1: "dana", dev2: "dana", mona: "mona"}
	both, onlyMona := map[string]bool{"dana": true, "mona": true}, map[string]bool{"mona": true}
	yes := func(who int64) Review { return Review{who, "APPROVED", "h1", false} }
	no := func(who int64) Review { return Review{who, "REQUEST_CHANGES", "h1", false} }
	blocked, approved := Verdict{Result: "approval_not_independent"}, Verdict{"approved", "mona"}
	for what, c := range map[string]struct {
		reviews     []Review
		maintainers map[string]bool
		want        Verdict
	}{
		"she approves last":             {[]Review{yes(mona), yes(dev1)}, both, blocked},
		"she approves first":            {[]Review{yes(dev1), yes(mona)}, both, blocked},
		"from her second account":       {[]Review{yes(mona), yes(dev2)}, both, blocked},
		"for an earlier head":           {[]Review{yes(mona), {dev1, "APPROVED", "h0", false}}, both, blocked}, // the forge can count it all the same
		"she is only a developer":       {[]Review{yes(mona), yes(dev1)}, onlyMona, blocked},
		"a maintainer requests changes": {[]Review{no(mona), yes(dev1)}, both, Verdict{"rejected", "mona"}},
		"hers was dismissed":            {[]Review{yes(mona), {dev1, "APPROVED", "h1", true}}, both, approved},
		"she requests changes instead":  {[]Review{yes(mona), yes(dev1), no(dev1)}, both, approved},
		"the other account does so":     {[]Review{yes(mona), yes(dev1), no(dev2)}, both, blocked}, // the forge counts each account
		"she only comments afterwards":  {[]Review{yes(mona), yes(dev1), {dev1, "COMMENT", "h1", false}}, both, blocked},
	} {
		if got := ReviewResult(c.reviews, "h1", "dana", people, c.maintainers); got != c.want {
			t.Errorf("%s: %v, want %v", what, got, c.want)
		}
	}
}

func TestFallbackPushIsRefusedIfMainHasMoved(t *testing.T) {
	a := newTenant(t)
	a.merge(a.request("web", "create", "1"))
	service := git.Repository{Path: t.TempDir()}
	if out, err := exec.Command("git", "clone", "-q", "--bare", a.repo.Path, service.Path).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	op, main := a.request("web", "update", "2"), a.main()
	head := a.one(ProposalCommit(ctx, service, op, a.history, a.first))
	_, tree, err := CheckBeforeMerge(ctx, service, op, head, main, a.history, a.first)
	if err != nil {
		t.Fatal(err)
	}
	merged := a.one(service.Commit(ctx, tree, []string{main, head}, "Merge\n", "merge-service", 9))
	a.merge(a.request("other", "create", "1"))
	push := []string{"push", "origin", "--force-with-lease=main:" + main, merged + ":refs/heads/main"}
	if _, err := service.Git(ctx, push...); err == nil {
		t.Fatal("it overwrote a newer main")
	}
	a.one(a.repo.Git(ctx, "update-ref", "refs/heads/main", main))
	a.one(service.Git(ctx, push...))
	if a.main() != merged {
		t.Fatal("main is not the validated merge")
	}
}
