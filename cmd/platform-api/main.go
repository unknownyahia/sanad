// The platform API. It needs the journal's database and the keys of the identity provider,
// and nothing else. It has no way to the forge, to the cluster or to the recovery store.
package main

import (
	"context"
	"flag"

	"sanad.internal/internal/api"
	"sanad.internal/internal/identity"
	"sanad.internal/internal/journal"
	"sanad.internal/internal/metrics"
	"sanad.internal/internal/process"
)

func main() {
	var (
		listen   = flag.String("listen", "127.0.0.1:8081", "address to answer on")
		database = flag.String("database", "", "the journal, without the password")
		passFile = flag.String("database-password-file", "", "file with the journal's password for this process")
		issuer   = flag.String("issuer", "http://127.0.0.1:8080/realms/sanad", "the identity provider, exactly as its tokens name it")
		keys     = flag.String("keys-url", "", "where the identity provider's public keys are, as this process reaches it")
		audience = flag.String("audience", "sanad-api", "the name of this API in the access tokens")
		registry = flag.String("registry", "localhost:5001/approved/", "where approved images are")
		policy   = flag.String("policy", "", "commit that the running admission rules came from")
		forge    = flag.String("forge", "http://127.0.0.1:3000/", "address of the forge for a browser")
		shows    = flag.String("metrics", "", "address where Prometheus can read the metrics, or none")
	)
	process.Main(func(ctx context.Context) error {
		if *keys == "" {
			*keys = *issuer + "/protocol/openid-connect/certs"
		}
		book, err := journal.Open(ctx, *database, *passFile, "api")
		if err != nil {
			return err
		}
		defer book.Close()
		handler, err := api.New(api.Config{Journal: book, Identity: identity.New(*issuer, *keys, *audience), Registry: *registry, Policy: *policy, Forge: *forge})
		if err != nil {
			return err
		}
		metrics.Serve(ctx, *shows)
		return process.Serve(ctx, *listen, handler)
	})
}
