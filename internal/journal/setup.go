package journal

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"sanad.internal/migrations"
)

// Processes are the ones that have a role in the database. Each one gets its own login.
var Processes = []string{"api", "git_worker", "merge_service", "observer", "operator"}

// Login is the name that a process signs in with.
func Login(process string) string { return "sanad_" + process }

// Only one setup at a time. The number has no meaning.
const setupLock = 7260112

// Migrate runs every migration that the database does not have yet, and returns their names.
// The connection needs the rights of the database's owner.
func Migrate(ctx context.Context, db *pgx.Conn) (done []string, err error) {
	if _, err := db.Exec(ctx, `SELECT pg_advisory_lock($1)`, setupLock); err != nil {
		return nil, err
	}
	defer db.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, setupLock)
	version := 0
	var exists bool
	if err := db.QueryRow(ctx, `SELECT to_regclass('platform.migrations') IS NOT NULL`).Scan(&exists); err != nil {
		return nil, err
	}
	if exists {
		if err := db.QueryRow(ctx, `SELECT max(version) FROM platform.migrations`).Scan(&version); err != nil {
			return nil, err
		}
	}
	files, err := fs.Glob(migrations.Files, "*.sql") // sorted by name, so by number
	if err != nil {
		return nil, err
	}
	// An older version of the platform would write into tables that have changed without its knowledge.
	if newest, err := strconv.Atoi(files[len(files)-1][:4]); err != nil {
		return nil, err
	} else if version > newest {
		return nil, fmt.Errorf("a newer version of the platform has changed this journal: it has migration %d, and this version ends with %d", version, newest)
	}
	for _, name := range files {
		number, err := strconv.Atoi(name[:4])
		if err != nil {
			return nil, fmt.Errorf("%s has no number: %w", name, err)
		}
		if number <= version {
			continue
		}
		text, err := fs.ReadFile(migrations.Files, name)
		if err != nil {
			return nil, err
		}
		// Each file is one transaction, so a failed one leaves nothing behind.
		if _, err := db.PgConn().Exec(ctx, string(text)).ReadAll(); err != nil {
			db.Exec(ctx, "ROLLBACK")
			return done, fmt.Errorf("%s: %w", name, err)
		}
		done = append(done, name)
	}
	return done, nil
}

// SetLogins gives every process its login, with the password from its file in the folder.
// A missing file is created with a random password. The logins belong to the whole server,
// so all databases of a server share them.
func SetLogins(ctx context.Context, db *pgx.Conn, folder string) error {
	if _, err := db.Exec(ctx, `SELECT pg_advisory_lock($1)`, setupLock); err != nil {
		return err
	}
	defer db.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, setupLock)
	for _, process := range Processes {
		password, err := Secret(filepath.Join(folder, process))
		if err != nil {
			return err
		}
		var exists bool
		if err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, Login(process)).Scan(&exists); err != nil {
			return err
		}
		verb := "CREATE"
		if exists {
			verb = "ALTER"
		}
		var statement string
		if err := db.QueryRow(ctx, `SELECT format('`+verb+` ROLE %I LOGIN PASSWORD %L', $1::text, $2::text)`, Login(process), password).Scan(&statement); err != nil {
			return err
		}
		if _, err := db.Exec(ctx, statement); err != nil {
			return errors.New("cannot set the password of " + Login(process)) // the server's answer can repeat the statement
		}
		if _, err := db.Exec(ctx, `GRANT platform_`+process+` TO `+Login(process)); err != nil {
			return err
		}
	}
	return nil
}

// Secret returns the text of a file, and first writes a random one if there is no file.
func Secret(file string) (string, error) {
	if text, err := os.ReadFile(file); err == nil {
		return strings.TrimSpace(string(text)), nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return "", err
	}
	random := make([]byte, 20)
	rand.Read(random)
	text := hex.EncodeToString(random)
	out, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	_, err = out.WriteString(text + "\n")
	return text, errors.Join(err, out.Close())
}

// Begin ties a new journal to the recovery ledger. It changes nothing in one that is tied
// already. The mode is open, or recovery if the ledger has records that the journal lacks. Then
// RestoredUntil returns Nothing.
func Begin(ctx context.Context, db *pgx.Conn, epoch, ledgerCommit, mode, why string) (bool, error) {
	done, err := db.Exec(ctx, `INSERT INTO platform.platform_state (recovery_epoch, ledger_commit, write_mode, mode_reason, restored_until)
		VALUES ($1, $2, $3, $4, CASE WHEN $3 = 'recovery' THEN 'epoch'::timestamptz END) ON CONFLICT DO NOTHING`, epoch, ledgerCommit, mode, why)
	return done.RowsAffected() == 1, err
}
