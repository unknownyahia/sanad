package mergeservice

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"sanad.internal/internal/metrics"
)

// carryOut does what an administrator has asked for through the API, which itself reaches neither
// the ledger nor the cluster. An image is revoked in both, and a new quota gets into the cluster.
//
// It also works while the platform is paused or being restored. It runs beside the looks at the
// repositories, because the recovery store can take long to answer.
func (s *Service) carryOut(ctx context.Context) {
	if !s.ordering.TryLock() {
		return // the last round is not over
	}
	s.background.Go(func() {
		defer s.ordering.Unlock()
		if err := s.orders(ctx); err == nil {
			metrics.Finished("orders", "")
		} else if ctx.Err() == nil {
			slog.Warn("cannot carry out everything that an administrator has asked for", "error", err.Error())
		}
	})
}

// orders tries each one, whatever has become of the others.
func (s *Service) orders(ctx context.Context) error {
	revoke, quotas, err := s.Journal.Orders(ctx)
	if err != nil {
		return err
	}
	var failed []error
	for _, order := range revoke {
		if err := s.Revoke(ctx, order.Digest, order.Reason, order.By); err != nil {
			failed = append(failed, fmt.Errorf("revoke %s: %w", order.Digest, err))
		}
	}
	for _, t := range quotas {
		err := s.Cluster.SetQuota(ctx, t.Namespace, t.Hard())
		if err == nil {
			var reached bool
			if reached, err = s.Journal.QuotaReached(ctx, t); reached {
				slog.Info("brought a quota into the cluster", "tenant", t.Name, "pods", t.Pods, "cpu_millicores", t.Millicores, "memory_mebibytes", t.Mebibytes)
			}
		}
		if err != nil {
			failed = append(failed, fmt.Errorf("the quota of %s: %w", t.Name, err))
		}
	}
	return errors.Join(failed...)
}
