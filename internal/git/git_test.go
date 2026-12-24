package git

import (
	"context"
	"net"
	"testing"
	"time"
)

// A server that has the connection and says nothing is worse than one that is away. The part
// of Git that waits for it is a process of its own, which outlives the one that was stopped.
func TestACommandEndsWithItsContext(t *testing.T) {
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	repo, err := Init(t.Context(), t.TempDir()+"/r.git")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	started, ended := time.Now(), make(chan error, 1)
	go func() {
		_, err := repo.Git(ctx, "ls-remote", "http://"+silent.Addr().String()+"/apps.git")
		ended <- err
	}()
	select {
	case err := <-ended:
		if err == nil || time.Since(started) < 400*time.Millisecond {
			t.Errorf("it ended after %s with %v", time.Since(started), err)
		}
	case <-time.After(10 * time.Second):
		t.Error("it still runs ten seconds after its time was over")
	}
}
