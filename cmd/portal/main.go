// The web portal. It needs the platform's API and the identity provider, and has no way to any
// other part. All sessions are in its memory, so everybody signs in again after it was stopped.
package main

import (
	"context"
	"flag"
	"net/http"
	"time"

	"sanad.internal/internal/metrics"
	"sanad.internal/internal/portal"
	"sanad.internal/internal/process"
)

func main() {
	var (
		listen   = flag.String("listen", "127.0.0.1:8082", "address to answer on")
		address  = flag.String("address", "http://localhost:8082", "the portal's address as a browser reaches it")
		api      = flag.String("api", "http://127.0.0.1:8081", "the platform's API")
		issuer   = flag.String("issuer", "http://127.0.0.1:8080/realms/sanad", "the identity provider, exactly as its tokens name it")
		client   = flag.String("client", "sanad-portal", "the portal's name at the identity provider")
		secret   = flag.String("client-secret-file", "", "file with the portal's password there")
		registry = flag.String("registry", "localhost:5001/approved/", "where approved images are")
		graphs   = flag.String("graphs", "", "address of the dashboards for a browser, or none")
		shows    = flag.String("metrics", "", "address where Prometheus can read the metrics, or none")
	)
	process.Main(func(ctx context.Context) error {
		password, err := process.Secret(*secret)
		if err != nil {
			return err
		}
		handler, err := portal.New(portal.Config{API: *api, Address: *address, Issuer: *issuer, Client: *client, Secret: password, Registry: *registry, Graphs: *graphs,
			HTTP: &http.Client{Timeout: 15 * time.Second}})
		if err != nil {
			return err
		}
		metrics.Serve(ctx, *shows)
		return process.Serve(ctx, *listen, handler)
	})
}
