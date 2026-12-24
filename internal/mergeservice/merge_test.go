package mergeservice

import (
	"testing"

	"sanad.internal/internal/forge"
)

// The messages are the ones that Forgejo 15.0.14 gave in M0-04 to M0-09.
func TestARefusalSaysWhoHasToAct(t *testing.T) {
	for _, c := range []struct {
		status        int
		message, want string
	}{
		{405, "not allowed to merge [reason: Does not have enough approvals]", "awaiting_review"},
		// The approval disappeared, or the head changed, while the forge was already merging.
		{409, "PushRejected with remote message: Forgejo: Not allowed to push to protected branch main and pr #2705 is not ready to be merged: not allowed to merge [reason: Does not have enough approvals]", "awaiting_review"},
		{405, "Please try again later", "repository_busy"},
		{409, "head out of date", "proposal_changed"},
		{405, "User not allowed to merge PR", "forge_unavailable"},
	} {
		if got := refusal(&forge.StatusError{Status: c.status, Message: c.message}); got != c.want {
			t.Errorf("%d %s: got %s, want %s", c.status, c.message, got, c.want)
		}
	}
}
