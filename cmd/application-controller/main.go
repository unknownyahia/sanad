// The application controller turns approved Applications into running resources. It needs
// the Kubernetes API and nothing else, so running apps do not depend on the rest of the
// platform.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metrics "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"sanad.internal/api/v1alpha1"
	"sanad.internal/internal/application/reconcile"
)

func main() {
	var (
		namespace = flag.String("namespace", "platform-system", "namespace of the lease that the leader holds")
		metric    = flag.String("metrics", ":8080", "address for the metrics")
		probes    = flag.String("probes", ":8081", "address for the health checks")
	)
	flag.Parse()
	handler := slog.NewJSONHandler(os.Stderr, nil)
	slog.SetDefault(slog.New(handler))
	klog.SetSlogLogger(slog.Default())
	ctrl.SetLogger(logr.FromSlogHandler(handler))
	if err := run(ctrl.SetupSignalHandler(), *namespace, *metric, *probes); err != nil {
		slog.Error("the controller stops", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, namespace, metric, probes string) error {
	scheme := runtime.NewScheme()
	if err := errors.Join(clientgoscheme.AddToScheme(scheme), v1alpha1.AddToScheme(scheme)); err != nil {
		return err
	}
	config, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	// A leader that fails holds its lease for 15 more seconds at most, and a waiting replica
	// asks every 2 seconds. That leaves most of the 60 seconds that a failover may take for
	// the work itself.
	//
	// LeaderElectionReleaseOnCancel stays off, although it would save these seconds when the
	// leader is stopped properly. A leader that was paused and is then told to stop would give
	// back the lease that the other replica holds by now, because client-go does not compare
	// the holder before it writes. For some seconds, two replicas would lead.
	mgr, err := ctrl.NewManager(config, ctrl.Options{
		Scheme:                  scheme,
		Metrics:                 metrics.Options{BindAddress: metric},
		HealthProbeBindAddress:  probes,
		LeaderElection:          true,
		LeaderElectionID:        "application-controller",
		LeaderElectionNamespace: namespace,
		LeaseDuration:           new(15 * time.Second),
		RenewDeadline:           new(10 * time.Second),
		RetryPeriod:             new(2 * time.Second),
	})
	if err != nil {
		return err
	}
	if err := reconcile.Setup(ctx, mgr, v1alpha1.TenantLabel); err != nil {
		return err
	}
	// A replica is ready when it has read the namespaces, whether it leads or not. A new
	// version that cannot do that never replaces a working one.
	var synced atomic.Bool
	if err := mgr.Add(everywhere{func(context.Context) error { synced.Store(true); return nil }}); err != nil {
		return err
	}
	ready := func(*http.Request) error {
		if !synced.Load() {
			return errors.New("the namespaces have not been read yet")
		}
		return nil
	}
	if err := errors.Join(mgr.AddHealthzCheck("alive", healthz.Ping), mgr.AddReadyzCheck("synced", ready)); err != nil {
		return err
	}
	return mgr.Start(ctx)
}

// everywhere runs on every replica, after the caches are full.
type everywhere struct{ manager.RunnableFunc }

func (everywhere) NeedLeaderElection() bool { return false }
