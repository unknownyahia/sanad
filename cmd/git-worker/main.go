// The Git worker brings accepted requests into the forge as proposals. Its account there
// may push proposals and cannot merge, and its login to the journal cannot approve anything.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"sanad.internal/internal/forge"
	"sanad.internal/internal/gitworker"
	"sanad.internal/internal/journal"
	"sanad.internal/internal/metrics"
	"sanad.internal/internal/process"
)

func main() {
	var (
		address   = flag.String("forge", "http://127.0.0.1:3000", "address of the forge")
		tokenFile = flag.String("token-file", "", "file with the forge token of this process")
		database  = flag.String("database", "", "the journal, without the password")
		passFile  = flag.String("database-password-file", "", "file with the journal's password for this process")
		data      = flag.String("data", "", "folder for local clones, which can always be rebuilt")
		shows     = flag.String("metrics", "", "address where Prometheus can read the metrics, or none")
	)
	process.Main(func(ctx context.Context) error {
		token, err := process.Secret(*tokenFile)
		if err != nil {
			return err
		}
		book, err := journal.Open(ctx, *database, *passFile, "git-worker")
		if err != nil {
			return err
		}
		defer book.Close()
		metrics.Serve(ctx, *shows)
		host, _ := os.Hostname() // only for people who read the claims
		w := &gitworker.Worker{Journal: book, Forge: forge.New(*address, token, 30*time.Second), Data: *data, Name: fmt.Sprintf("%s/%d", host, os.Getpid())}
		w.Run(ctx)
		return nil
	})
}
