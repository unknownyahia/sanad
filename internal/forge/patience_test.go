package forge

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

func TestWorkIsRepeatedOnlyWhileTheForgeIsAway(t *testing.T) {
	away, refused := fmt.Errorf("setting up: %w", &StatusError{Status: 502}), &StatusError{Status: 403}
	for name, c := range map[string]struct {
		answers []error // the last one is given again and again
		calls   int
		told    int
		ends    error
	}{
		"it answers at once":               {[]error{nil}, 1, 0, nil},
		"it is copied for three seconds":   {[]error{away, away, away, nil}, 4, 1, nil},
		"it refuses, and will do it again": {[]error{refused}, 1, 0, refused},
		"it is back and refuses":           {[]error{away, refused}, 2, 1, refused},
		"it stays away":                    {[]error{away}, 61, 1, away},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls, told := 0, 0
				err := Patiently(t.Context(), time.Minute, func() { told++ }, func() error {
					calls++
					return c.answers[min(calls, len(c.answers))-1]
				})
				if err != c.ends || calls != c.calls || told != c.told {
					t.Errorf("%d calls, told %d times, and it ended with %v", calls, told, err)
				}
			})
		})
	}
}

func TestSomebodyWhoWaitsForTheForgeCanGiveUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
		defer stop()
		began := time.Now()
		err := Patiently(ctx, time.Minute, func() {}, func() error { return errAway })
		if !errors.Is(err, errAway) || time.Since(began) != 5*time.Second {
			t.Errorf("after %v: %v", time.Since(began), err)
		}
	})
}
