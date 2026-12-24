package onboarding

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"sanad.internal/internal/forge"
)

// scopes of the token that each process gets. The rights in a repository limit it further.
var scopes = map[string]string{"git-worker": "write:repository", "merge-service": "write:repository", "status-observer": "read:repository"}

// Accounts gives each process of the platform its own account in the forge, and a token in a
// file of the folder. A token that still works stays.
func (s Setup) Accounts(ctx context.Context, folder string) error {
	for name, scope := range scopes {
		if _, err := s.account(ctx, name); err != nil {
			return err
		}
		file := filepath.Join(folder, name+".token")
		if text, err := os.ReadFile(file); err == nil {
			if works, err := forge.New(s.Forge.Base, strings.TrimSpace(string(text)), time.Minute).Works(ctx); err != nil {
				return err
			} else if works {
				continue
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		token, err := s.Admin.CreateToken(ctx, name, "The platform", "", scope)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(folder, 0o700); err != nil {
			return err
		}
		fresh, err := os.CreateTemp(folder, name+"-*") // only this user can read it
		if err != nil {
			return err
		}
		_, err = fresh.WriteString(token + "\n")
		if err = errors.Join(err, fresh.Close()); err == nil {
			err = os.Rename(fresh.Name(), file)
		}
		if err != nil {
			return errors.Join(err, os.Remove(fresh.Name()))
		}
		s.Say("forge: %s has a new token", name)
	}
	return nil
}
