package mergeservice

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	"sanad.internal/internal/cluster"
	"sanad.internal/internal/images"
	"sanad.internal/internal/journal"
	"sanad.internal/internal/ledger"
)

// decide is step 4. It returns "approved", or the reason why this image must not be deployed.
// An error says that there is no answer yet, for example because the registry is away.
//
// Admission in the cluster reads the decisions from a list, and the recovery ledger can
// rebuild that list. So a decision goes into the ledger first. A revocation does the same.
// That is why the list's version is read before the ledger. If the image is revoked after
// that, the list has another version, and the API server refuses to put "approved" over the
// revocation.
//
// again asks for a new check of an image that was approved before. A rollback needs that. Its
// image can be old, and the registry may have lost it, or the platform may trust other keys now.
func (s *Service) decide(ctx context.Context, image string, again bool) (string, error) {
	digest, err := images.Digest(image)
	if err != nil {
		return "", err
	}
	for range 5 {
		listed, version, err := s.Cluster.Entries(ctx, decisions)
		if err != nil {
			return "", err
		}
		state, err := s.Ledger.Image(ctx, digest)
		if err != nil {
			return "", err
		}
		if state == "revoked" {
			return "image_revoked", nil
		}
		if state == "" || again {
			if wrong, err := s.Images.Check(ctx, image); err != nil {
				return "", err
			} else if wrong != "" {
				slog.Info("cannot approve an image", "image", image, "because", wrong)
				return "policy_blocked", nil
			}
			// A release that has merged must never need an image that only the registry has. With
			// again, this also shows that the registry still has every part of it.
			if err := s.copy(ctx, image, again); err != nil {
				return "", err
			}
			again = false
		}
		if state == "" {
			if _, err := s.Ledger.RecordImage(ctx, digest, "approved", map[string]any{"image": image, "signer": filepath.Base(s.Images.Key), "builder": s.Images.Builder}); errors.Is(err, ledger.ErrRefused) && !errors.Is(err, ledger.ErrBehind) {
				continue // somebody else has decided in the meantime
			} else if err != nil {
				return "", err
			}
			slog.Info("approved an image", "image", image)
		}
		// The list can lack an approval that the ledger has, because a crash came in between.
		if listed[digest] == "approved" {
			return "approved", nil
		}
		err = s.Cluster.SetEntries(ctx, decisions, version, map[string]string{digest: "approved"})
		if cluster.IsConflict(err) {
			continue
		} else if err != nil {
			return "", err
		}
		return "approved", nil
	}
	return "", errors.New("the list of image decisions keeps changing")
}

const (
	// A large image takes minutes. Other operations of the tenant do not wait for it, and
	// the people who do can read why.
	patience  = 5 * time.Second
	copyLimit = 15 * time.Minute
)

// wanted names a job. One that reads the image again proves more than one that may find a
// copy and stop, so they are not the same.
type wanted struct {
	image string
	again bool
}

// job is a copy that is on its way.
type job struct {
	done chan struct{}
	err  error // when done is closed
}

// copy brings an image to the recovery store. If that takes long, it goes on in the
// background, and the next look asks again.
func (s *Service) copy(ctx context.Context, image string, again bool) error {
	key := wanted{image, again}
	s.turn.Lock()
	running := s.copies[key]
	if running == nil {
		running = &job{done: make(chan struct{})}
		s.copies[key] = running
		s.background.Go(func() {
			limited, cancel := context.WithTimeout(ctx, copyLimit)
			defer cancel()
			started := time.Now()
			if running.err = s.Images.Copy(limited, image, again); running.err == nil {
				slog.Info("copied an image to the recovery store", "image", image, "seconds", int(time.Since(started).Seconds()))
			}
			close(running.done)
		})
	}
	s.turn.Unlock()
	select {
	case <-running.done:
		s.turn.Lock()
		if s.copies[key] == running { // two tenants can wait for the same copy
			delete(s.copies, key) // after a failure, the next look begins again
		}
		s.turn.Unlock()
		return running.err
	case <-time.After(patience):
		return errors.New("it is still being copied to the recovery store")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// compareCopies makes up for copies that are missing. Somebody can have deleted one on the
// recovery store.
func (s *Service) compareCopies(ctx context.Context) error {
	there, err := s.Images.Copied(ctx)
	if err != nil {
		return err
	}
	states, err := s.Ledger.ImageDecisions(ctx)
	if err != nil {
		return err
	}
	names, err := s.Journal.Images(ctx)
	if err != nil {
		return err
	}
	var missing []error
	for digest, state := range states {
		if state != "approved" || there[digest] || ctx.Err() != nil {
			continue
		}
		if names[digest] == "" {
			missing = append(missing, fmt.Errorf("%s, which no request names", digest))
			continue
		}
		limited, cancel := context.WithTimeout(ctx, copyLimit)
		if err := s.Images.Copy(limited, names[digest], false); err != nil {
			missing = append(missing, fmt.Errorf("%s: %w", names[digest], err))
		}
		cancel()
	}
	if len(missing) > 0 {
		return fmt.Errorf("%d approved images have no copy, the first is %w", len(missing), missing[0])
	}
	return nil
}

// Revoke takes back what was decided about an image, or decides it in advance. That is
// final. The Pods that run go on, and the cluster refuses every new one. by is the principal of
// the administrator who asked for it, or "" for the operator's command.
func (s *Service) Revoke(ctx context.Context, digest, why, by string) error {
	for range 5 {
		listed, version, err := s.Cluster.Entries(ctx, decisions)
		if err != nil {
			return err
		}
		state, err := s.Ledger.Image(ctx, digest)
		if err != nil {
			return err
		}
		if state != "revoked" {
			details := map[string]any{"reason": why}
			if by != "" {
				details["by"] = by
			}
			if _, err := s.Ledger.RecordImage(ctx, digest, "revoked", details); err != nil {
				return err
			}
			slog.Info("revoked an image", "digest", digest, "before", state, "reason", why)
		}
		if listed[digest] != "revoked" {
			if err := s.Cluster.SetEntries(ctx, decisions, version, map[string]string{digest: "revoked"}); cluster.IsConflict(err) {
				continue
			} else if err != nil {
				return err
			}
		}
		_, err = s.Journal.NoteRevoked(ctx, []string{digest}) // last, because the cluster is in more of a hurry
		return err
	}
	return errors.New("the list of image decisions keeps changing")
}

// stillApproved is part of the last look.
func (s *Service) stillApproved(ctx context.Context, image string) (bool, error) {
	digest, err := images.Digest(image)
	if err != nil {
		return false, err
	}
	state, err := s.Ledger.Image(ctx, digest)
	return state == "approved", err
}

func imageOf(op journal.Operation) (string, error) {
	spec, err := op.Application()
	return spec.Image, err
}
