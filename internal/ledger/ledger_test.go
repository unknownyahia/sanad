package ledger

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"sanad.internal/internal/git"
	"sanad.internal/internal/remote"
)

// The cases of contracts/tests/test_ledger.py, in the same order. The files look the same as
// well, because either side can read what the other wrote.
//
// The ledgers are in a local folder, or on a computer that SSH reaches:
//
//	LEDGER_STORE=you@computer go test -count=1 ./internal/ledger

var ctx = context.Background()

func TestMain(m *testing.M) {
	os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	os.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	os.Setenv("GIT_SSH_COMMAND", "ssh "+strings.Join(remote.Options, " "))
	os.Exit(m.Run())
}

// store is a folder for the ledgers of one test, where the platform's own one would be too.
type store struct {
	*testing.T
	host, folder string
}

func newStore(t *testing.T) store {
	t.Helper()
	host := os.Getenv("LEDGER_STORE")
	if host == "" {
		return store{t, "", t.TempDir()}
	}
	s := store{t, host, "sanad-recovery/test-ledger-" + strings.ToLower(rand.Text())}
	t.Cleanup(func() {
		if !t.Failed() { // what a failed test leaves there can be looked at
			s.sh("rm -rf -- " + s.folder)
		}
	})
	return s
}

// sh runs a command on the computer that has the ledgers.
func (s store) sh(script string) string {
	s.Helper()
	cmd := exec.Command("sh", "-c", script)
	if s.host != "" {
		cmd = exec.Command("ssh", append(slices.Clone(remote.Options), s.host, script)...)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		s.Fatalf("%s: %v: %s", script, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (s store) address(name string) string {
	if s.host != "" {
		return s.host + ":" + s.folder + "/" + name
	}
	return s.folder + "/" + name
}

func (s store) path(name string) string { return s.folder + "/" + name }

func (s store) create(name, environment string) string {
	s.Helper()
	if err := Create(ctx, s.address(name), environment); err != nil {
		s.Fatal(err)
	}
	return s.address(name)
}

func (s store) open(remote string) *Ledger {
	s.Helper()
	l, err := Open(ctx, filepath.Join(s.TempDir(), "copy.git"), remote, "lab")
	if err != nil {
		s.Fatal(err)
	}
	return l
}

func ok[T any](t testing.TB) func(T, error) T {
	return func(value T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

func refused(t *testing.T, err error, words string) {
	t.Helper()
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), words) {
		t.Errorf("got %v, want a refusal that says %q", err, words)
	}
}

func merge(n string) Merge {
	at := time.Date(2026, 12, 22, 20, 0, 0, 0, time.UTC)
	return Merge{Operation: "op-" + n, Type: "create", App: "web", Lifecycle: "lc-" + n, Requester: "r", Reviewer: "v", RecoveryEpoch: "1-a",
		IdempotencyKey: "k", IntentHash: "00", SpecFingerprint: new("v1:1"), ReviewedHead: "h", MergeCommit: "m" + n, MergeTree: "t",
		PolicyVersion: "p", ImageDigests: []string{"d"}, AcceptedAt: at, MergedAt: at}
}

func TestTwoWritersAtOnceLoseNothingAndWriteNothingTwice(t *testing.T) {
	s := newStore(t)
	remote := s.create("remote.git", "lab")
	var all sync.WaitGroup
	for _, writer := range []string{"a", "b"} {
		l := s.open(remote)
		for n := range 8 {
			// Every tenant has its own loop in the merge service, and they share one copy.
			all.Go(func() {
				for range 2 { // the second time is a retry after a lost answer
					if _, err := l.RecordMerge(ctx, "alpha", merge(fmt.Sprint(writer, "-", n))); err != nil {
						t.Error(err)
					}
				}
			})
		}
	}
	all.Wait()
	if count := s.sh("git -C " + s.path("remote.git") + " rev-list --count main"); count != "18" {
		t.Errorf("%s commits, want the first two and 16 records", count)
	}
	if files := s.sh("git -C " + s.path("remote.git") + " ls-tree -r --name-only main merges/alpha/"); len(strings.Fields(files)) != 16 {
		t.Errorf("the ledger holds %s", files)
	}
}

func TestARecordCountsOnlyOnceTheRemoteHasIt(t *testing.T) {
	s := newStore(t)
	remote := s.create("remote.git", "lab")
	l := s.open(remote)
	hook := s.path("remote.git/hooks/pre-receive")
	s.sh("mkdir -p " + s.path("remote.git/hooks") + " && printf '#!/bin/sh\\nexit 1\\n' >" + hook + " && chmod +x " + hook) // it fails after the local commit
	if _, err := l.RecordMerge(ctx, "alpha", merge("1")); err == nil || errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "pre-receive hook declined") {
		t.Errorf("while the ledger refuses every push: %v", err)
	}
	s.sh("rm " + hook + " && mv " + s.path("remote.git") + " " + s.path("away.git"))
	if _, err := l.RecordMerge(ctx, "alpha", merge("1")); err == nil || errors.Is(err, ErrRefused) {
		t.Errorf("while the ledger is away: %v", err)
	}
	if _, err := l.Image(ctx, strings.Repeat("1", 64)); err == nil {
		t.Error("the state was answered from an old copy")
	}
	s.sh("mv " + s.path("away.git") + " " + s.path("remote.git"))
	if found := ok[bool](t)(s.open(remote).HasMerge(ctx, "alpha", "op-1")); found {
		t.Error("a record that never arrived counts")
	}
	commit := ok[string](t)(l.RecordMerge(ctx, "alpha", merge("1")))
	if found := ok[bool](t)(s.open(remote).HasMerge(ctx, "alpha", "op-1")); !found {
		t.Error("the retry did not deliver the record")
	}
	if head := s.sh("git -C " + s.path("remote.git") + " rev-parse main"); head != commit {
		t.Errorf("the record is in %s, and the ledger ends with %s", commit, head)
	}
	other := merge("1")
	other.MergeCommit = "another"
	_, err := l.RecordMerge(ctx, "alpha", other)
	refused(t, err, "cannot change")
}

func TestAnOldCopyCannotLowerTheEpoch(t *testing.T) {
	s := newStore(t)
	remote := s.create("remote.git", "lab")
	l, old := s.open(remote), s.open(remote)
	first := ok[string](t)(l.Epoch(ctx))
	stale := ok[string](t)(old.repo.Git(ctx, "rev-parse", "main"))
	current := ok[string](t)(l.AdvanceEpoch(ctx, first, "restore"))
	other := ok[string](t)(old.repo.Commit(ctx, ok[string](t)(old.repo.Tree(ctx, stale)), []string{stale}, "stale\n", "x", 1))
	for _, push := range []string{other + ":refs/heads/main", "+" + other + ":refs/heads/main", "+" + stale + ":refs/heads/main", ":refs/heads/main"} {
		if _, err := old.repo.Git(ctx, "push", "-q", remote, push); err == nil {
			t.Errorf("the ledger accepted a push of %s", push)
		}
	}
	if now := ok[string](t)(l.Epoch(ctx)); now != current {
		t.Errorf("the epoch is %s, not %s", now, current)
	}
	if again := ok[string](t)(old.AdvanceEpoch(ctx, current, "second restore")); !strings.HasPrefix(again, "3-") {
		t.Errorf("the next epoch is %s", again)
	}
}

func TestALedgerRestoredFromAnOldCopyIsRecognized(t *testing.T) {
	s := newStore(t)
	remote := s.create("remote.git", "lab")
	s.sh("cp -R " + s.path("remote.git") + " " + s.path("backup.git"))
	l := s.open(remote)
	first := ok[string](t)(l.Epoch(ctx))
	lost, reliedOn := ok[string](t)(l.AdvanceEpoch(ctx, first, "first restore")), ok[string](t)(l.Head(ctx))
	if err := l.Require(ctx, reliedOn); err != nil {
		t.Error(err)
	}
	restored := s.open(s.address("backup.git"))
	refused(t, restored.Require(ctx, reliedOn), "behind the last position")
	copies := []string{s.address("backup.git"), remote}
	if found := ok[string](t)(Newest(ctx, copies)); found != remote {
		t.Errorf("the newest copy is %s", found)
	}
	again := ok[string](t)(restored.AdvanceEpoch(ctx, first, "second restore"))
	if again[:2] != lost[:2] || again == lost {
		t.Errorf("the lost epoch %s was given out again: %s", lost, again)
	}
	_, err := Newest(ctx, copies)
	refused(t, err, "diverged")
}

func TestALedgerThatGoesBackIsNoticedByARunningProcess(t *testing.T) {
	s := newStore(t)
	remote := s.create("remote.git", "lab")
	s.sh("cp -R " + s.path("remote.git") + " " + s.path("backup.git"))
	l, digest := s.open(remote), strings.Repeat("6", 64)
	ok[string](t)(l.RecordImage(ctx, digest, "revoked", nil))
	s.sh("mv " + s.path("remote.git") + " " + s.path("lost.git") + " && mv " + s.path("backup.git") + " " + s.path("remote.git"))
	_, err := l.Image(ctx, digest)
	refused(t, err, "behind the last position")
	_, err = l.RecordImage(ctx, digest, "approved", nil)
	refused(t, err, "behind the last position")
}

func TestOfTwoRecoveriesAtOnceOnlyOneAdvancesTheEpoch(t *testing.T) {
	s := newStore(t)
	remote := s.create("remote.git", "lab")
	first, second := s.open(remote), s.open(remote)
	seen := ok[string](t)(second.Epoch(ctx))
	ok[string](t)(first.AdvanceEpoch(ctx, seen, "mine"))
	_, err := second.AdvanceEpoch(ctx, seen, "also mine")
	refused(t, err, "cannot change")
}

func TestALedgerFromAnotherEnvironmentIsRefused(t *testing.T) {
	s := newStore(t)
	_, err := Open(ctx, filepath.Join(t.TempDir(), "copy.git"), s.create("remote.git", "production"), "lab")
	refused(t, err, "belongs to production")
	refused(t, Create(ctx, s.address("remote.git"), "lab"), "exists already")
	refused(t, Create(ctx, "host:x; touch y", "lab"), "no address") // the remote's shell reads it
}

func TestLifecyclesOnlyMoveForward(t *testing.T) {
	s := newStore(t)
	remote := s.create("remote.git", "lab")
	l := s.open(remote)
	for _, step := range []struct{ life, app, state, operation, refusal string }{
		{"lc-1", "web", "retired", "op-0", "cannot change"},
		{"lc-1", "web", "active", "op-1", ""},
		{"lc-1", "web", "active", "op-1", ""}, // a retry
		{"lc-1", "web", "archived", "op-9", "cannot change"},
		{"lc-1", "other", "retired", "op-9", "cannot change"},
		{"lc-1", "web", "retired", "op-2", ""},
		{"lc-1", "web", "archived", "op-3", ""},
		{"lc-1", "web", "active", "op-4", "cannot change"},
		{"lc-2", "web", "active", "op-5", ""},
	} {
		if _, err := l.RecordLifecycle(ctx, "alpha", step.life, step.app, step.state, step.operation); step.refusal != "" {
			refused(t, err, step.refusal)
		} else if err != nil {
			t.Error(err)
		}
	}
	want := map[string]string{"lc-1": "web:archived", "lc-2": "web:active"}
	if found := ok[map[string]string](t)(s.open(remote).Register(ctx, "alpha")); !reflect.DeepEqual(found, want) {
		t.Errorf("the register is %v", found)
	}
	if found := ok[map[string]string](t)(l.Register(ctx, "beta")); len(found) != 0 {
		t.Errorf("another tenant has %v", found)
	}
}

func TestARevokedImageStaysRevoked(t *testing.T) {
	s := newStore(t)
	remote := s.create("remote.git", "lab")
	l := s.open(remote)
	good, bad, unseen := strings.Repeat("1", 64), strings.Repeat("2", 64), strings.Repeat("3", 64)
	for _, step := range []struct{ digest, state, key, value string }{{good, "approved", "signer", "release-key"}, {bad, "approved", "signer", "release-key"},
		{bad, "revoked", "reason", "CVE"}, {unseen, "revoked", "reason", "known bad build"}} {
		ok[string](t)(l.RecordImage(ctx, step.digest, step.state, map[string]any{step.key: step.value}))
	}
	for _, digest := range []string{bad, unseen} {
		_, err := l.RecordImage(ctx, digest, "approved", map[string]any{"signer": "release-key"})
		refused(t, err, "cannot change")
	}
	want := map[string]string{good: "approved", bad: "revoked", unseen: "revoked"}
	rebuilt := s.open(remote)
	if found := ok[map[string]string](t)(rebuilt.ImageDecisions(ctx)); !reflect.DeepEqual(found, want) {
		t.Errorf("the list is %v", found)
	}
	for digest, state := range want {
		if found := ok[string](t)(rebuilt.Image(ctx, digest)); found != state {
			t.Errorf("%.4s is %s", digest, found)
		}
	}
}

func TestAMergeRecordWithAMissingFieldIsRefused(t *testing.T) {
	s := newStore(t)
	l := s.open(s.create("remote.git", "lab"))
	record := reflect.TypeFor[Merge]()
	may := map[string]bool{"BaseRelease": true, "SpecFingerprint": true, "ImageDigests": true} // a create has no base, and an archive no spec
	for i := range record.NumField() {
		m := merge("1")
		reflect.ValueOf(&m).Elem().Field(i).SetZero()
		name := record.Field(i).Name
		if _, err := l.RecordMerge(ctx, "alpha", m); !may[name] {
			refused(t, err, "needs")
		}
	}
	if found := ok[bool](t)(l.HasMerge(ctx, "alpha", "op-1")); !found { // one of the three was the first to come
		t.Error("a record without a base release was refused")
	}
}

func TestTheRecoveryPointIsTheFirstGapInAnyStore(t *testing.T) {
	at := func(seconds int64) time.Time { return time.Unix(seconds, 0) }
	set := func(names ...string) map[string]bool {
		out := map[string]bool{}
		for _, name := range names {
			out[name] = true
		}
		return out
	}
	merges := []Merged{{at(100), "m1", []string{"d1"}}, {at(200), "m2", []string{"d2"}}, {at(300), "m3", []string{"d1"}}}
	every, images := set("m1", "m2", "m3"), set("d1", "d2")
	for _, c := range []struct {
		what                          string
		mirrored, recorded, artifacts map[string]bool
		want                          int64
	}{
		{"only the journal lags", every, every, images, 940},
		{"review evidence is missing", every, set("m1", "m2"), images, 300},
		{"an image is missing", every, every, set("d1"), 200},
		{"a commit is missing", set("m2", "m3"), every, images, 100},
	} {
		if got := RecoveryPoint(at(1000), at(940), merges, c.mirrored, c.recorded, c.artifacts); !got.Equal(at(c.want)) {
			t.Errorf("%s: %d", c.what, got.Unix())
		}
	}
	if got := RecoveryPoint(at(250), at(940), merges, every, set("m1", "m2"), images); !got.Equal(at(250)) {
		t.Errorf("a gap after the cutoff counts: %d", got.Unix())
	}
}

func TestARecoveryFindsEveryMergeAndEveryTenant(t *testing.T) {
	s := newStore(t)
	l := s.open(s.create("remote.git", "lab"))
	if names := ok[[]string](t)(l.Tenants(ctx)); len(names) != 0 {
		t.Errorf("a new ledger knows %v", names)
	}
	first, second, other := merge("1"), merge("2"), merge("3")
	ok[string](t)(l.RecordMerge(ctx, "team", first))
	ok[string](t)(l.RecordMerge(ctx, "team", second))
	ok[string](t)(l.RecordMerge(ctx, "team-2", other)) // a name that begins like the first
	ok[string](t)(l.RecordLifecycle(ctx, "new", "lc-9", "web", "active", "op-9"))
	if names := ok[[]string](t)(l.Tenants(ctx)); !slices.Equal(names, []string{"new", "team", "team-2"}) {
		t.Errorf("the ledger knows %v", names)
	}
	for tenant, want := range map[string]map[string]Merge{"team": {"m1": first, "m2": second}, "team-2": {"m3": other}, "new": {}, "nobody": {}} {
		if found := ok[map[string]Merge](t)(l.Merges(ctx, tenant)); !reflect.DeepEqual(found, want) {
			t.Errorf("%s has %v and not %v", tenant, found, want)
		}
	}
	if _, err := l.As("operator").AdvanceEpoch(ctx, ok[string](t)(l.Epoch(ctx)), "a disk failed"); err != nil {
		t.Fatal(err)
	}
	if who := s.sh("git -C " + s.path("remote.git") + " log -2 --format=%an main"); who != "operator\nmerge-service" {
		t.Errorf("the history names %q", who)
	}
}

func TestALostLedgerComesBackFromAnotherCopy(t *testing.T) {
	s := newStore(t)
	remote, local := s.create("remote.git", "lab"), filepath.Join(t.TempDir(), "copy.git")
	s.sh("cp -R " + s.path("remote.git") + " " + s.path("old.git"))
	l := ok[*Ledger](t)(Open(ctx, local, remote, "lab"))
	head := ok[string](t)(l.RecordMerge(ctx, "team", merge("1")))
	if err := CreateStore(ctx, s.address("empty.git")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"old.git", "empty.git", "remote.git"} { // the last one has it already
		if err := Forward(ctx, local, s.address(name)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if found := s.sh("git -C " + s.path(name) + " rev-parse main"); found != head {
			t.Errorf("%s has %s and not %s", name, found, head)
		}
	}
	other := s.create("other.git", "lab") // the same environment, and another history
	if err := Forward(ctx, local, other); err == nil {
		t.Error("a ledger with another history was replaced")
	}
}

func TestTheMirrorOfATenant(t *testing.T) {
	s := newStore(t)
	address := s.address("team.git")
	repo := ok[git.Repository](t)(git.Init(ctx, filepath.Join(t.TempDir(), "team.git")))
	if _, err := Mirrored(ctx, repo, address); err == nil {
		t.Error("a mirror that does not exist looks like an empty one")
	}
	if err := CreateStore(ctx, address); err != nil {
		t.Fatal(err)
	}
	if main := ok[string](t)(Mirrored(ctx, repo, address)); main != "" {
		t.Errorf("an empty mirror has %s", main)
	}
	tree := ok[string](t)(repo.Git(ctx, "hash-object", "-w", "-t", "tree", os.DevNull))
	commit := ok[string](t)(repo.Commit(ctx, tree, nil, "Start\n", "somebody", 1))
	if err := Mirror(ctx, repo, commit, address); err != nil {
		t.Fatal(err)
	}
	again := ok[git.Repository](t)(git.Init(ctx, filepath.Join(t.TempDir(), "again.git")))
	if main := ok[string](t)(Mirrored(ctx, again, address)); main != commit || !again.Has(ctx, commit) {
		t.Errorf("the mirror has %s and not %s", main, commit)
	}
}

func TestTheFilesLookLikeThoseOfTheReference(t *testing.T) {
	s := newStore(t)
	l, digest := s.open(s.create("remote.git", "lab")), strings.Repeat("4", 64)
	ok[string](t)(l.RecordImage(ctx, digest, "approved", map[string]any{"signer": "release-key <&>"}))
	m := merge("1")
	m.BaseRelease, m.SpecFingerprint = nil, nil
	ok[string](t)(l.RecordMerge(ctx, "alpha", m))
	// json.dumps(record, indent=1, sort_keys=True) + "\n"
	for file, want := range map[string]string{
		"images/" + digest + ".json": "{\n \"signer\": \"release-key <&>\",\n \"state\": \"approved\"\n}",
		"merges/alpha/op-1.json": "{\n \"accepted_at\": \"2026-12-22T20:00:00Z\",\n \"app\": \"web\",\n \"base_release\": null,\n \"idempotency_key\": \"k\",\n" +
			" \"image_digests\": [\n  \"d\"\n ],\n \"intent_hash\": \"00\",\n \"lifecycle\": \"lc-1\",\n \"merge_commit\": \"m1\",\n \"merge_tree\": \"t\",\n" +
			" \"merged_at\": \"2026-12-22T20:00:00Z\",\n \"operation\": \"op-1\",\n \"policy_version\": \"p\",\n \"recovery_epoch\": \"1-a\",\n \"requester\": \"r\",\n" +
			" \"reviewed_head\": \"h\",\n \"reviewer\": \"v\",\n \"spec_fingerprint\": null,\n \"type\": \"create\"\n}",
	} {
		if got := s.sh("git -C " + s.path("remote.git") + " show main:" + file); got != want {
			t.Errorf("%s is\n%s", file, got)
		}
	}
	if got := s.sh("git -C " + s.path("remote.git") + " log --format='%an %s' main"); !strings.Contains(got, "merge-service Image 444444444444 is approved") {
		t.Errorf("got %s", got)
	}
}
