// Command backup keeps copies of the journal and of the forge on the recovery store.
//
// It runs beside the containers of the database and of the forge, and it may use Docker, because
// it stops the forge for some seconds each day. Its own key for the recovery store can add copies
// there, and can neither read nor delete one.
//
// The operator uses it as well: with -install to give it that key, with -once for a copy before
// some risky work, and with -restore to get the copies back.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path"
	"strings"
	"time"

	"sanad.internal/internal/backup"
	"sanad.internal/internal/metrics"
	"sanad.internal/internal/process"
	"sanad.internal/internal/remote"
)

func main() {
	var (
		store    = flag.String("store", "", "folder for the copies, named backups: STORE/backups or USER@HOST:STORE/backups")
		login    = flag.String("login", "", "folder with the key for a store on another computer. Without it, your own key is used")
		archive  = flag.String("log", "", "folder into which the database writes its finished log files")
		data     = flag.String("data", "", "folder for copies that are not complete yet")
		database = flag.String("database-container", "sanad-database", "container of the journal's database")
		forge    = flag.String("forge-container", "sanad-forge", "container of the forge")
		daily    = flag.Duration("daily", 24*time.Hour, "how old the newest copy of the journal and of the forge may become")
		shown    = flag.String("metrics", "", "address on which Prometheus finds the metrics. Without it, there are none")

		install = flag.Bool("install", false, "give the key in -login access to the store, and end. This uses your own key")
		once    = flag.Bool("once", false, "make both copies now, and end")

		restore       = flag.String("restore", "", "fill the new volumes NAME_database and NAME_forge from the store, and the folder in -log, and end")
		only          = flag.String("only", "", "with -restore: database or forge, if the other one is not lost")
		before        = flag.String("before", "", "with -restore: take the newest copies from before this time, like 2026-12-24T09:00:00Z")
		despiteGap    = flag.Bool("despite-gap", false, "with -restore: accept that everything after a gap in the log is lost")
		databaseImage = flag.String("database-image", "", "with -restore: image of the database")
		forgeImage    = flag.String("forge-image", "", "with -restore: image of the forge")
		forgeCopy     = flag.String("forge-copy", "", "with -restore: file that tells the recovery when the forge's copy was made")
	)
	process.Main(func(ctx context.Context) error {
		folder, err := remote.Parse(*store)
		if err != nil {
			return err
		}
		if path.Base(folder.Path) != "backups" {
			return errors.New("-store has to end with /backups")
		}
		folder.Door, folder.Login = remote.Backups, remote.Login(*login)
		if *install {
			return prepare(ctx, folder)
		}
		if *archive == "" {
			return errors.New("-log is missing")
		}
		if *restore != "" {
			r := backup.Restore{Store: folder, Log: *archive, DatabaseImage: *databaseImage, ForgeImage: *forgeImage,
				User: fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), Before: time.Now()}
			if *before != "" {
				if r.Before, err = time.Parse(time.RFC3339, *before); err != nil {
					return err
				}
			}
			return bringBack(ctx, r, *restore, *only, *forgeCopy, *despiteGap)
		}
		if *data == "" {
			return errors.New("-data is missing")
		}
		keeper := &backup.Keeper{Store: folder, Log: *archive, Work: *data, Database: *database, Forge: *forge, Daily: *daily}
		if *once {
			return keeper.Once(ctx)
		}
		metrics.Serve(ctx, *shown)
		slog.Info("started", "daily", daily.String(), "store", *store)
		return keeper.Run(ctx)
	})
}

// prepare lets the process reach the folder of the copies, and nothing else on that computer. A
// store on this one needs no key.
func prepare(ctx context.Context, folder remote.Folder) error {
	if folder.Host == "" {
		return nil
	}
	if folder.Login == "" {
		return errors.New("-login is missing")
	}
	all := folder
	all.Path = path.Dir(folder.Path)
	changed, err := folder.Login.Install(ctx, all)
	if err != nil {
		return err
	}
	for line := range strings.Lines(changed) {
		fmt.Println("recovery store: wrote", strings.TrimSpace(line))
	}
	if _, err := folder.Ask(ctx, nil, "backup-list"); err != nil {
		return fmt.Errorf("the new key does not work: %w", err)
	}
	fmt.Println("recovery store: the backup process has a key of its own")
	return nil
}

func bringBack(ctx context.Context, r backup.Restore, name, only, forgeCopy string, despiteGap bool) error {
	if only != "" && only != "database" && only != "forge" {
		return errors.New("-only takes database or forge")
	}
	if forgeCopy == "" && only != "database" {
		return errors.New("-forge-copy is missing")
	}
	for _, copy := range []struct {
		service string
		bring   func(volume string) (string, error)
	}{
		{"database", func(volume string) (string, error) { return r.Journal(ctx, volume, despiteGap) }},
		{"forge", func(volume string) (string, error) { return r.Forge(ctx, volume, forgeCopy) }},
	} {
		if only != "" && only != copy.service {
			continue
		}
		began := time.Now()
		what, err := copy.bring(name + "_" + copy.service)
		if err != nil {
			return err
		}
		fmt.Printf("restored %s, in %.1f s\n", what, time.Since(began).Seconds())
	}
	return nil
}
