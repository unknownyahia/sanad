package mergeservice

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sanad.internal/internal/application/policy"
	"sanad.internal/internal/cluster"
	"sanad.internal/internal/journal"
	"sanad.internal/internal/journal/journaltest"
)

// ordered is a merge service with a real journal and a real ledger. An imitation of the API server
// holds the image list and one quota.
type ordered struct {
	*Service
	lab    *journaltest.Lab
	list   *fakeList
	alpha  journaltest.Tenant
	vera   string            // an administrator
	hard   map[string]string // the quota in the cluster
	before func()            // runs once, when the next quota arrives
	away   bool
}

func withOrders(t *testing.T) *ordered {
	t.Helper()
	s, list, _ := withApproval(t)
	o := &ordered{Service: s, lab: journaltest.New(t), list: list, hard: map[string]string{}}
	o.alpha, o.vera = o.lab.Tenant("alpha"), o.lab.Person("vera")
	o.lab.Exec(`INSERT INTO platform.administrators VALUES ($1::uuid)`, o.vera)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path != "/api/v1/namespaces/alpha/resourcequotas/tenant-quota":
			list.ServeHTTP(w, r)
		case o.away || r.Method != http.MethodPatch:
			http.Error(w, "not now", http.StatusServiceUnavailable)
		default:
			var change struct {
				Spec struct{ Hard map[string]string }
			}
			if err := json.NewDecoder(r.Body).Decode(&change); err != nil {
				t.Error(err)
			}
			for name, value := range change.Spec.Hard {
				o.hard[name] = value
			}
			if act := o.before; act != nil {
				o.before = nil
				act()
			}
		}
	}))
	t.Cleanup(server.Close)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("a token"), 0o600); err != nil {
		t.Fatal(err)
	}
	way, err := cluster.Open(server.URL, "", token)
	if err != nil {
		t.Fatal(err)
	}
	s.Journal, s.Cluster = o.lab.MergeService, way
	return o
}

func (o *ordered) quota(t *testing.T, pods int) {
	t.Helper()
	if found, err := o.lab.API.SetQuota(t.Context(), "alpha", policy.Quota{Pods: pods, Millicores: 1500, Mebibytes: 768}, o.vera); err != nil || !found {
		t.Fatal(found, err)
	}
}

func (o *ordered) left(t *testing.T) (images, tenants int) {
	t.Helper()
	revoke, quotas, err := o.lab.MergeService.Orders(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return len(revoke), len(quotas)
}

func TestARevocationThatSomebodyAskedForReachesTheLedgerAndTheCluster(t *testing.T) {
	o, digest := withOrders(t), strings.Repeat("d", 64)
	o.lab.Exec(`UPDATE platform.platform_state SET write_mode = 'recovery'`) // it does not wait for the end of a restore
	if asked, err := o.lab.API.RequestRevocation(t.Context(), digest, o.vera, "a leak"); err != nil || !asked {
		t.Fatal(asked, err)
	}
	for range 2 {
		if err := o.orders(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if state, err := o.Ledger.Image(t.Context(), digest); err != nil || state != "revoked" {
		t.Errorf("the ledger says %q, %v", state, err)
	}
	if o.list.data[digest] != "revoked" || o.list.version != 1 {
		t.Errorf("the cluster has %q after %d changes", o.list.data[digest], o.list.version)
	}
	if found, err := o.lab.API.Revocation(t.Context(), digest); err != nil || !found.InForce || found.By != "vera" || found.Comment != "a leak" {
		t.Errorf("the journal has %+v, %v", found, err)
	}
}

func TestAQuotaIsInForceWhenTheClusterHasIt(t *testing.T) {
	o := withOrders(t)
	o.hard["services"] = "20" // no number of an administrator, so it stays
	o.quota(t, 7)
	o.before = func() { o.quota(t, 8) } // somebody sets another one while the first is on its way
	if err := o.orders(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, quotas := o.left(t); quotas != 1 || o.hard["pods"] != "7" {
		t.Errorf("the cluster has %s Pods, and %d quotas are left", o.hard["pods"], quotas)
	}
	if err := o.orders(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"pods": "8", "requests.cpu": "1500m", "limits.cpu": "3000m", "requests.memory": "768Mi", "limits.memory": "768Mi", "services": "20"}
	for name, value := range want {
		if o.hard[name] != value {
			t.Errorf("the cluster allows %s of %s, not %s", o.hard[name], name, value)
		}
	}
	if _, quotas := o.left(t); quotas != 0 {
		t.Errorf("%d quotas are left", quotas)
	}
}

func TestOneOrderDoesNotWaitForAnother(t *testing.T) {
	o, digests := withOrders(t), []string{strings.Repeat("d", 64), strings.Repeat("e", 64)}
	for _, digest := range digests {
		if _, err := o.lab.API.RequestRevocation(t.Context(), digest, o.vera, "a leak"); err != nil {
			t.Fatal(err)
		}
	}
	o.quota(t, 7)
	o.away = true
	if err := o.orders(t.Context()); err == nil || !strings.Contains(err.Error(), "the quota of alpha") {
		t.Errorf("the error is %v", err)
	}
	if images, quotas := o.left(t); images != 0 || quotas != 1 {
		t.Errorf("%d revocations and %d quotas are left", images, quotas)
	}
	o.away = false
	if err := o.orders(t.Context()); err != nil {
		t.Error(err)
	}
	found, err := o.lab.API.Revocations(t.Context(), nil, 10)
	if err != nil || len(found) != 2 || slices.ContainsFunc(found, func(r journal.Revocation) bool { return !r.InForce }) {
		t.Errorf("%+v, %v", found, err)
	}
}
