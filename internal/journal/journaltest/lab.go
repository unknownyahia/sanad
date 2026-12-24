// Package journaltest gives a test an empty journal on the lab's PostgreSQL server.
//
// `make check-journal` names the server in JOURNAL_SERVER. Without it, the tests that need a
// journal are skipped, because no imitation has its rules.
package journaltest

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"sanad.internal/internal/journal"
)

// Epoch is the recovery epoch of every new journal.
const Epoch = "1-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// Lab is one journal, seen by every process with its own login.
type Lab struct {
	t                                                testing.TB
	Name                                             string // of the database
	API, GitWorker, MergeService, Observer, Operator *journal.Journal
	Owner                                            *pgx.Conn // may do everything, for example set the scene
}

// Root is the folder of this repository.
func Root(t testing.TB) string {
	t.Helper()
	folder, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for ; folder != "/"; folder = filepath.Dir(folder) {
		if _, err := os.Stat(filepath.Join(folder, "go.mod")); err == nil {
			return folder
		}
	}
	t.Fatal("this is not the repository")
	return ""
}

// Server is the address of the lab's database server, without a database name.
func Server(t testing.TB) string {
	t.Helper()
	server := os.Getenv("JOURNAL_SERVER")
	if server == "" {
		t.Skip("make check-journal runs this test on the lab's database server")
	}
	return server
}

// New makes a journal in a database of its own. The database is deleted after the test.
func New(t testing.TB) *Lab {
	t.Helper()
	server, secrets := Server(t), filepath.Join(Root(t), "lab", "secrets")
	ctx := context.Background() // the clean-up runs when the test's own context has ended
	password, err := os.ReadFile(filepath.Join(secrets, "database"))
	must(t, err)
	open := func(database string) *pgx.Conn {
		config, err := pgx.ParseConfig("postgres://postgres@" + server + "/" + database)
		must(t, err)
		config.Password = strings.TrimSpace(string(password))
		db, err := pgx.ConnectConfig(ctx, config)
		must(t, err)
		return db
	}
	root := open("postgres")
	lab := &Lab{t: t, Name: "test_" + strings.ToLower(rand.Text()[:12])}
	_, err = root.Exec(ctx, "CREATE DATABASE "+lab.Name)
	must(t, err)
	t.Cleanup(func() {
		if _, err := root.Exec(ctx, "DROP DATABASE "+lab.Name+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
		root.Close(ctx)
	})
	lab.Owner = open(lab.Name)
	t.Cleanup(func() { lab.Owner.Close(ctx) })
	_, err = journal.Migrate(ctx, lab.Owner)
	must(t, err)
	must(t, journal.SetLogins(ctx, root, filepath.Join(secrets, "journal"))) // on the shared database, whose lock all tests see
	lab.Exec(`INSERT INTO platform.platform_state (recovery_epoch, ledger_commit, write_mode) VALUES ($1, 'none', 'open')`, Epoch)
	for _, p := range []struct {
		process, actor string
		to             **journal.Journal
	}{{"api", "api", &lab.API}, {"git_worker", "git-worker", &lab.GitWorker}, {"merge_service", "merge-service", &lab.MergeService},
		{"observer", "status-observer", &lab.Observer}, {"operator", "operator", &lab.Operator}} {
		*p.to, err = journal.Open(ctx, lab.Address(p.process), filepath.Join(secrets, "journal", p.process), p.actor)
		must(t, err)
		t.Cleanup((*p.to).Close)
	}
	return lab
}

// Address is how a process reaches this journal.
func (l *Lab) Address(process string) string {
	return "postgres://" + journal.Login(process) + "@" + Server(l.t) + "/" + l.Name
}

// Exec changes the journal as its owner, for example to set the scene.
func (l *Lab) Exec(sql string, args ...any) {
	l.t.Helper()
	_, err := l.Owner.Exec(context.Background(), sql, args...)
	must(l.t, err)
}

// One reads a single value as the journal's owner.
func One[T any](l *Lab, sql string, args ...any) (value T) {
	l.t.Helper()
	must(l.t, l.Owner.QueryRow(context.Background(), sql, args...).Scan(&value))
	return value
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Tenant is a tenant with the developer dana, and with mona, who is a maintainer.
type Tenant struct {
	lab                   *Lab
	ID, Name, FirstCommit string
	Developer, Maintainer string // principals
	MaintainerAccount     int64  // in the forge
}

// Tenant adds a tenant whose onboarding is finished.
func (l *Lab) Tenant(name string) Tenant {
	l.t.Helper()
	out := Tenant{lab: l, Name: name, FirstCommit: strings.Repeat("f", 40)}
	out.ID = One[string](l, `INSERT INTO platform.tenants (name, namespace, repository, first_commit, status) VALUES ($1, $1, $1 || '/apps', $2, 'Active') RETURNING id::text`, name, out.FirstCommit)
	out.Developer, out.Maintainer = l.Person("dana"), l.Person("mona")
	out.MaintainerAccount = One[int64](l, `INSERT INTO platform.forge_accounts SELECT COALESCE(max(forge_user_id), 0) + 1, $1::uuid FROM platform.forge_accounts RETURNING forge_user_id`, out.Maintainer)
	out.Member(out.Developer, "developer")
	out.Member(out.Maintainer, "maintainer")
	return out
}

// Person adds somebody who can sign in, and returns their ID.
func (l *Lab) Person(name string) string {
	return One[string](l, `INSERT INTO platform.principals (issuer, subject, name) VALUES ('https://issuer.test', $1 || gen_random_uuid(), $1) RETURNING id::text`, name)
}

// Member gives a person a role.
func (t Tenant) Member(person, role string) {
	t.lab.Exec(`INSERT INTO platform.memberships VALUES ($1::uuid, $2::uuid, $3)`, t.ID, person, role)
}

// Spec is a small valid request in its normal form.
const Spec = `{"image": "localhost:5001/approved/fixture@sha256:1111111111111111111111111111111111111111111111111111111111111111", "port": 8080,
	"resources": {"requests": {"cpu": "10m", "memory": "16Mi"}, "limits": {"cpu": "100m", "memory": "32Mi"}},
	"scaling": {"mode": "fixed", "replicas": 2}, "health": {"readinessPath": "/ready", "livenessPath": "/health", "startupPath": "/health"},
	"disruption": {"minAvailable": 1}, "config": {"nonSecret": {}, "secretRefs": []}, "exposure": "internal"}`

// Request is a valid request of the developer.
func (t Tenant) Request(app, kind string) journal.Request {
	digest := sha256.Sum256([]byte(t.ID + app + kind + Spec))
	return journal.Request{Tenant: t.ID, App: app, Type: kind, Principal: t.Developer, Epoch: Epoch, Key: Key(time.Now()), Intent: digest[:],
		Spec: json.RawMessage(Spec), Fingerprint: fmt.Sprintf("v1:%x", digest), Policy: strings.Repeat("c", 40)}
}

// Key is a new UUIDv7 as a client makes one at that time.
func Key(at time.Time) string {
	random := make([]byte, 10)
	rand.Read(random)
	return fmt.Sprintf("%08x-%04x-7%03x-%04x-%x", at.UnixMilli()>>16, at.UnixMilli()&0xffff, (int(random[0])<<8|int(random[1]))&0xfff,
		(int(random[2])<<8|int(random[3]))&0x3fff|0x8000, random[4:10])
}
