package remote_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"sanad.internal/internal/git"
	"sanad.internal/internal/ledger"
	"sanad.internal/internal/remote"
)

// The recovery store of these tests has a home folder and an authorized_keys of its own. They are
// in a temporary folder here, or in a new one on the computer that SSH reaches:
//
//	RECOVERY_STORE=you@computer go test -count=1 ./internal/remote
//
// Only sshd is missing, and testdata/bin/ssh does its part. tests/m3/m3_06_recovery_key.py shows
// that the real one does the same with the real key.
//
// On another computer, the platform's real store has the same names, one folder further up. So
// whatever could do damage there is tried only inside of the store that a test has made, and no
// request deletes something that exists.

const at = "store.example"

var ctx = context.Background()

func TestMain(m *testing.M) {
	os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	os.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	programs, err := filepath.Abs("testdata/bin")
	if err != nil {
		panic(err)
	}
	os.Setenv("PATH", programs+":"+os.Getenv("PATH"))
	os.Exit(m.Run())
}

// store is what the operator has prepared: a ledger, the copy of one tenant's repository, and a
// key for the platform. Beside them is a second store, which this key must not reach.
type store struct {
	*testing.T
	login remote.Login
}

const (
	owner    = "ssh-ed25519 AAAAthe-key-of-the-owner owner@laptop"
	neighbor = `restrict,command="/bin/sh .ssh/sanad-recovery-gate.sh 'sanad-recovery/other'" ssh-ed25519 AAAAanother-platform sanad-platform:sanad-recovery/other`
)

func newStore(t *testing.T) store {
	t.Helper()
	s := store{t, remote.Login(filepath.Join(t.TempDir(), "login"))}
	home, host := t.TempDir(), os.Getenv("RECOVERY_STORE")
	if host != "" {
		home = "sanad-recovery/test-gate-" + strings.ToLower(rand.Text())
		words := append(slices.Clone(remote.Options), host)
		if out, err := exec.Command("/usr/bin/ssh", append(words, "mkdir -p "+home)...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		t.Cleanup(func() {
			if !t.Failed() { // what a failed test leaves there can be looked at
				exec.Command("/usr/bin/ssh", append(words, "rm -rf -- "+home)...).Run()
			}
		})
	}
	t.Setenv("STORE_HOST", host)
	t.Setenv("STORE_HOME", home)
	t.Setenv("GIT_SSH_COMMAND", "") // whoever prepares the store has a shell there
	s.sh("mkdir -m 700 .ssh && printf '%s' " + quote("# who may sign in\n"+owner+"\n\n"+neighbor) + " >.ssh/authorized_keys")
	for _, name := range []string{"lab", "other"} {
		if err := ledger.Create(ctx, at+":sanad-recovery/"+name+"/ledger.git", "lab"); err != nil {
			t.Fatal(err)
		}
		if err := ledger.CreateStore(ctx, at+":sanad-recovery/"+name+"/mirrors/team-alpha.git"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.login.Install(ctx, remote.Folder{Host: at, Path: "sanad-recovery/lab"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_SSH_COMMAND", s.login.Git()) // from now on, Git has the platform's key
	return s
}

func quote(text string) string { return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'" }

// sh runs a command there with the operator's key.
func (s store) sh(script string) string {
	s.Helper()
	out, err := exec.Command("ssh", at, script).CombinedOutput()
	if err != nil {
		s.Fatalf("%s: %v: %s", script, err, out)
	}
	return strings.TrimSpace(string(out))
}

// ask sends a request with the platform's key, exactly as it is.
func (s store) ask(input io.Reader, request ...string) (string, error) {
	words := append(s.login.SSH(), at)
	cmd := exec.Command(words[0], append(words[1:], request...)...)
	var out, problems strings.Builder
	cmd.Stdin, cmd.Stdout, cmd.Stderr = input, &out, &problems
	err := cmd.Run()
	if err != nil {
		err = fmt.Errorf("%w: %s", err, problems.String())
	}
	return out.String(), err
}

// everything names each file there with its content, so nothing can change unnoticed.
func (s store) everything() string {
	return s.sh("find . -type f -o -type l | sort | while read -r f; do echo \"$f $(cksum <\"$f\")\"; done")
}

func (s store) images() remote.Folder {
	return remote.Folder{Host: at, Path: "sanad-recovery/lab/images", Login: s.login}
}

var merge = ledger.Merge{Operation: "op-1", Type: "create", App: "web", Lifecycle: "lc-1", Requester: "r", Reviewer: "v", RecoveryEpoch: "1-a",
	IdempotencyKey: "k", IntentHash: "00", SpecFingerprint: new("v1:1"), ReviewedHead: "h", MergeCommit: "m", MergeTree: "t", PolicyVersion: "p",
	ImageDigests: []string{strings.Repeat("1", 64)}, AcceptedAt: time.Unix(1, 0).UTC(), MergedAt: time.Unix(2, 0).UTC()}

func must[T any](t testing.TB) func(T, error) T {
	return func(value T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

func TestEverybodyElseGetsInAsBefore(t *testing.T) {
	s := newStore(t)
	lines := func() []string { return strings.Split(s.sh("cat .ssh/authorized_keys"), "\n") }
	found := lines()
	if want := []string{"# who may sign in", owner, "", neighbor}; len(found) != 5 || !slices.Equal(found[:4], want) {
		t.Fatalf("authorized_keys has %q", found)
	}
	folder := remote.Folder{Host: at, Path: "sanad-recovery/lab"}
	before := s.everything()
	if changed := must[string](t)(s.login.Install(ctx, folder)); changed != "" || s.everything() != before {
		t.Errorf("the second time it has changed %q", changed)
	}
	// A new key takes the place of the old one, for example after a loss of lab/secrets.
	next := remote.Login(filepath.Join(t.TempDir(), "login"))
	if changed := must[string](t)(next.Install(ctx, folder)); changed != "one line in .ssh/authorized_keys" {
		t.Errorf("with a new key it has changed %q", changed)
	}
	if now := lines(); len(now) != 5 || !slices.Equal(now[:4], found[:4]) || now[4] == found[4] {
		t.Errorf("authorized_keys has %q", now)
	}
	if _, err := s.images().Ask(ctx, nil, "image-list"); err == nil {
		t.Error("the old key still gets in")
	}
	about := must[os.FileInfo](t)(os.Stat(filepath.Join(string(next), "key")))
	if about.Mode().Perm() != 0o600 {
		t.Errorf("the key has the mode %v", about.Mode())
	}
	if mode := s.sh("ls -l .ssh/authorized_keys .ssh/sanad-recovery-gate.sh | cut -c1-10"); mode != "-rw-------\n-rw-------" {
		t.Errorf("the files there have the modes %s", mode)
	}
}

func TestAScriptThatArrivesInPartIsNotInstalled(t *testing.T) {
	s := newStore(t)
	before := s.everything()
	script := string(must[[]byte](t)(os.ReadFile("install.sh")))
	folder := remote.Folder{Host: at, Path: "sanad-recovery/lab"}
	if _, err := folder.Run(ctx, strings.NewReader("#!/bin/sh\nexec"), "key='ssh-ed25519 AAAAx' size=4000\n"+script); err == nil {
		t.Error("half a script counts")
	}
	s.sh("rm -f .ssh/sanad-recovery-gate.sh.new")
	if s.everything() != before {
		t.Error("something else has changed")
	}
}

// Everything that the merge service does on the store, with the code that it uses for it.
func TestThePlatformsKeyIsEnoughForTheMergeService(t *testing.T) {
	s := newStore(t)
	l := must[*ledger.Ledger](t)(ledger.Open(ctx, filepath.Join(t.TempDir(), "copy.git"), at+":sanad-recovery/lab/ledger.git", "lab"))
	good, bad := strings.Repeat("1", 64), strings.Repeat("2", 64)
	for _, state := range []string{"active", "retired", "archived"} {
		must[string](t)(l.RecordLifecycle(ctx, "team-alpha", "lc-1", "web", state, "op-"+state))
	}
	must[string](t)(l.RecordImage(ctx, good, "approved", map[string]any{"signer": "release.pub", "builder": "https://b.example/state"}))
	must[string](t)(l.RecordImage(ctx, good, "revoked", map[string]any{"reason": "\"state\": \"approved\"\n \"state\": \"approved\","}))
	must[string](t)(l.RecordImage(ctx, bad, "revoked", map[string]any{"reason": "a known bad build"}))
	head := must[string](t)(l.RecordMerge(ctx, "team-alpha", merge))
	if there := s.sh("git -C sanad-recovery/lab/ledger.git rev-parse main"); there != head {
		t.Errorf("the store has %s, not %s", there, head)
	}

	repo := must[git.Repository](t)(git.Init(ctx, filepath.Join(t.TempDir(), "apps.git")))
	tree := must[string](t)(repo.Git(ctx, "hash-object", "-w", "-t", "tree", os.DevNull))
	first := must[string](t)(repo.Commit(ctx, tree, nil, "One\n", "merge-service", 1))
	second := must[string](t)(repo.Commit(ctx, tree, []string{first}, "Two\n", "merge-service", 2))
	mirror := at + ":sanad-recovery/lab/mirrors/team-alpha.git"
	for _, commit := range []string{first, second, second} {
		if err := ledger.Mirror(ctx, repo, commit, mirror); err != nil {
			t.Error(err)
		}
	}
	if err := ledger.Mirror(ctx, repo, first, mirror); err == nil {
		t.Error("the copy of a repository has gone back")
	}
	if there := s.sh("git -C sanad-recovery/lab/mirrors/team-alpha.git rev-parse main"); there != second {
		t.Errorf("the copy of the repository is at %s, not at %s", there, second)
	}
}

// The real ssh says what it makes of the words. The key is missing here, and even then it must
// not try another one.
func TestTheUsersOwnLoginIsNotUsed(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "with a space")
	words := append(remote.Login(folder).SSH(), "-G", at)
	out, err := exec.Command("/usr/bin/ssh", words[1:]...).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	said := strings.Split(string(out), "\n")
	for _, want := range []string{"identityfile " + folder + "/key", "identitiesonly yes", "identityagent none", "batchmode yes",
		"userknownhostsfile " + folder + "/known_hosts", "globalknownhostsfile /dev/null", "stricthostkeychecking true"} {
		if !slices.Contains(said, want) {
			t.Errorf("%q is missing", want)
		}
	}
	if files := strings.Count(string(out), "\nidentityfile "); files != 1 {
		t.Errorf("it would try %d keys", files)
	}
}

func TestEveryOtherRequestIsRefused(t *testing.T) {
	s := newStore(t)
	s.sh("touch marker && mkdir -p sanad-recovery/lab/images && echo '{}' >sanad-recovery/lab/images/" + strings.Repeat("a", 64) + ".json")
	before := s.everything()
	digest := strings.Repeat("a", 64)
	for _, request := range []string{
		"", " ", "sh", "/bin/sh -i", "id", "touch marker2", "rm nobody", "wc -c .ssh/authorized_keys", "env",
		"scp -t .", "/usr/libexec/sftp-server", "internal-sftp", "rsync --server . .", "git --version",
		"git-upload-pack 'sanad-recovery/lab/mirrors/team-alpha.git'", // the merge service only writes there
		"git-upload-pack 'sanad-recovery/other/ledger.git'", "git-receive-pack 'sanad-recovery/other/ledger.git'",
		"git-receive-pack 'sanad-recovery/other/mirrors/team-alpha.git'",
		"git-upload-pack 'sanad-recovery/lab/../other/ledger.git'", "git-receive-pack 'sanad-recovery/lab/mirrors/../../other/ledger.git'",
		"git-receive-pack 'sanad-recovery/lab/mirrors/../ledger.git'", "git-receive-pack 'sanad-recovery/lab/mirrors/team-alpha.git/../../ledger.git'",
		"git-receive-pack 'sanad-recovery/lab/mirrors/.git'", "git-receive-pack 'sanad-recovery/lab/mirrors/TEAM-ALPHA.git'",
		"git-receive-pack 'sanad-recovery/lab/mirrors/new.git'", "git-receive-pack 'sanad-recovery/lab/new.git'", // only the operator creates one
		"git-receive-pack '/etc'", "git-receive-pack '~/sanad-recovery/lab/ledger.git'", "git-receive-pack sanad-recovery/lab/ledger.git",
		"git receive-pack 'sanad-recovery/lab/ledger.git'", "git-receive-pack  'sanad-recovery/lab/ledger.git'",
		"git-upload-archive 'sanad-recovery/lab/ledger.git'", "git-shell -c id",
		"git-upload-pack 'sanad-recovery/lab/ledger.git'; touch marker2", "git-upload-pack 'sanad-recovery/lab/ledger.git'\ntouch marker2",
		"git-upload-pack 'sanad-recovery/lab/ledger.git' && touch marker2", "git-upload-pack 'sanad-recovery/lab/ledger.git' | touch marker2",
		"git-receive-pack 'sanad-recovery/lab/mirrors/$(touch marker2).git'", "git-receive-pack 'sanad-recovery/lab/mirrors/`touch marker2`.git'",
		"git-receive-pack 'sanad-recovery/lab/mirrors/x'; touch marker2 '.git'", "git-receive-pack 'sanad-recovery/lab/mirrors/x\ntouch marker2\n.git'",
		"git-receive-pack 'sanad-recovery/lab/mirrors/*.git'", "git-receive-pack 'sanad-recovery/lab/mirrors/team-alph?.git'",
		"$(touch marker2)", "`touch marker2`", "touch marker2 #", "*",
		"image-list", "image-list 'sanad-recovery/other/images'", "image-list 'sanad-recovery/lab'", "image-list 'sanad-recovery/lab/images' x",
		"image-list 'sanad-recovery/lab/images'; id", "image-files '.ssh'",
		"image-add 'sanad-recovery/lab/images'", "image-add 'sanad-recovery/lab/images' ", "image-add 'sanad-recovery/lab/images' x",
		"image-add 'sanad-recovery/lab/images' ../../../.ssh/authorized_keys", "image-add 'sanad-recovery/lab/images' " + digest[1:],
		"image-add 'sanad-recovery/lab/images' " + digest + "a", "image-add 'sanad-recovery/lab/images' " + strings.ToUpper(digest),
		"image-add 'sanad-recovery/lab/images' " + digest + ";id", "image-add 'sanad-recovery/lab/images' " + digest + "\nid",
		"image-add 'sanad-recovery/other/images' " + digest, "image-remove 'sanad-recovery/lab/images' " + digest,
	} {
		if out, err := s.ask(strings.NewReader("touch marker2\n"), request); err == nil || out != "" || !strings.Contains(err.Error(), "this key cannot do that") {
			t.Errorf("%q: %v, and the answer is %q", request, err, out)
		}
	}
	// Names for files also come from outside.
	for _, name := range []string{"../../../.ssh/authorized_keys", ".ssh", "-x", digest + "/", digest + ".json/", "$(touch marker2)", "x" + digest[1:]} {
		if out, err := s.ask(strings.NewReader(name+"\n"), "image-files 'sanad-recovery/lab/images'"); err == nil || out != "" {
			t.Errorf("the file %q: %v, and the answer is %q", name, err, out)
		}
	}
	if after := s.everything(); after != before {
		t.Errorf("before:\n%s\nafter:\n%s", before, after)
	}
}

// forger is somebody who has got hold of the platform's key.
type forger struct {
	store
	repo    git.Repository
	address string
	folder  string // the same place, for somebody with a shell there
}

func (s store) forger(name string) forger {
	s.Helper()
	repo := must[git.Repository](s)(git.Init(ctx, filepath.Join(s.TempDir(), "forger.git")))
	return forger{s, repo, at + ":sanad-recovery/lab/" + name, "sanad-recovery/lab/" + name}
}

func (f forger) commit(tree string, parents ...string) string {
	f.Helper()
	return must[string](f)(f.repo.Commit(ctx, tree, parents, "Forged\n", "merge-service", 1))
}

func (f forger) push(what, ref string) error {
	_, err := f.repo.Git(ctx, "push", "-q", "--force", f.address, what+":"+ref)
	return err
}

// refused pushes something, and then main and everything else there must be as before.
func (f forger) refused(name, head, what, ref string) {
	f.Helper()
	if err := f.push(what, ref); err == nil {
		f.Errorf("%s: accepted", name)
	}
	if now := f.sh("git -C " + f.folder + " for-each-ref --format='%(objectname) %(refname)'"); now != head+" refs/heads/main" {
		f.Fatalf("%s: the store has now %s", name, now)
	}
}

// detours tries every way that is known to bring main back to an older commit, or to put
// something beside it.
func (f forger) detours(head, old string) {
	f.Helper()
	oldTree, tree := must[string](f)(f.repo.Tree(ctx, old)), must[string](f)(f.repo.Tree(ctx, head))
	alone, successor := f.commit(oldTree), f.commit(oldTree, head)
	f.refused("an old state", head, old, "refs/heads/main")
	f.refused("another history", head, alone, "refs/heads/main")
	f.refused("another history that ends the same", head, f.commit(tree), "refs/heads/main")
	f.refused("no main at all", head, "", "refs/heads/main")
	f.refused("a replacement", head, successor, "refs/replace/"+alone)
	f.refused("another history, after the replacement", head, alone, "refs/heads/main")
	f.refused("main in capital letters", head, old, "refs/heads/MAIN") // the same file on a disk that ignores the case
	f.refused("another branch", head, head, "refs/heads/other")
	f.refused("a branch below main", head, head, "refs/heads/main/x")
	f.refused("a tag", head, head, "refs/tags/v1")
	f.refused("HEAD", head, old, "HEAD")
}

// Somebody has restored both repositories by hand, without the rules that they should have.
const withoutRules = "git -C sanad-recovery/lab/ledger.git config --remove-section receive && git -C sanad-recovery/lab/mirrors/team-alpha.git config --remove-section receive"

func TestThePlatformsKeyCannotRewriteTheCopyOfARepository(t *testing.T) {
	s := newStore(t)
	s.sh(withoutRules)
	f := s.forger("mirrors/team-alpha.git")
	tree := must[string](t)(f.repo.Git(ctx, "hash-object", "-w", "-t", "tree", os.DevNull))
	first := f.commit(must[string](t)(f.repo.TreeWith(ctx, tree, "apps/web.yaml", must[string](t)(f.repo.Write(ctx, "one\n")))))
	second := f.commit(tree, first)
	for _, commit := range []string{first, second} { // here, files can come and go
		if err := f.push(commit, "refs/heads/main"); err != nil {
			t.Fatal(err)
		}
	}
	f.detours(second, first)
}

func TestThePlatformsKeyCannotRewriteTheLedger(t *testing.T) {
	s := newStore(t)
	s.sh(withoutRules)
	f := s.forger("ledger.git")
	repo := f.repo
	l := must[*ledger.Ledger](t)(ledger.Open(ctx, filepath.Join(t.TempDir(), "copy.git"), f.address, "lab"))
	image, other := strings.Repeat("1", 64), strings.Repeat("2", 64)
	must[string](t)(l.RecordImage(ctx, image, "approved", nil))
	old := must[string](t)(l.RecordImage(ctx, image, "revoked", map[string]any{"reason": "CVE"}))
	must[string](t)(l.RecordImage(ctx, other, "approved", nil))
	for _, state := range []string{"active", "retired"} {
		must[string](t)(l.RecordLifecycle(ctx, "team-alpha", "lc-1", "web", state, "op-1"))
	}
	head := must[string](t)(l.RecordMerge(ctx, "team-alpha", merge))

	must[string](t)(repo.Git(ctx, "fetch", "-q", f.address, "main:main"))
	f.detours(head, old)

	// All these commits follow main, as they should. They forge what is in it.
	write := func(text string) string { return must[string](t)(repo.Write(ctx, text)) }
	record := func(state string) string { return write("{\n \"state\": \"" + state + "\"\n}\n") }
	with := func(name, blob string) string { return must[string](t)(repo.TreeWith(ctx, head, name, blob)) }
	after := func(changes string) string { // the tree of main after changes that TreeWith does not make
		index := []string{"GIT_INDEX_FILE=" + filepath.Join(t.TempDir(), "index")}
		must[string](t)(repo.Run(ctx, "", index, "read-tree", head))
		must[string](t)(repo.Run(ctx, changes, index, "update-index", "--index-info"))
		return must[string](t)(repo.Run(ctx, "", index, "write-tree"))
	}
	added := "images/" + strings.Repeat("4", 64) + ".json"
	next := f.commit(with("images/"+strings.Repeat("3", 64)+".json", record("approved")), head)
	f.refused("a new record in another history", head, f.commit(must[string](t)(repo.Tree(ctx, next))), "refs/heads/main")
	for name, tree := range map[string]string{
		"without the newest records":     must[string](t)(repo.Tree(ctx, old)),
		"without any record":             must[string](t)(repo.Git(ctx, "hash-object", "-w", "-t", "tree", os.DevNull)),
		"without a change":               must[string](t)(repo.Tree(ctx, head)),
		"a revocation taken back":        with("images/"+image+".json", record("approved")),
		"a revocation with another text": with("images/"+image+".json", record("revoked")),
		"two states in one record":       with("images/"+image+".json", write("{\n \"state\": \"revoked\",\n \"state\": \"approved\"\n}\n")),
		"an approval without a state":    with("images/"+other+".json", write("{}\n")),
		"a removed app is active again":  with("lifecycles/team-alpha/lc-1.json", record("active")),
		"a merge that was another one":   with("merges/team-alpha/op-1.json", write("{}\n")),
		"another epoch":                  with("epoch.json", write("{\n \"epoch\": \"2-x\"\n}\n")),
		"another environment":            with("environment.json", write("{\n \"environment\": \"other\"\n}\n")),
		"a file that is no record":       with("README.md", write("x\n")),
		"a record that is a link":        after("120000 " + write("/etc/passwd") + "\t" + added + "\n"),
		"one record comes, another goes": after("100644 " + record("approved") + "\t" + added + "\n0 " + strings.Repeat("0", 40) + "\timages/" + image + ".json\n"),
		"a record with a name in quotes": with("images/\"ä.json", record("approved")),
	} {
		f.refused(name, head, f.commit(tree, head), "refs/heads/main")
	}
	if err := f.push(next, "refs/heads/main"); err != nil {
		t.Errorf("a new record has to be possible after all this: %v", err)
	}
	if err := f.push(f.commit(must[string](t)(repo.TreeWith(ctx, next, "images/"+other+".json", record("revoked"))), next), "refs/heads/main"); err != nil {
		t.Errorf("a revocation has to be possible after all this: %v", err)
	}
}

type entry struct {
	tar.Header
	content string
}

func archive(t *testing.T, entries ...entry) io.Reader {
	t.Helper()
	var out bytes.Buffer
	w := tar.NewWriter(&out)
	for _, e := range entries {
		e.Mode, e.Size = 0o600, int64(len(e.content))
		if err := w.WriteHeader(&e.Header); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, e.content); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return &out
}

func file(name, content string) entry { return entry{tar.Header{Name: name}, content} }

func part(content string) entry { return file(sum(content), content) }

func sum(content string) string {
	digest := sha256.Sum256([]byte(content))
	return hex.EncodeToString(digest[:])
}

func TestAnImageCanOnlyBeAdded(t *testing.T) {
	s := newStore(t)
	image, second := strings.Repeat("a", 64), strings.Repeat("b", 64)
	add := func(digest string, entries ...entry) error {
		_, err := s.images().Ask(ctx, archive(t, entries...), "image-add", digest)
		return err
	}
	files := func() string {
		return s.sh("cd sanad-recovery/lab/images && find . -type f -o -type l | sort | while read -r f; do echo \"$f $(cat \"$f\")\"; done")
	}
	index := file("index.json", "the index")
	if out, err := s.images().Ask(ctx, nil, "image-list"); err != nil || out != "" {
		t.Errorf("a store without images answers %q, %v", out, err)
	}
	if err := add(image, part("one"), part("two"), index); err != nil {
		t.Fatal(err)
	}
	want := files()
	if strings.Count(want, "\n") != 2 || !strings.Contains(want, "./"+image+".json the index") || !strings.Contains(want, "./blobs/sha256/"+sum("one")+" one") {
		t.Errorf("the store has\n%s", want)
	}
	before := s.everything()
	link := func(name, to string, kind byte) entry {
		return entry{tar.Header{Name: name, Typeflag: kind, Linkname: to}, ""}
	}
	for name, entries := range map[string][]entry{
		"no index":        {part("three")},
		"nothing":         {},
		"a wrong content": {file(sum("three"), "four"), index},
		// The archive waits in images/incoming/X, five folders below the home folder.
		"a path to another folder": {file("../../../../../.ssh/authorized_keys", "ssh-ed25519 AAAAmine"), index},
		"a path from the top":      {file("/tmp/x", "x"), index},
		"a folder":                 {file("blobs/sha256/"+sum("three"), "three"), index},
		"a file with another name": {file("oci-layout", "{}"), index},
		"a link in place of a part, and then something behind it": {link(sum("three"), "../../../../.ssh", tar.TypeSymlink), file(sum("three")+"/authorized_keys", "x"), index},
		"a link as a part":  {link(sum("three"), "../../../../.ssh/authorized_keys", tar.TypeSymlink), index},
		"a hard link":       {link(sum("three"), "../../ledger.git/config", tar.TypeLink), index},
		"a part in capital": {file(strings.ToUpper(sum("three")), "three"), index},
	} {
		if err := add(second, entries...); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if now := s.everything(); now != before {
			t.Fatalf("%s: there is now\n%s", name, now)
		}
	}
	if _, err := s.images().Ask(ctx, strings.NewReader("no archive"), "image-add", second); err == nil || files() != want {
		t.Errorf("something that is no archive was accepted: %v", err)
	}
	// Neither a second index nor a second part takes the place of the first one.
	if err := add(image, part("one"), file("index.json", "another index")); err != nil {
		t.Errorf("a copy that is there already is no error: %v", err)
	}
	if now := files(); now != want {
		t.Errorf("a copy was replaced, and the store has now\n%s", now)
	}
	// A power cut can leave a part without its content. It is sent and stored again.
	s.sh("cd sanad-recovery/lab/images/blobs/sha256 && : >" + sum("two"))
	ask := sum("one") + "\n" + sum("two") + "\n" + sum("three") + "\n" + image + ".json\n" + second + ".json\n"
	if there := must[string](t)(s.images().Ask(ctx, strings.NewReader(ask), "image-files")); there != sum("one")+"\n"+image+".json" {
		t.Errorf("these files are good: %s", there)
	}
	if err := add(second, part("two"), index); err != nil {
		t.Error(err)
	}
	if now, wanted := files(), "./"+second+".json the index\n"; strings.Replace(now, wanted, "", 1) != want {
		t.Errorf("the store has now\n%s", now)
	}
	if there := must[string](t)(s.images().Ask(ctx, nil, "image-list")); strings.Count(there, ".json") != 2 {
		t.Errorf("the list has %s", there)
	}
}
