package backup

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"sanad.internal/internal/remote"
)

// Restore makes new volumes from the copies in the store. It never touches what is there: with a
// volume that exists already, it ends. The key of the backup process cannot read a copy, so the
// operator runs this with a key of their own.
type Restore struct {
	Store         remote.Folder
	Log           string // the folder of the database's log. Files in it that the store does not have yet are used as well
	DatabaseImage string
	ForgeImage    string
	User          string // the one that runs the database, as UID:GID
	Before        time.Time
}

// The setting is the one in docs/internals.md, Backup of the journal. 255 stops the restore at a damaged file.
const restoreCommand = `restore_command = 'test -e /recovery/wal/%f.gz || exit 1; gunzip -c /recovery/wal/%f.gz >%p || exit 255'`

const intoDatabase = `set -e
umask 077
mkdir -p "$PGDATA"
tar -xzf - -C "$PGDATA"
pg_verifybackup --no-parse-wal --quiet "$PGDATA"
echo "$1" >>"$PGDATA/postgresql.auto.conf"
touch "$PGDATA/recovery.signal"`

// Journal fills a new volume for the database and the folder of its log. When a server starts with
// both, it goes through the log to its end and is then ready. With a gap in the log, that end would
// come too early, so this ends with an error. despiteGap accepts what is lost behind it.
func (r Restore) Journal(ctx context.Context, volume string, despiteGap bool) (string, error) {
	there, err := ask(ctx, r.Store)
	if err != nil {
		return "", err
	}
	newest := there.newestBase("", r.Before)
	if newest.name == "" {
		return "", errors.New("the store has no copy of the database from before that time")
	}
	here, system, err := readLog(r.Log)
	if err != nil {
		return "", err
	}
	if len(here) > 0 && system != newest.system {
		return "", fmt.Errorf("%s holds the log of another database. Move it away, because nothing may mix the two", r.Log)
	}
	from := place(newest.start)
	needed := func(file string) bool { return isHistory(file) || place(file) >= from }
	var files, fetch []string
	for _, entry := range here {
		if file := strings.TrimSuffix(entry.Name(), ".gz"); needed(file) {
			files = append(files, file)
		}
	}
	for _, file := range there.log(newest.system) {
		if needed(file) && !slices.Contains(files, file) {
			files = append(files, file)
			fetch = append(fetch, "log."+newest.system+"."+file+".gz")
		}
	}
	if holes := gaps(files, from); len(holes) > 0 && !despiteGap {
		return "", fmt.Errorf("the log has a gap: %d files are missing, the first one at the place %s. A server would stop there without an error, and everything after it would be lost. An older copy of the database does not help, but the folder of the log on the lost computer might. To lose it all the same: make restore DESPITE_GAP=yes", len(holes), holes[0])
	}
	if err := r.fetchLog(ctx, "log."+newest.system+".", fetch); err != nil {
		return "", err
	}
	if err := r.fill(ctx, volume, "/var/lib/postgresql", newest.name, "--user", r.User, "--entrypoint", "sh", r.DatabaseImage, "-c", intoDatabase, "sh", restoreCommand); err != nil {
		return "", err
	}
	return fmt.Sprintf("the database from %s, and %d files of the log after it", newest.at.Format(time.RFC3339), len(files)), nil
}

// Forge fills a new volume for the forge. It writes into the file note when that copy was made,
// because the forge itself cannot say later that it has lost what happened after it.
func (r Restore) Forge(ctx context.Context, volume, note string) (string, error) {
	there, err := ask(ctx, r.Store)
	if err != nil {
		return "", err
	}
	name, at := there.newestForge(r.Before)
	if name == "" {
		return "", errors.New("the store has no copy of the forge from before that time")
	}
	// The first folder in the archive is the one that is in the volume's place already.
	if err := r.fill(ctx, volume, "/var/lib/gitea", name, "--entrypoint", "sh", r.ForgeImage, "-c", "tar -xzf - -C /var/lib"); err != nil {
		return "", err
	}
	when := at.UTC().Format(time.RFC3339)
	return "the forge from " + when, os.WriteFile(note, []byte(when+"\n"), 0o600)
}

// fill makes a volume, and sends a copy into it through a container that has nothing else.
func (r Restore) fill(ctx context.Context, volume, at, name string, words ...string) (err error) {
	// Docker would also take a volume that is there already.
	if err := docker(ctx, nil, nil, "volume", "inspect", volume); err == nil {
		return fmt.Errorf("the volume %s exists already. If nobody needs what is in it, delete it first", volume)
	}
	// Compose would otherwise complain at every start that somebody else has made it.
	project, service, _ := strings.Cut(volume, "_")
	if err := docker(ctx, nil, nil, "volume", "create", "--label", "com.docker.compose.project="+project, "--label", "com.docker.compose.volume="+service, volume); err != nil {
		return err
	}
	defer func() {
		if err != nil { // half a copy must not look like a whole one
			err = errors.Join(err, docker(context.WithoutCancel(ctx), nil, nil, "volume", "rm", volume))
		}
	}()
	reader, writer := io.Pipe()
	sent := make(chan error, 1)
	go func() {
		err := r.Store.Read(ctx, nil, writer, "cat \"$folder\"/"+name)
		writer.CloseWithError(err)
		sent <- err
	}()
	err = dockerWith(ctx, reader, nil, nil, append([]string{"run", "--rm", "--interactive", "--network", "none", "--memory", "256m", "--volume", volume + ":" + at}, words...)...)
	reader.CloseWithError(io.ErrClosedPipe) // if the container has ended early, nobody reads the rest
	return errors.Join(<-sent, err)
}

// fetchLog brings files of the log into their folder. Each one gets its name when it is complete.
func (r Restore) fetchLog(ctx context.Context, prefix string, names []string) error {
	if len(names) == 0 {
		return nil
	}
	reader, writer := io.Pipe()
	defer reader.CloseWithError(io.ErrClosedPipe)
	go func() { // a Mac would otherwise add files of its own to the archive
		writer.CloseWithError(r.Store.Read(ctx, strings.NewReader(strings.Join(names, "\n")+"\n"), writer,
			`cd "$folder" && COPYFILE_DISABLE=1 tar --format ustar -cf - -T -`))
	}()
	archive, arrived := tar.NewReader(reader), 0
	for {
		header, err := archive.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if !slices.Contains(names, header.Name) {
			return fmt.Errorf("the store sent %q, which nobody has asked for", header.Name)
		}
		file := filepath.Join(r.Log, strings.TrimPrefix(header.Name, prefix))
		if err := write(file, archive); err != nil {
			return err
		}
		arrived++
	}
	if _, err := io.Copy(io.Discard, reader); err != nil {
		return err
	}
	if arrived != len(names) {
		return fmt.Errorf("only %d of %d files of the log have arrived", arrived, len(names))
	}
	return nil
}

func write(name string, content io.Reader) error {
	if _, err := os.Stat(name); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s has appeared meanwhile. Stop the database before you restore it", name)
	}
	part, err := os.Create(name + ".part")
	if err != nil {
		return err
	}
	_, err = io.Copy(part, content)
	if err := errors.Join(err, part.Close()); err != nil {
		return err
	}
	return os.Rename(part.Name(), name)
}
