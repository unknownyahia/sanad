package gitworker

import (
	"testing"
	"time"
)

// Everything else about this package needs the forge. tests/m2/m2_04_git_worker.py stops
// the worker at every step.
func TestTheDelayDoublesUpToFiveMinutes(t *testing.T) {
	want := []time.Duration{5, 5, 10, 20, 40, 80, 160, 300, 300}
	for attempts, seconds := range want {
		if got := delay(attempts); got != seconds*time.Second {
			t.Errorf("after %d attempts: %v", attempts, got)
		}
	}
	if got := delay(1_000_000); got != 5*time.Minute {
		t.Errorf("after a million attempts: %v", got)
	}
}
