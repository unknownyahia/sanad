// Command platform-recover puts the platform's stores together again after one of them was lost
// (docs/internals.md, Restore of the platform). docs/runbooks/restore.md says when to use it.
//
// Without -reason it changes nothing, and says what it would do. With a reason, nobody can write
// until the recovery has ended, and the platform is restricted from then on. One that was
// interrupted goes on when it is started again.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"sanad.internal/internal/forge"
	"sanad.internal/internal/images"
	"sanad.internal/internal/journal"
	"sanad.internal/internal/recovery"
	"sanad.internal/internal/remote"
)

func main() {
	var (
		forgeAt     = flag.String("forge", "", "address of the forge")
		admin       = flag.String("forge-admin", "platform-operator", "site administrator of the forge")
		tokenFile   = flag.String("forge-token-file", "", "file with the administrator's token")
		forgeCopy   = flag.String("forge-copy", "", "file that a restore of the forge has left, with the time of the copy")
		database    = flag.String("database", "", "the journal's database with the operator's login, without the password")
		dataPass    = flag.String("database-password-file", "", "file with that password")
		store       = flag.String("store", "", "the recovery store: FOLDER, or USER@HOST:FOLDER. This uses your own key for it")
		copies      = flag.String("ledger-copies", "", "other copies of the ledger that may have survived, separated by commas")
		environment = flag.String("environment", "lab", "the environment that the ledger has to belong to")
		imageKey    = flag.String("image-key", "", "public key of the release signer")
		builder     = flag.String("image-builder", "", "the build service that the provenance of every image has to name")
		policy      = flag.String("policy", "", "commit that the running admission rules came from")
		data        = flag.String("data", "", "folder for local copies, which can always be rebuilt")
		reason      = flag.String("reason", "", "what was lost, and why. Without it, this only looks")
		incident    = flag.String("incident", "", "when it was lost, like 2026-12-24T09:00:00Z. Without it, now")
	)
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := func() error {
		for _, name := range []string{"forge", "forge-token-file", "database", "database-password-file", "store", "image-key", "image-builder", "policy", "data"} {
			if flag.Lookup(name).Value.String() == "" {
				return errors.New("the option -" + name + " is missing")
			}
		}
		when := time.Now()
		if *incident != "" {
			var err error
			if when, err = time.Parse(time.RFC3339, *incident); err != nil {
				return err
			}
		}
		from, err := copiedAt(*forgeCopy)
		if err != nil {
			return err
		}
		token, err := os.ReadFile(*tokenFile)
		if err != nil {
			return err
		}
		where, err := places(append([]string{strings.TrimSuffix(*store, "/")}, strings.FieldsFunc(*copies, func(c rune) bool { return c == ',' })...)...)
		if err != nil {
			return err
		}
		if *data, err = filepath.Abs(*data); err != nil {
			return err
		}
		folder, err := remote.Parse(where[0] + "/images")
		if err != nil {
			return err
		}
		book, err := journal.Open(ctx, *database, *dataPass, "operator")
		if err != nil {
			return err
		}
		defer book.Close()
		if err := os.MkdirAll(*data, 0o700); err != nil {
			return err
		}
		r := recovery.Recovery{Journal: book, Forge: forge.New(*forgeAt, strings.TrimSpace(string(token)), time.Minute), Account: *admin,
			Store: where[0], Copies: where[1:], Environment: *environment,
			Images: images.Keeper{Key: *imageKey, Builder: *builder, Copies: folder, Work: filepath.Join(*data, "images")}, Policy: *policy, Data: *data,
			Reason: strings.TrimSpace(*reason), Incident: when, ForgeFrom: from,
			Say: func(format string, args ...any) { fmt.Printf(format+"\n", args...) }}
		report, err := r.Run(ctx)
		if err != nil {
			return err
		}
		tell(report)
		if r.Reason != "" && *forgeCopy != "" { // the next start of the platform must not ask for a recovery again
			if err := os.Remove(*forgeCopy); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		return nil
	}()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// places makes full paths of short ones. Git works in folders of its own, and a short path would lead
// somewhere else from there. An address on another computer stays as it is.
func places(addresses ...string) ([]string, error) {
	var full []string
	for _, address := range addresses {
		folder, err := remote.Parse(address)
		if err == nil && folder.Host == "" {
			address, err = filepath.Abs(address)
		}
		if err != nil {
			return nil, err
		}
		full = append(full, address)
	}
	return full, nil
}

// copiedAt reads the time that a restore of the forge has left, or returns zero if there was none.
func copiedAt(file string) (time.Time, error) {
	if file == "" {
		return time.Time{}, nil
	}
	text, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return time.Time{}, nil
	} else if err != nil {
		return time.Time{}, err
	}
	return time.Parse(time.RFC3339, strings.TrimSpace(string(text)))
}

func tell(r recovery.Report) {
	fmt.Println()
	if r.Reason == "" {
		fmt.Println("Nothing was changed. " + reaches(r) + "\nTo do all of it: make recover REASON=\"...\"")
		return
	}
	fmt.Println("The recovery has ended, in the epoch " + r.Epoch + ". " + reaches(r))
	fmt.Printf("%d things were put in order, %d are lost, and %d are left for you. The journal keeps this report.\n", len(r.Done), len(r.Lost), len(r.Open))
	fmt.Println("The platform is restricted. Start it, so that it settles what had begun. When you have read all of this, an administrator opens it with sanad admin open.")
}

// reaches says how much the platform has kept.
func reaches(r recovery.Report) string {
	if r.JournalUntil.Equal(journal.Nothing) {
		return "There was no copy of the journal, so every request that was not merged is lost."
	}
	return "Until " + r.Point.UTC().Format("2006-01-02 15:04:05 UTC") + ", nothing is missing in any store."
}
