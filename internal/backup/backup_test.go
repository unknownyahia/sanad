package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"sanad.internal/internal/remote"
)

// These tests show what the Keeper decides. Docker is a stand-in, and the store is a folder on this
// computer, with the script that answers on a real one.

const mine, other = "7520000000000000001", "7520000000000000002"

var ctx = context.Background()

func TestMain(m *testing.M) {
	programs, err := filepath.Abs("testdata/bin")
	if err != nil {
		panic(err)
	}
	os.Setenv("PATH", programs+":"+os.Getenv("PATH"))
	os.Exit(m.Run())
}

type lab struct {
	*testing.T
	*Keeper
	docker string // the folder of the stand-in
}

func newLab(t *testing.T) lab {
	t.Helper()
	folder := t.TempDir()
	l := lab{t, &Keeper{Store: remote.Folder{Path: folder + "/store/backups", Door: remote.Backups}, Log: folder + "/wal", Work: folder + "/work",
		Database: "db", Forge: "forge", Daily: 24 * time.Hour}, folder + "/docker"}
	for _, name := range []string{"store", "wal", "work", "docker"} {
		if err := os.Mkdir(filepath.Join(folder, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("DOCKER_STATE", l.docker)
	l.set("system", mine)
	l.set("start", "A/10000028 on timeline 1")
	l.set("running", "")
	return l
}

func (l lab) ok(err error) {
	l.Helper()
	if err != nil {
		l.Fatal(err)
	}
}

// set writes a file for the stand-in.
func (l lab) set(name, content string) {
	l.Helper()
	l.ok(os.WriteFile(filepath.Join(l.docker, name), []byte(content), 0o600))
}

func (l lab) unset(name string) { l.Helper(); l.ok(os.Remove(filepath.Join(l.docker, name))) }

func (l lab) calls(word string) (n int) {
	text, _ := os.ReadFile(filepath.Join(l.docker, "calls"))
	return strings.Count("\n"+string(text), "\n"+word)
}

func (l lab) runs() bool { _, err := os.Stat(filepath.Join(l.docker, "running")); return err == nil }

func pack2(t testing.TB, content []byte) []byte {
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	w.Write(content)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// finish is what the database does with a file of its log.
func (l lab) finish(system string, age time.Duration, files ...string) {
	l.Helper()
	for _, file := range files {
		content := make([]byte, 64)
		number, _ := strconv.ParseUint(system, 10, 64)
		binary.LittleEndian.PutUint64(content[24:], number)
		name := filepath.Join(l.Log, file+".gz")
		l.ok(os.WriteFile(name, pack2(l.T, append(content, file...)), 0o600))
		l.ok(os.Chtimes(name, time.Time{}, time.Now().Add(-age)))
	}
}

// has compares the names in the store, without the times of the daily copies.
func (l lab) has(want ...string) {
	l.Helper()
	there, err := ask(ctx, l.Store)
	l.ok(err)
	var found []string
	for name := range there {
		parts := strings.Split(name, ".")
		for i, part := range parts {
			if len(part) == len(form) && strings.HasSuffix(part, "Z") {
				parts[i] = "TIME"
			}
		}
		found = append(found, strings.Join(parts, "."))
	}
	slices.Sort(found)
	slices.Sort(want)
	if !slices.Equal(found, want) {
		l.Fatalf("the store has\n  %s\nand not\n  %s", strings.Join(found, "\n  "), strings.Join(want, "\n  "))
	}
}

func log(file string) string       { return "log." + mine + "." + file + ".gz" }
func database(start string) string { return "base." + mine + ".TIME." + start + ".tar.gz" }

const forge = "forge.TIME.tar.gz"

// figure reads a metric of this process. The second result says whether it exists.
func figure(t testing.TB, name, label string) (float64, bool) {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			if family.GetName() == name && (label == "" || metric.GetLabel()[0].GetValue() == label) {
				return metric.GetGauge().GetValue(), true
			}
		}
	}
	return 0, false
}

// announced reports whether the process says that it has stopped the forge.
func announced(t testing.TB) bool {
	t.Helper()
	still, _ := figure(t, "sanad_backup_stands_still", "forge")
	return still == 1
}

func ageOf(t testing.TB, name, label string) time.Duration {
	t.Helper()
	at, there := figure(t, name, label)
	if !there {
		t.Fatalf("there is no figure %s for %s", name, label)
	}
	return time.Since(time.Unix(int64(at), 0)).Round(time.Minute)
}

const before, first, second, third = "000000010000000A0000000F", "000000010000000A00000010", "000000010000000A00000011", "000000010000000A00000012"

func TestTheLogGoesToTheStore(t *testing.T) {
	l := newLab(t)
	l.finish(mine, time.Minute, before, first, second)
	l.ok(os.WriteFile(l.Log+"/"+third+".gz.part", nil, 0o600)) // the database is still writing this one
	l.ok(l.BringLog(ctx))
	l.has() // without a copy of the database, nobody could use the log

	l.ok(l.BringCopies(ctx))
	l.has(database(first), forge)
	l.ok(l.BringLog(ctx))
	l.has(database(first), forge, log(first), log(second))
	if age := ageOf(t, "sanad_backup_log_until_timestamp_seconds", "store"); age != 0 {
		t.Error(age)
	}

	// A restore begins a new timeline.
	l.finish(mine, 0, third, "00000002.history", "000000020000000A00000013")
	l.ok(l.BringLog(ctx))
	l.has(database(first), forge, log(first), log(second), log(third), log("00000002.history"), log("000000020000000A00000013"))
	if n, _ := figure(t, "sanad_backup_log_files_missing", ""); n != 0 {
		t.Error(n)
	}
}

func TestTheLogWaitsForAStoreThatIsAway(t *testing.T) {
	l := newLab(t)
	l.ok(l.BringCopies(ctx))
	l.finish(mine, 7*time.Minute, first)
	l.finish(mine, 6*time.Minute, second)
	l.ok(os.Chmod(l.Store.Path, 0o500))
	for range 2 {
		if err := l.BringLog(ctx); err == nil || !strings.Contains(err.Error(), "the recovery store") {
			t.Fatal(err)
		}
		if age := ageOf(t, "sanad_backup_log_until_timestamp_seconds", "store"); age != 7*time.Minute {
			t.Error(age)
		}
	}
	l.ok(os.Chmod(l.Store.Path, 0o700))
	l.ok(l.BringLog(ctx))
	l.has(database(first), forge, log(first), log(second))
	if age := ageOf(t, "sanad_backup_log_until_timestamp_seconds", "store"); age != 0 {
		t.Error(age)
	}

	// The database cannot finish a file.
	l.set("waits", strconv.FormatInt(time.Now().Add(-9*time.Minute).Unix(), 10))
	l.ok(l.BringCopies(ctx))
	if age := ageOf(t, "sanad_backup_log_until_timestamp_seconds", "database"); age != 9*time.Minute {
		t.Error(age)
	}
}

func TestAGapNeedsANewCopyOfTheDatabase(t *testing.T) {
	l := newLab(t)
	l.ok(l.BringCopies(ctx))
	l.finish(mine, time.Minute, first, second, third)
	l.ok(l.BringLog(ctx))
	for _, folder := range []string{l.Log + "/" + second + ".gz", l.Store.Path + "/" + log(second)} {
		l.ok(os.Remove(folder))
	}
	l.unsure()
	l.set("fail-pg_basebackup", "")
	for range 2 { // the second time, it waits
		l.BringCopies(ctx)
	}
	if n, _ := figure(t, "sanad_backup_log_files_missing", ""); n != 1 || l.calls("exec -e LC_ALL=C db pg_basebackup") != 2 {
		t.Fatalf("%v files are missing, and the database was asked %d times", n, l.calls("exec -e LC_ALL=C db pg_basebackup"))
	}
	l.unset("fail-pg_basebackup")
	l.set("start", "A/13000028 on timeline 1")
	l.failed["journal"] = time.Now().Add(-patience)
	time.Sleep(time.Second) // two copies cannot have the same name
	l.ok(l.BringCopies(ctx))
	if n, _ := figure(t, "sanad_backup_log_files_missing", ""); n != 0 {
		t.Fatal(n)
	}
	l.has(database(first), database("000000010000000A00000013"), forge, log(first), log(third))
}

func TestTheCopiesAreMadeOnceADay(t *testing.T) {
	l := newLab(t)
	for range 3 {
		l.ok(l.BringCopies(ctx))
	}
	l.has(database(first), forge)
	if n := l.calls("stop"); n != 1 {
		t.Fatalf("the forge was stopped %d times", n)
	}
	// They are a day old.
	yesterday := time.Now().Add(-25 * time.Hour).UTC().Format(form)
	l.ok(os.RemoveAll(l.Store.Path))
	l.ok(os.Mkdir(l.Store.Path, 0o700))
	for _, name := range []string{database(first), forge} {
		l.ok(os.WriteFile(l.Store.Path+"/"+strings.Replace(name, "TIME", yesterday, 1), []byte("x"), 0o600))
	}
	l.unsure()
	l.set("fail-psql", "")
	if err := l.BringCopies(ctx); err == nil || !strings.Contains(err.Error(), "psql has failed") {
		t.Fatal(err)
	}
	l.has(database(first), forge, forge) // the forge does not wait for the database
	if age := ageOf(t, "sanad_backup_newest_timestamp_seconds", "journal"); age != 25*time.Hour {
		t.Error(age)
	}
	l.unset("fail-psql")
	l.ok(l.BringCopies(ctx))
	l.has(database(first), database(first), forge, forge)

	// Somebody has replaced the database, and it begins from the start.
	l.set("system", other)
	l.set("start", "0/3000028 on timeline 1")
	l.ok(l.BringCopies(ctx))
	l.has(database(first), database(first), "base."+other+".TIME.000000010000000000000003.tar.gz", forge, forge)
}

func TestTheForgeIsStartedAgain(t *testing.T) {
	for _, step := range []string{"tar", "stop", ""} {
		l := newLab(t)
		if step != "" {
			l.set("fail-"+step, "")
		}
		err := l.BringCopies(ctx)
		if (err == nil) != (step == "") || !l.runs() {
			t.Errorf("%q fails: %v, and the forge runs: %v", step, err, l.runs())
		}
		if _, err := os.Stat(l.stopped()); err == nil || announced(t) {
			t.Errorf("%q fails: the mark is still there", step)
		}
		if step == "" {
			content, err := os.ReadFile(l.Store.Path + "/" + only(t, l.Store.Path, "forge."))
			l.ok(err)
			if text := unpack(t, content); text != "a whole forge\n" {
				t.Errorf("%q", text)
			}
		}
	}

	// While the forge stands still, this process says so, and nobody gets an alarm.
	l := newLab(t)
	l.set("hold-tar", "")
	done := make(chan error)
	go func() { done <- l.BringCopies(ctx) }()
	for began := time.Now(); l.runs() || !announced(t); time.Sleep(5 * time.Millisecond) {
		if time.Since(began) > 10*time.Second {
			t.Error("the forge stands still, and nobody is told")
			break
		}
	}
	l.unset("hold-tar")
	l.ok(<-done)

	// The process ends in the middle, or Docker does not answer. The next one starts the forge.
	l = newLab(t)
	l.set("fail-start", "")
	if err := l.BringCopies(ctx); err == nil || l.runs() || announced(t) {
		t.Fatal(err)
	}
	if err := l.Once(ctx); err == nil || l.calls("stop") != 1 {
		t.Fatalf("%v, and it was stopped %d times", err, l.calls("stop"))
	}
	l.unset("fail-start")
	l.ok(l.start(ctx))
	if !l.runs() {
		t.Fatal("the forge stands still")
	}
	l.ok(l.start(ctx)) // with nothing to do

	// If somebody else has stopped it, it stays as it is.
	l = newLab(t)
	l.unset("running")
	l.ok(l.BringCopies(ctx))
	if l.runs() || l.calls("start") != 0 {
		t.Fatal("somebody had stopped the forge, and now it runs")
	}
}

func TestOnlyOneProcessMakesTheDailyCopies(t *testing.T) {
	l := newLab(t)
	l.ok(l.alone(func() error {
		second := &Keeper{Store: l.Store, Log: l.Log, Work: l.Work, Database: "db", Forge: "forge", Daily: time.Hour}
		if err := second.Once(ctx); err == nil || !strings.Contains(err.Error(), "another process") {
			t.Fatal(err)
		}
		return nil
	}))
	l.has()

	// A copy that an operator has asked for counts for the process as well.
	running, now := &Keeper{Store: l.Store, Log: l.Log, Work: l.Work, Database: "db", Forge: "forge", Daily: time.Hour}, time.Now()
	_, err := running.list(ctx)
	l.ok(err)
	time.Sleep(time.Until(now.Truncate(time.Second).Add(time.Second)))
	l.ok(l.Once(ctx))
	l.ok(running.BringCopies(ctx))
	l.has(database(first), forge)
}

func TestOldLogFilesLeaveThisComputer(t *testing.T) {
	l := newLab(t)
	l.ok(l.BringCopies(ctx))
	l.finish(mine, 50*time.Hour, before, first, third)
	l.finish(mine, 47*time.Hour, second)
	l.ok(os.Chmod(l.Store.Path, 0o500))
	if err := l.BringLog(ctx); err == nil {
		t.Fatal("the store was away")
	}
	here := func() (names []string) {
		files, _, err := readLog(l.Log)
		l.ok(err)
		for _, file := range files {
			names = append(names, strings.TrimSuffix(file.Name(), ".gz"))
		}
		return names
	}
	if found := here(); !slices.Equal(found, []string{first, second, third}) { // nobody needs the one before
		t.Fatal(found)
	}
	l.ok(os.Chmod(l.Store.Path, 0o700))
	l.ok(l.BringLog(ctx))
	l.ok(l.BringLog(ctx))
	if found := here(); !slices.Equal(found, []string{second, third}) { // the newest says which database this is
		t.Fatal(found)
	}
	l.has(database(first), forge, log(first), log(second), log(third))
}

func TestTheNamesOfTheLogFiles(t *testing.T) {
	for said, want := range map[string]string{
		"pg_basebackup: write-ahead log start point: 0/15000028 on timeline 1\n":       "000000010000000000000015",
		"x\npg_basebackup: write-ahead log start point: 1A/FF000028 on timeline 12\nx": "0000000C0000001A000000FF",
		"pg_basebackup: base backup completed":                                         "",
	} {
		if start, err := startOf(said); start != want || (err == nil) != (want != "") {
			t.Errorf("%q: %q, %v", said, start, err)
		}
	}
	files := []string{"0000000100000000000000FD", "0000000100000000000000FE", "0000000200000000000000FE", "0000000200000000000000FF", "000000020000000100000000", "00000002.history"}
	for from, want := range map[string][]string{
		"00000000000000FD": nil, "00000000000000FE": nil, "00000000000000FC": {"00000000000000FC"}, "0000000100000001": nil,
	} {
		if missing := gaps(files, from); !slices.Equal(missing, want) {
			t.Errorf("from %s: %q", from, missing)
		}
	}
	if missing := gaps(append(files, "000000020000000100000003"), "00000000000000FE"); !slices.Equal(missing, []string{"0000000100000001", "0000000100000002"}) {
		t.Error(missing)
	}
	if system, err := systemOf("names.go"); err == nil {
		t.Error(system)
	}
}

func only(t testing.TB, folder, prefix string) (found string) {
	t.Helper()
	entries, err := os.ReadDir(folder)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), prefix) {
			if found != "" {
				t.Fatalf("both %s and %s", found, entry.Name())
			}
			found = entry.Name()
		}
	}
	return found
}

func unpack(t testing.TB, content []byte) string {
	t.Helper()
	r, err := gzip.NewReader(bytes.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := out.ReadFrom(r); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// --- the way back --------------------------------------------------------------

func TestARestoreUsesAllThatIsLeft(t *testing.T) {
	l := newLab(t)
	l.finish(mine, time.Minute, before, first, second)
	l.ok(l.BringCopies(ctx))
	l.ok(l.BringLog(ctx))
	taken := time.Now()
	l.finish(mine, 0, third) // the computer is lost before this one gets to the store, but its disk is not

	r := Restore{Store: l.Store, Log: l.Log, DatabaseImage: "postgres", ForgeImage: "forgejo", User: "1000:1000", Before: time.Now()}
	r.Store.Login = ""
	l.ok(os.Remove(l.Log + "/" + first + ".gz"))
	what, err := r.Journal(ctx, "new_database", false)
	if err != nil || !strings.Contains(what, "3 files of the log") {
		t.Fatalf("%v: %s", err, what)
	}
	if text, _ := os.ReadFile(l.docker + "/volume-new_database/content"); string(text) != "a whole database\n" {
		t.Errorf("%q", text)
	}
	if system, err := systemOf(l.Log + "/" + first + ".gz"); err != nil || system != mine {
		t.Errorf("%s: %v", system, err)
	}
	note := t.TempDir() + "/forge-copy"
	if _, err := r.Forge(ctx, "new_forge", note); err != nil {
		t.Fatal(err)
	}
	text, _ := os.ReadFile(note)
	if at, err := time.Parse(time.RFC3339, strings.TrimSpace(string(text))); err != nil || time.Since(at) > time.Minute {
		t.Errorf("the recovery learns %q: %v", text, err)
	}
	l.ok(os.Remove(note))
	if text, _ := os.ReadFile(l.docker + "/volume-new_forge/content"); unpack(t, text) != "a whole forge\n" {
		t.Errorf("%q", text)
	}

	// Nothing that is there gets lost.
	for _, bring := range []func() (string, error){func() (string, error) { return r.Journal(ctx, "new_database", false) }, func() (string, error) { return r.Forge(ctx, "new_forge", note) }} {
		if _, err := bring(); err == nil || !strings.Contains(err.Error(), "exists already") {
			t.Fatal(err)
		}
	}
	r.Before = taken.Add(-time.Hour)
	if _, err := r.Forge(ctx, "older_forge", note); err == nil || !strings.Contains(err.Error(), "before that time") {
		t.Fatal(err)
	}
	r.Before = time.Now()

	// Half a copy does not look like a whole one.
	l.set("fail-run", "")
	if _, err := r.Forge(ctx, "half_forge", note); err == nil {
		t.Fatal("the container has failed")
	}
	for _, left := range []string{l.docker + "/volume-half_forge", note} {
		if _, err := os.Stat(left); !errors.Is(err, os.ErrNotExist) {
			t.Fatal(left, err)
		}
	}
	l.unset("fail-run")

	// Another database has written into this folder.
	l.finish(other, 0, "000000010000000A00000013")
	if _, err := r.Journal(ctx, "mixed_database", false); err == nil || !strings.Contains(err.Error(), "another database") {
		t.Fatal(err)
	}
}

func TestARestoreRefusesAGap(t *testing.T) {
	l := newLab(t)
	l.finish(mine, time.Minute, first, second, third)
	l.ok(l.BringCopies(ctx))
	l.ok(l.BringLog(ctx))
	l.ok(os.Remove(l.Store.Path + "/" + log(second)))
	r := Restore{Store: l.Store, Log: t.TempDir(), DatabaseImage: "postgres", Before: time.Now()}
	if _, err := r.Journal(ctx, "new_database", false); err == nil || !strings.Contains(err.Error(), "1 files are missing, the first one at the place 0000000A00000011") {
		t.Fatal(err)
	}
	if _, err := os.Stat(l.docker + "/volume-new_database"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if what, err := r.Journal(ctx, "new_database", true); err != nil {
		t.Fatalf("%v: %s", err, what)
	}
}
