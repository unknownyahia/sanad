// Package backup keeps copies of the journal and of the forge on the recovery store.
//
// The journal's database puts every finished file of its log into a folder beside it, at the
// latest after a minute. Every ten seconds, the Keeper brings the new ones to the store. Once a
// day it adds a copy of the whole database, from which a restore starts, and one of the whole
// forge. So the loss of this computer costs about a minute of the journal, and a day of what
// only the forge has.
//
// The script internal/remote/backups.sh receives the copies, and it alone decides which ones are
// old enough to be deleted there.
package backup

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"sanad.internal/internal/metrics"
	"sanad.internal/internal/process"
	"sanad.internal/internal/remote"
)

// Keeper makes the copies. It uses Docker, because the forge has to stand still for its copy, and
// because the database's own program has to make the copy of the database.
type Keeper struct {
	Store    remote.Folder // the folder "backups" of a recovery store
	Log      string        // where the database puts its finished log files
	Work     string        // for copies that are not complete yet
	Database string        // the container of the journal's database
	Forge    string        // the container of the forge
	Daily    time.Duration // how old the newest copy of each may become

	lock   sync.Mutex
	there  copies               // what the store has, as far as this process knows
	asked  time.Time            // when the store was asked for that, or zero if it has to be asked again
	failed map[string]time.Time // when the last attempt at a daily copy failed
}

const (
	pause    = 10 * time.Second // between two looks for finished log files
	patience = time.Hour        // after a daily copy has failed, because the forge must not stop again and again
	trust    = time.Hour        // how long the answer of the store counts. A file can also disappear there
	keepHere = 48 * time.Hour   // how long a log file stays on this computer, although the store has it
	longest  = 10 * time.Minute // that the forge may stand still for its copy
)

// Run makes copies until the context ends. The log does not wait for a large daily copy.
func (k *Keeper) Run(ctx context.Context) error {
	if err := k.start(ctx); err != nil {
		return err
	}
	show(k.Store.Host)
	metrics.Expect("log", "")
	metrics.Expect("daily", "")
	var both sync.WaitGroup
	defer both.Wait()
	both.Go(func() { repeat(ctx, "log", pause, k.BringLog) })
	repeat(ctx, "daily", time.Minute, k.BringCopies)
	return nil
}

func repeat(ctx context.Context, loop string, pause time.Duration, work func(context.Context) error) {
	for {
		if err := work(ctx); err == nil {
			metrics.Finished(loop, "")
		} else if ctx.Err() == nil {
			slog.Warn("will try again", "work", loop, "error", err.Error())
		}
		if !process.Sleep(ctx, pause) {
			return
		}
	}
}

// Once makes both daily copies now, whatever their age is, and brings the log that they need.
func (k *Keeper) Once(ctx context.Context) error {
	if err := k.start(ctx); err != nil {
		return err
	}
	k.Daily = 0
	return errors.Join(k.BringCopies(ctx), k.BringLog(ctx))
}

// start wakes the forge, if the last process has ended while it stood still.
func (k *Keeper) start(ctx context.Context) error {
	if err := os.MkdirAll(k.Work, 0o700); err != nil {
		return err
	}
	if _, err := os.Stat(k.stopped()); err != nil {
		return nil
	}
	return k.alone(func() error { return k.wake(ctx) })
}

// alone keeps a second process away, for example when an operator asks for a copy. It would start
// the forge in the middle of the first one's copy.
func (k *Keeper) alone(work func() error) error {
	lock, err := os.OpenFile(filepath.Join(k.Work, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("another process is making the daily copies")
	}
	return work()
}

// --- the log ------------------------------------------------------------------

// BringLog brings the finished files of the log to the store that it does not have yet, oldest
// first. Without a copy of the database, nobody could use them, so they wait for the first one.
func (k *Keeper) BringLog(ctx context.Context) error {
	looked := time.Now()
	files, system, err := readLog(k.Log)
	if err != nil || system == "" {
		return err
	}
	there, err := k.list(ctx)
	if err != nil {
		return err
	}
	from := there.needed(system)
	if from == "" {
		return nil
	}
	for i, entry := range files {
		file := strings.TrimSuffix(entry.Name(), ".gz")
		name := "log." + system + "." + entry.Name()
		about, err := entry.Info()
		if err != nil {
			return err
		}
		if _, done := there[name]; done || !isHistory(file) && place(file) < from {
			// The newest one stays, because it says which database this is.
			if time.Since(about.ModTime()) > keepHere && i < len(files)-1 {
				if err := os.Remove(filepath.Join(k.Log, entry.Name())); err != nil {
					return err
				}
			}
			continue
		}
		until.WithLabelValues("store").Set(float64(about.ModTime().Unix()))
		if err := k.bring(ctx, name, filepath.Join(k.Log, entry.Name()), 2*time.Minute); err != nil {
			return err
		}
	}
	until.WithLabelValues("store").Set(float64(looked.Unix()))
	return nil
}

// --- the store ----------------------------------------------------------------

// list returns what the store has. Hardly anything but this process changes that, so the store
// does not have to be asked every time.
func (k *Keeper) list(ctx context.Context) (copies, error) {
	k.lock.Lock()
	there, asked := maps.Clone(k.there), k.asked
	k.lock.Unlock()
	if time.Since(asked) < trust {
		return there, nil
	}
	now := time.Now()
	there, err := ask(ctx, k.Store)
	if err != nil {
		return nil, err
	}
	k.lock.Lock()
	defer k.lock.Unlock()
	k.there, k.asked = there, now
	k.there.show()
	return maps.Clone(there), nil
}

func ask(ctx context.Context, store remote.Folder) (copies, error) {
	ctx, stop := context.WithTimeout(ctx, 2*time.Minute)
	defer stop()
	answer, err := store.Ask(ctx, nil, "backup-list")
	if err != nil {
		return nil, err
	}
	there := copies{}
	for line := range strings.Lines(answer) {
		name, size, _ := strings.Cut(strings.TrimSpace(line), " ")
		if there[name], err = strconv.ParseInt(size, 10, 64); err != nil {
			return nil, fmt.Errorf("the recovery store gave an answer that nobody understands: %q", line)
		}
	}
	return there, nil
}

// unsure makes the next look ask the store again.
func (k *Keeper) unsure() {
	k.lock.Lock()
	k.asked = time.Time{}
	k.lock.Unlock()
}

// bring sends one complete file. The store compares it with the digest and never replaces a copy.
func (k *Keeper) bring(ctx context.Context, name, file string, patience time.Duration) error {
	content, err := os.Open(file)
	if err != nil {
		return err
	}
	defer content.Close()
	sum := sha256.New()
	size, err := io.Copy(sum, content)
	if err != nil {
		return err
	}
	if _, err := content.Seek(0, io.SeekStart); err != nil {
		return err
	}
	ctx, stop := context.WithTimeout(ctx, patience)
	defer stop()
	if _, err := k.Store.Ask(ctx, content, "backup-add", name, hex.EncodeToString(sum.Sum(nil))); err != nil {
		k.unsure() // it can have arrived all the same
		return fmt.Errorf("%s: %w", name, err)
	}
	k.lock.Lock()
	defer k.lock.Unlock()
	k.there[name] = size
	k.there.show()
	return nil
}

// --- the daily copies ---------------------------------------------------------

// BringCopies makes the daily copies that are due, and then lets the store delete old ones.
func (k *Keeper) BringCopies(ctx context.Context) error {
	k.measure(ctx)
	system, problem := k.askDatabase(ctx) // the forge does not wait for the database
	there, err := k.list(ctx)
	if err != nil {
		return errors.Join(problem, err)
	}
	journal := func(there copies) bool {
		newest := there.newestBase(system, time.Now())
		// After a gap, nothing in the log is of any use before there is a new copy of the database.
		return problem == nil && k.due("journal", newest.at, newest.name != "" && len(gaps(there.log(system), place(newest.start))) > 0)
	}
	forge := func(there copies) bool {
		_, at := there.newestForge(time.Now())
		return k.due("forge", at, false)
	}
	if !journal(there) && !forge(there) {
		return problem
	}
	return errors.Join(problem, k.alone(func() error {
		k.unsure() // an operator can have made one meanwhile
		there, err := k.list(ctx)
		if err != nil {
			return err
		}
		var problems []error
		if journal(there) {
			problems = append(problems, k.attempt("journal", func() error { return k.copyDatabase(ctx, system) }))
		}
		if forge(there) {
			problems = append(problems, k.attempt("forge", func() error { return k.copyForge(ctx) }))
		}
		_, err = k.Store.Ask(ctx, nil, "backup-tidy")
		k.unsure()
		_, again := k.list(ctx)
		return errors.Join(append(problems, err, again)...)
	}))
}

func (k *Keeper) due(kind string, newest time.Time, early bool) bool {
	return (early || time.Since(newest) >= k.Daily) && time.Since(k.failed[kind]) >= patience
}

func (k *Keeper) attempt(kind string, work func() error) error {
	began := time.Now()
	if err := work(); err != nil {
		if k.failed == nil {
			k.failed = map[string]time.Time{}
		}
		k.failed[kind] = time.Now()
		return fmt.Errorf("the copy of the %s: %w", kind, err)
	}
	slog.Info("made a daily copy", "of", kind, "seconds", time.Since(began).Round(100*time.Millisecond).Seconds())
	return nil
}

// askDatabase returns the system of the database that runs now. It also learns whether finished log
// files wait in the database, because it could not put them into its folder.
func (k *Keeper) askDatabase(ctx context.Context) (string, error) {
	looked := time.Now()
	var out strings.Builder
	// After its start, PostgreSQL looks only after five minutes for the first time whether a file of its log
	// is old enough to be finished. A loss would cost as much until then. Reading its settings again wakes it.
	if err := docker(ctx, &out, nil, "exec", k.Database, "psql", "-U", "postgres", "-XAtc",
		`SELECT system_identifier, (SELECT floor(extract(epoch FROM min(modification))) FROM pg_ls_archive_statusdir() WHERE name LIKE '%.ready'),
		   CASE WHEN now() - pg_postmaster_start_time() < '6 minutes' THEN pg_reload_conf() END FROM pg_control_system()`); err != nil {
		return "", err
	}
	system, rest, _ := strings.Cut(strings.TrimSpace(out.String()), "|")
	waits, _, _ := strings.Cut(rest, "|")
	since, err := strconv.ParseInt(waits, 10, 64)
	if err != nil { // none waits
		since = looked.Unix()
	}
	until.WithLabelValues("database").Set(float64(since))
	return system, nil
}

var begins = regexp.MustCompile(`write-ahead log start point: ([0-9A-F]+)/([0-9A-F]+) on timeline ([0-9]+)`)

// copyDatabase takes a copy while the database goes on working. The copy also holds the log that
// was written meanwhile, so it can be restored even without any other file.
func (k *Keeper) copyDatabase(ctx context.Context, system string) error {
	part, err := os.CreateTemp(k.Work, "base-*")
	if err != nil {
		return err
	}
	defer os.Remove(part.Name())
	defer part.Close()
	at := time.Now().UTC().Format(form)
	var said strings.Builder
	if err := docker(ctx, part, &said, "exec", "-e", "LC_ALL=C", k.Database, "pg_basebackup", "-U", "postgres", "--no-password",
		"--pgdata=-", "--format=tar", "--wal-method=fetch", "--gzip", "--checkpoint=fast", "--verbose"); err != nil {
		return err
	}
	start, err := startOf(said.String())
	if err != nil {
		return err
	}
	return k.bring(ctx, "base."+system+"."+at+"."+start+".tar.gz", part.Name(), 30*time.Minute)
}

// startOf finds the log file with which a restore has to begin.
func startOf(said string) (string, error) {
	found := begins.FindStringSubmatch(said)
	if found == nil {
		return "", fmt.Errorf("pg_basebackup did not say where its copy begins: %s", said)
	}
	high, err := strconv.ParseUint(found[1], 16, 32)
	low, err2 := strconv.ParseUint(found[2], 16, 32)
	timeline, err3 := strconv.ParseUint(found[3], 10, 32)
	return fmt.Sprintf("%08X%08X%08X", timeline, high, low>>24), errors.Join(err, err2, err3)
}

// This file is there while the forge stands still for its copy.
func (k *Keeper) stopped() string { return filepath.Join(k.Work, "forge-is-stopped") }

// copyForge stops the forge, copies its data, and starts it again. The data is spread over a
// database and files, and only without the program do they fit together. For these seconds, the
// platform treats the forge as away. The copy is packed afterwards, to keep them few.
func (k *Keeper) copyForge(ctx context.Context) error {
	name := "forge." + time.Now().UTC().Format(form) + ".tar.gz"
	part, err := os.CreateTemp(k.Work, "forge-*")
	if err != nil {
		return err
	}
	defer os.Remove(part.Name())
	defer part.Close()
	var state strings.Builder
	if err := docker(ctx, &state, nil, "inspect", "--format", "{{.State.Running}} {{.Image}}", k.Forge); err != nil {
		return err
	}
	runs, image, _ := strings.Cut(strings.TrimSpace(state.String()), " ")
	// With 1,700 repositories, "docker cp" needed two and a half minutes and a second container
	// needs ten seconds. It has no log, because Docker would put the whole copy into it as well.
	// It ends by itself, even if nobody waits for it any more.
	take := func() error {
		ctx, stop := context.WithTimeout(ctx, longest)
		defer stop()
		return docker(ctx, part, nil, "run", "--rm", "--network", "none", "--memory", "256m", "--log-driver", "none", "--volumes-from", k.Forge+":ro",
			"--entrypoint", "timeout", image, strconv.Itoa(int(longest.Seconds())), "tar", "-cf", "-", "-C", "/var/lib", "gitea")
	}
	if runs != "true" { // somebody has stopped it, and may have a reason
		err = take()
	} else {
		if err := os.WriteFile(k.stopped(), nil, 0o600); err != nil {
			return err
		}
		began := time.Now()
		still.WithLabelValues("forge").Set(1)
		// Docker goes on with a stop that nobody waits for any more, and a start would come too
		// early. So the end of this process has to wait here.
		if err = docker(context.WithoutCancel(ctx), nil, nil, "stop", "--timeout=30", k.Forge); err == nil {
			err = take()
		}
		err = errors.Join(err, k.wake(ctx))
		still.WithLabelValues("forge").Set(0) // also if it does not start, because then somebody has to know
		slog.Info("the forge stood still for its copy", "seconds", time.Since(began).Round(100*time.Millisecond).Seconds())
	}
	if err != nil {
		return err
	}
	packed, err := pack(part)
	defer os.Remove(packed)
	if err != nil {
		return err
	}
	return k.bring(ctx, name, packed, 30*time.Minute)
}

func (k *Keeper) wake(ctx context.Context) error {
	if err := docker(context.WithoutCancel(ctx), nil, nil, "start", k.Forge); err != nil {
		return err
	}
	return os.Remove(k.stopped())
}

func pack(part *os.File) (string, error) {
	if _, err := part.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	packed, err := os.Create(part.Name() + ".gz")
	if err != nil {
		return "", err
	}
	writer, _ := gzip.NewWriterLevel(packed, gzip.BestSpeed) // it fails for an unknown level only
	_, err = io.Copy(writer, part)
	return packed.Name(), errors.Join(err, writer.Close(), packed.Close())
}

func docker(ctx context.Context, out io.Writer, said *strings.Builder, words ...string) error {
	return dockerWith(ctx, nil, out, said, words...)
}

func dockerWith(ctx context.Context, in io.Reader, out io.Writer, said *strings.Builder, words ...string) error {
	if said == nil {
		said = new(strings.Builder)
	}
	cmd := exec.CommandContext(ctx, "docker", words...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, said
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker %s: %w: %s", words[0], err, strings.TrimSpace(said.String()))
	}
	return nil
}
