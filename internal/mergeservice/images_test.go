package mergeservice

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"sanad.internal/internal/cluster"
	"sanad.internal/internal/images"
	"sanad.internal/internal/ledger"
)

// fakeList stands in for the API server. Like the real one, it refuses a change that was
// made for an older version of the object. M0-09 shows the same on the real one.
type fakeList struct {
	sync.Mutex
	data    map[string]string
	version int
	before  func() // runs once, when the next change arrives
}

func (f *fakeList) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if act := f.before; act != nil && r.Method == http.MethodPatch {
		f.before = nil
		act()
	}
	f.Lock()
	defer f.Unlock()
	if r.Method == http.MethodPatch {
		var change struct {
			Metadata struct{ ResourceVersion string }
			Data     map[string]string
		}
		if err := json.NewDecoder(r.Body).Decode(&change); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if v := change.Metadata.ResourceVersion; v != "" && v != strconv.Itoa(f.version) {
			http.Error(w, "the object has been modified", http.StatusConflict)
			return
		}
		f.set(change.Data)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"metadata": map[string]any{"resourceVersion": strconv.Itoa(f.version)}, "data": f.data})
}

func (f *fakeList) set(data map[string]string) {
	for digest, state := range data {
		f.data[digest] = state
	}
	f.version++
}

// withApproval returns a service, and a digest that only the ledger knows as approved.
func withApproval(t *testing.T) (*Service, *fakeList, string) {
	t.Helper()
	ctx := context.Background()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	remote, digest := filepath.Join(t.TempDir(), "remote.git"), strings.Repeat("a", 64)
	if err := ledger.Create(ctx, remote, "lab"); err != nil {
		t.Fatal(err)
	}
	records, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "copy.git"), remote, "lab")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := records.RecordImage(ctx, digest, "approved", nil); err != nil {
		t.Fatal(err)
	}
	list := &fakeList{data: map[string]string{}}
	server := httptest.NewServer(list)
	t.Cleanup(server.Close)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("a token"), 0o600); err != nil {
		t.Fatal(err)
	}
	way, err := cluster.Open(server.URL, "", token)
	if err != nil {
		t.Fatal(err)
	}
	return New(Config{Ledger: records, Cluster: way}), list, digest
}

func TestARevocationDuringAnApprovalIsNeverOverwritten(t *testing.T) {
	ctx := context.Background()
	s, list, digest := withApproval(t)
	list.before = func() {
		// The operator revokes: the ledger first, then the list.
		if _, err := s.Ledger.RecordImage(ctx, digest, "revoked", nil); err != nil {
			t.Error(err)
		}
		list.Lock()
		defer list.Unlock()
		list.set(map[string]string{digest: "revoked"})
	}
	decision, err := s.decide(ctx, "localhost:5001/approved/demo@sha256:"+digest, false)
	if err != nil || decision != "image_revoked" {
		t.Errorf("the decision is %q, %v", decision, err)
	}
	if list.data[digest] != "revoked" {
		t.Errorf("admission reads %q for a revoked image", list.data[digest])
	}
}

func TestAnApprovalReachesTheListOnce(t *testing.T) {
	s, list, digest := withApproval(t)
	for range 3 {
		if decision, err := s.decide(context.Background(), "localhost:5001/approved/demo@sha256:"+digest, false); err != nil || decision != "approved" {
			t.Errorf("the decision is %q, %v", decision, err)
		}
	}
	if list.data[digest] != "approved" || list.version != 1 {
		t.Errorf("the list has %q after %d changes", list.data[digest], list.version)
	}
}

func TestOnlyAWellFormedImageNameIsLookedAt(t *testing.T) {
	s := New(Config{}) // any use of the ledger, the cluster or cosign would fail in another way
	digest := strings.Repeat("c", 64)
	for _, image := range []string{"", "localhost:5001/approved/demo:latest", "localhost:5001/approved/demo@sha256:abc",
		"localhost:5001/approved/demo@sha256:" + strings.Repeat("../x", 16), // it becomes a file name in the ledger
		"--key=another.pub@sha256:" + digest, "localhost:5001/approved/demo --key=another.pub@sha256:" + digest, "@sha256:" + digest} {
		if _, err := images.Digest(image); err == nil {
			t.Errorf("%q was accepted", image)
		}
		if decision, err := s.decide(context.Background(), image, false); err == nil || decision != "" {
			t.Errorf("%q: %q, %v", image, decision, err)
		}
	}
}
