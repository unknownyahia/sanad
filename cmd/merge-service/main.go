// The merge service is the only process that changes main in a tenant's repository. It also
// writes the recovery ledger and the two lists that admission in the cluster reads. No other
// process holds its credentials.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"sanad.internal/internal/cluster"
	"sanad.internal/internal/forge"
	"sanad.internal/internal/images"
	"sanad.internal/internal/journal"
	"sanad.internal/internal/ledger"
	"sanad.internal/internal/mergeservice"
	"sanad.internal/internal/metrics"
	"sanad.internal/internal/process"
	"sanad.internal/internal/remote"
)

func main() {
	var (
		address     = flag.String("forge", "http://127.0.0.1:3000", "address of the forge")
		tokenFile   = flag.String("token-file", "", "file with the forge token of this process")
		database    = flag.String("database", "", "the journal, without the password")
		passFile    = flag.String("database-password-file", "", "file with the journal's password for this process")
		data        = flag.String("data", "", "folder for local clones, which can always be rebuilt")
		records     = flag.String("ledger", "", "the recovery ledger: a folder, or USER@HOST:FOLDER")
		environment = flag.String("environment", "lab", "the environment that the ledger has to belong to")
		mirrors     = flag.String("mirrors", "", "folder on the recovery store with a copy of every tenant's repository")
		kube        = flag.String("kubernetes", "", "address of the API server")
		kubeCA      = flag.String("kubernetes-ca", "", "file with the certificate of the API server's authority")
		kubeToken   = flag.String("kubernetes-token-file", "", "file with the token of this process's account in the cluster")
		policy      = flag.String("policy", "", "commit that the running admission rules came from")
		registry    = flag.String("registry", "localhost:5001/approved/", "where approved images are")
		imageKey    = flag.String("image-key", "", "public key of the release signer")
		builder     = flag.String("image-builder", "", "the build service that the provenance of every image has to name")
		copies      = flag.String("images", "", "folder on the recovery store with a copy of every approved image")
		login       = flag.String("recovery-login", "", "folder with this process's own key for a recovery store on another computer")
		listen      = flag.String("listen", "", "address for the forge's notifications. Without it, every change waits for the next look.")
		secretFile  = flag.String("notification-secret-file", "", "file with the secret that signs the notifications")
		interval    = flag.Duration("interval", 5*time.Second, "pause between two looks at a repository")
		// M0-06 measured how late a merge can appear.
		timeout = flag.Duration("merge-timeout", time.Minute, "how long an unanswered merge may still appear on main")
		drain   = flag.Duration("drain", time.Minute, "the --request-timeout of the API server, which an archive waits for")
		once    = flag.Bool("once", false, "look at every repository once, then exit")
		only    = flag.String("tenants", "", "comma-separated names, or every tenant")
		revoke  = flag.String("revoke", "", "revoke this image or digest, then exit. That is final.")
		why     = flag.String("reason", "", "why the image is revoked")
		shows   = flag.String("metrics", "", "address where Prometheus can read the metrics, or none")
	)
	process.Main(func(ctx context.Context) error {
		for _, name := range []string{"ledger", "mirrors", "images", "kubernetes", "image-key", "image-builder", "policy", "data"} {
			if flag.Lookup(name).Value.String() == "" {
				return errors.New("the option -" + name + " is missing")
			}
		}
		folder, err := remote.Parse(*copies)
		if err != nil {
			return err
		}
		if folder.Host != "" {
			// Without it, this process would sign in like the user who runs it, who has a shell there.
			if *login == "" {
				return errors.New("the option -recovery-login is missing, and the recovery store is on another computer")
			}
			folder.Login = remote.Login(*login)
			if err := os.Setenv("GIT_SSH_COMMAND", folder.Login.Git()); err != nil { // for the ledger and the mirrors
				return err
			}
		}
		token, err := process.Secret(*tokenFile)
		if err != nil {
			return err
		}
		book, err := journal.Open(ctx, *database, *passFile, "merge-service")
		if err != nil {
			return err
		}
		defer book.Close()
		way, err := cluster.Open(*kube, *kubeCA, *kubeToken)
		if err != nil {
			return err
		}
		if *revoke == "" && !*once {
			metrics.Serve(ctx, *shows)
			metrics.Expect("tenants", "") // waiting for the ledger below can take forever, and somebody has to notice
		}
		trusted, err := openLedger(ctx, book, filepath.Join(*data, "ledger.git"), *records, *environment)
		if err != nil {
			return err
		}
		config := mergeservice.Config{Journal: book, Forge: forge.New(*address, token, 30*time.Second), Ledger: trusted, Cluster: way,
			Data: *data, Mirrors: strings.TrimSuffix(*mirrors, "/"), Policy: *policy, Registry: *registry,
			Images:   images.Keeper{Key: *imageKey, Builder: *builder, Copies: folder, Work: filepath.Join(*data, "images")},
			Interval: *interval, MergeTimeout: *timeout, Drain: *drain}
		if *only != "" {
			config.Only = strings.Split(*only, ",")
		}
		s := mergeservice.New(config)
		if *revoke != "" {
			return revokeImage(ctx, s, book, *revoke, *why)
		}
		if *once {
			return s.Once(ctx)
		}
		if *listen != "" {
			secret, err := process.Secret(*secretFile)
			if err != nil {
				return err
			}
			routes := http.NewServeMux()
			routes.Handle("POST /notifications", s.Notifications(secret))
			go func() {
				if err := process.Serve(ctx, *listen, routes); err != nil {
					slog.Error("cannot take notifications", "error", err.Error()) // every change now waits for the next look
				}
			}()
		}
		slog.Info("started", "merge_timeout", timeout.String())
		s.Run(ctx)
		return nil
	})
}

// revokeImage is what the operator runs beside the service, in a data folder of its own. The usual
// way is the command sanad admin revoke. This one also works without the API, and it names no person.
func revokeImage(ctx context.Context, s *mergeservice.Service, book *journal.Journal, image, why string) error {
	// A person reads what this prints. The ledger keeps the revocation and its reason.
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
	if why == "" {
		return errors.New("the option -reason is missing")
	}
	if strings.HasPrefix(image, "sha256:") {
		image = "any@" + image
	}
	digest, err := images.Digest(image)
	if err != nil {
		return err
	}
	if err := s.Revoke(ctx, digest, why, ""); err != nil {
		return fmt.Errorf("the image is not revoked everywhere yet, so repeat this: %w", err)
	}
	fmt.Printf("sha256:%s is revoked. No new Pod can start with it.\n", digest)
	found, err := book.Revocation(ctx, digest)
	if err != nil {
		return fmt.Errorf("the image is revoked, but nobody can say which apps need it: %w", err)
	}
	var apps []string
	for _, app := range found.Apps {
		apps = append(apps, app.Tenant+"/"+app.App)
	}
	if len(apps) == 0 {
		fmt.Println("No app needs it.")
		return nil
	}
	fmt.Printf("These apps need a release with another image: %s\n", strings.Join(apps, ", "))
	return nil
}

// fits compares the ledger with the journal. Whoever has started this process with an old copy
// of either of them must not go on.
func fits(ctx context.Context, book *journal.Journal, found *ledger.Ledger) error {
	settings, err := book.Settings(ctx)
	if err != nil {
		return err
	}
	if err := found.Require(ctx, settings.LedgerCommit); err != nil {
		return err
	}
	epoch, err := found.Epoch(ctx)
	if err == nil && epoch != settings.Epoch {
		err = fmt.Errorf("%w: its recovery epoch is %s, and the journal's is %s", ledger.ErrRefused, epoch, settings.Epoch)
	}
	return err
}

// openLedger waits until the recovery store answers. It fails only if the ledger must not be
// used, and then it also stops all new work.
func openLedger(ctx context.Context, book *journal.Journal, folder, address, environment string) (*ledger.Ledger, error) {
	for {
		found, err := ledger.Open(ctx, folder, address, environment)
		if err == nil {
			err = fits(ctx, book, found)
		}
		if err == nil {
			return found, nil
		}
		if errors.Is(err, ledger.ErrRefused) {
			if _, stopped := book.RestrictWrites(ctx, err.Error()); stopped != nil {
				slog.Error("cannot switch to restricted mode", "error", stopped.Error())
			}
		}
		if errors.Is(err, ledger.ErrRefused) || ctx.Err() != nil {
			return nil, err
		}
		slog.Warn("waits for the recovery ledger and the journal", "error", err.Error())
		if !process.Sleep(ctx, 5*time.Second) {
			return nil, ctx.Err()
		}
	}
}
