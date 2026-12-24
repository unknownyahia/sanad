package metrics_test

import (
	"context"
	"io"
	"maps"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"sanad.internal/internal/journal"
	"sanad.internal/internal/journal/journaltest"
	"sanad.internal/internal/metrics"
)

// gather returns every figure of a collector, as "name{label=value}" and its value.
func gather(t *testing.T, from prometheus.Collector) map[string]float64 {
	t.Helper()
	registry := prometheus.NewRegistry()
	registry.MustRegister(from)
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]float64{}
	for _, family := range families {
		for _, m := range family.Metric {
			var labels []string
			for _, l := range m.Label {
				labels = append(labels, l.GetName()+"="+l.GetValue())
			}
			name := strings.TrimPrefix(family.GetName(), "sanad_")
			if len(labels) > 0 {
				name += "{" + strings.Join(labels, ",") + "}"
			}
			out[name] = m.GetGauge().GetValue() + m.GetCounter().GetValue()
		}
	}
	return out
}

// has compares some figures. An age may be a little more than expected.
func has(t *testing.T, got map[string]float64, want map[string]float64) {
	t.Helper()
	for name, value := range want {
		found, there := got[name]
		if late := found - value; !there || late < 0 || late > 0 && !strings.Contains(name, "seconds") || late > 20 {
			t.Errorf("%s is %v (%v), and not %v", name, found, there, value)
		}
	}
}

func TestTheJournalInFigures(t *testing.T) {
	lab := journaltest.New(t)
	figures := metrics.Journal(lab.Observer)

	// An empty journal. What nothing is in comes with a zero, so a missing figure always means that nobody could ask.
	got := gather(t, figures)
	has(t, got, map[string]float64{"write_mode{mode=open}": 1, "write_mode{mode=restricted}": 0, "operations{state=Accepted}": 0, "operations{state=Blocked}": 0,
		"operation_state_age_seconds{state=Merging}": 0, "unfinished_release_age_seconds": 0, "jobs{kind=propose}": 0, "job_age_seconds{kind=close_proposal}": 0,
		"oldest_write_transaction_seconds": 0, "audit_events_hidden": 0})
	if _, there := got["operations{state=Ready}"]; there || got["journal_bytes"] < 1e6 {
		t.Errorf("got %v", got)
	}

	alpha, beta := lab.Tenant("alpha"), lab.Tenant("beta")
	accept := func(tenant journaltest.Tenant, app string) string {
		id, result, err := lab.API.Accept(t.Context(), tenant.Request(app, "create"))
		if err != nil || result != "created" {
			t.Fatal(result, err)
		}
		return id
	}
	first, second, third := accept(alpha, "web"), accept(alpha, "api"), accept(beta, "web")
	// Time passes for the first one. An explanation is an event as well, and changes nothing about how long it waits.
	lab.Exec(`ALTER TABLE platform.operation_events DISABLE TRIGGER operation_events_append_only`)
	lab.Exec(`UPDATE platform.operation_events SET occurred_at = occurred_at - interval '10 minutes' WHERE operation_id = $1::uuid`, first)
	lab.Exec(`UPDATE platform.operations SET created_at = created_at - interval '10 minutes' WHERE id = $1::uuid`, first)
	if changed, err := lab.GitWorker.Explain(t.Context(), first, "Accepted", "forge_unavailable", nil); err != nil || !changed {
		t.Fatal(changed, err)
	}
	if result, err := lab.API.CloseBeforeMerge(t.Context(), second, "Cancelled", "withdrawn", alpha.Developer, nil); err != nil || result != "closed" {
		t.Fatal(result, err)
	}
	// One app of beta runs, and nobody has looked at it for a while.
	lab.Exec(`UPDATE platform.applications SET lifecycle_state = 'active' WHERE lifecycle_id = 'lc-' || $1`, third)
	if stored, err := lab.Observer.Record(t.Context(), journal.Observation{Lifecycle: "lc-" + third, Status: "Degraded", Reason: "not_healthy", At: time.Now()}); err != nil || !stored {
		t.Fatal(stored, err)
	}
	if noted, err := lab.MergeService.NoteOutsideChange(t.Context(), beta.ID, strings.Repeat("d", 40)); err != nil || !noted {
		t.Fatal(noted, err)
	}
	if _, err := lab.MergeService.RestrictWrites(t.Context(), "a test"); err != nil {
		t.Fatal(err)
	}
	got = gather(t, figures)
	has(t, got, map[string]float64{"write_mode{mode=open}": 0, "write_mode{mode=restricted}": 1, "operations{state=Accepted}": 2, "operation_state_age_seconds{state=Accepted}": 600,
		"jobs{kind=propose}": 2, "job_age_seconds{kind=propose}": 600, "jobs{kind=close_proposal}": 1, "job_age_seconds{kind=close_proposal}": 0, "operations_finished_total{state=Cancelled,type=create}": 1,
		"apps{reason=not_healthy,status=Degraded,tenant=beta}": 1, "observation_age_seconds{tenant=beta}": 0,
		"main_changed_outside{tenant=alpha}": 0, "main_changed_outside{tenant=beta}": 1})
	lab.Exec(`UPDATE platform.observations SET observed_at = observed_at - interval '2 minutes'`)
	has(t, gather(t, figures), map[string]float64{"apps{reason=observation_stale,status=Unknown,tenant=beta}": 1, "observation_age_seconds{tenant=beta}": 120})

	// A label never names an app, a person, an ID or a commit.
	for _, name := range slices.Sorted(maps.Keys(got)) {
		if regexp.MustCompile(`=(web|api|dana|mona)[,}]|[0-9a-f]{8}`).MatchString(name) {
			t.Errorf("%s names somebody or something", name)
		}
	}
}

func TestAForgottenTransactionShowsInTheFigures(t *testing.T) {
	lab := journaltest.New(t)
	alpha := lab.Tenant("alpha")
	ctx := t.Context()
	open, err := lab.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := open.Exec(ctx, `CREATE TEMPORARY TABLE forgotten (n int)`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := lab.API.Accept(ctx, alpha.Request("web", "create")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	got := gather(t, metrics.Journal(lab.Observer))
	if got["oldest_write_transaction_seconds"] < 1 || got["audit_events_hidden"] != 1 {
		t.Errorf("got %v and %v", got["oldest_write_transaction_seconds"], got["audit_events_hidden"])
	}
	if err := open.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	// Other tests use the same server, so somebody else may have written something just now.
	if got = gather(t, metrics.Journal(lab.Observer)); got["oldest_write_transaction_seconds"] > 0.9 {
		t.Errorf("still %v", got["oldest_write_transaction_seconds"])
	}
}

func TestWithoutTheJournalThereAreNoFigures(t *testing.T) {
	lab := journaltest.New(t)
	lab.Observer.Close()
	if got := gather(t, metrics.Journal(lab.Observer)); len(got) != 0 {
		t.Errorf("got %v", got)
	}
}

func TestALoopHasAClockFromTheMomentItIsExpected(t *testing.T) {
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := free.Addr().String()
	free.Close()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	metrics.Serve(ctx, address)

	clock := func(tenant string) (value string) {
		t.Helper()
		var body []byte
		for range 50 {
			if answer, err := http.Get("http://" + address + "/metrics"); err == nil {
				body, _ = io.ReadAll(answer.Body)
				answer.Body.Close()
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		found := regexp.MustCompile(`sanad_loop_finished_timestamp_seconds\{loop="test",tenant="` + tenant + `"\} (\S+)`).FindSubmatch(body)
		if len(body) == 0 {
			t.Fatal("no answer")
		}
		if found == nil {
			return "none"
		}
		return string(found[1])
	}
	metrics.Finished("test", "alpha") // nobody expects it yet
	if got := clock("alpha"); got != "none" {
		t.Errorf("alpha has the clock %s", got)
	}
	metrics.Expect("test", "alpha", "beta")
	alpha, beta := clock("alpha"), clock("beta")
	if alpha == "none" || beta == "none" {
		t.Fatalf("got %s and %s", alpha, beta)
	}
	time.Sleep(10 * time.Millisecond)
	metrics.Expect("test", "alpha", "beta") // again, as in every round
	metrics.Finished("test", "alpha")
	if now := clock("alpha"); now == alpha {
		t.Error("the clock of alpha stands still")
	}
	if now := clock("beta"); now != beta {
		t.Error("the clock of beta was set, although its loop has not come to its end")
	}
	metrics.Expect("test", "alpha") // beta is gone, and its last look ends late
	metrics.Finished("test", "beta")
	if got := clock("beta"); got != "none" {
		t.Errorf("beta still has the clock %s", got)
	}
}
