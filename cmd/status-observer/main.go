// The status observer compares Git, Argo CD and Kubernetes, stores the health of every app,
// and closes the operations whose time is over. All its accounts but the one in the journal
// can only read.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"strings"
	"time"

	"sanad.internal/internal/cluster"
	"sanad.internal/internal/forge"
	"sanad.internal/internal/journal"
	"sanad.internal/internal/metrics"
	"sanad.internal/internal/observer"
	"sanad.internal/internal/process"
)

func main() {
	var (
		address   = flag.String("forge", "http://127.0.0.1:3000", "address of the forge")
		tokenFile = flag.String("token-file", "", "file with the forge token of this process")
		database  = flag.String("database", "", "the journal, without the password")
		passFile  = flag.String("database-password-file", "", "file with the journal's password for this process")
		data      = flag.String("data", "", "folder for local clones, which can always be rebuilt")
		kube      = flag.String("kubernetes", "", "address of the API server")
		kubeCA    = flag.String("kubernetes-ca", "", "file with the certificate of the API server's authority")
		kubeToken = flag.String("kubernetes-token-file", "", "file with the token of this process's account in the cluster")
		interval  = flag.Duration("interval", 5*time.Second, "pause between two looks at a tenant")
		only      = flag.String("tenants", "", "comma-separated names, or every tenant")
		shows     = flag.String("metrics", "", "address where Prometheus can read the metrics, or none")
	)
	process.Main(func(ctx context.Context) error {
		for _, name := range []string{"database", "kubernetes", "data"} {
			if flag.Lookup(name).Value.String() == "" {
				return errors.New("the option -" + name + " is missing")
			}
		}
		token, err := process.Secret(*tokenFile)
		if err != nil {
			return err
		}
		book, err := journal.Open(ctx, *database, *passFile, "status-observer")
		if err != nil {
			return err
		}
		defer book.Close()
		way, err := cluster.Open(*kube, *kubeCA, *kubeToken)
		if err != nil {
			return err
		}
		config := observer.Config{Journal: book, Forge: forge.New(*address, token, 30*time.Second), Cluster: way, Data: *data, Interval: *interval}
		if *only != "" {
			config.Only = strings.Split(*only, ",")
		}
		metrics.Serve(ctx, *shows, metrics.Journal(book))
		slog.Info("started", "interval", interval.String())
		observer.New(config).Run(ctx)
		return nil
	})
}
