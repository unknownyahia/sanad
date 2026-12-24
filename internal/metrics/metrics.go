// Package metrics tells Prometheus what a process of the platform does.
//
// A label never holds the name of an app or a person, an ID, a commit or an address. Every new
// value would be one more series for weeks, and whoever can ask for a deployment could make as
// many of them as they like. The operator makes the tenants, and they are few, so they may be labels.
package metrics

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"sanad.internal/internal/journal"
	"sanad.internal/internal/process"
)

// Serve answers Prometheus until the context ends. Without an address, it does nothing. A
// process that cannot show its metrics still does its work, and an alert says that nobody sees it.
func Serve(ctx context.Context, address string, more ...prometheus.Collector) {
	if address == "" {
		return
	}
	prometheus.MustRegister(more...)
	routes := http.NewServeMux()
	routes.Handle("GET /metrics", promhttp.Handler())
	go func() {
		if err := process.Serve(ctx, address, routes); err != nil {
			slog.Error("cannot show any metrics", "error", err.Error())
		}
	}()
}

// A loop is work that a process does again and again. When it stops working, for example because
// a token is refused, the process still runs and still answers. So each loop says when it last
// came to its end.
var (
	finished = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "sanad_loop_finished_timestamp_seconds",
		Help: "When work that the process repeats last came to its end without an error, or when it was first due."}, []string{"loop", "tenant"})
	turn     sync.Mutex
	expected = map[[2]string]bool{}
)

func init() { prometheus.MustRegister(finished) }

// Expect says which tenants a loop looks after from now on. The clock of a new one starts now, so
// a loop that never comes to its end is noticed as well. A loop for no tenant has the name "".
func Expect(loop string, tenants ...string) {
	turn.Lock()
	defer turn.Unlock()
	for key := range expected {
		if key[0] == loop && !slices.Contains(tenants, key[1]) {
			delete(expected, key)
			finished.DeleteLabelValues(key[0], key[1])
		}
	}
	for _, name := range tenants {
		if key := [2]string{loop, name}; !expected[key] {
			expected[key] = true
			finished.WithLabelValues(loop, name).SetToCurrentTime()
		}
	}
}

// Finished says that a loop has come to its end without an error.
func Finished(loop, tenant string) {
	turn.Lock()
	defer turn.Unlock()
	if expected[[2]string{loop, tenant}] { // the look at a tenant can end after the tenant is gone
		finished.WithLabelValues(loop, tenant).SetToCurrentTime()
	}
}

// Journal shows the journal in figures. It asks the journal whenever Prometheus asks, so a figure
// is never older than its time says. While the journal does not answer, there are none.
func Journal(book *journal.Journal) prometheus.Collector { return numbers{book} }

type numbers struct{ book *journal.Journal }

// figures are the names that journal.Numbers uses, and what each one means here.
var figures = map[string]*prometheus.Desc{
	"write_mode":            describe("write_mode", "1 for the write mode in force.", "mode"),
	"operations":            describe("operations", "Open operations by state.", "state"),
	"operation_age":         describe("operation_state_age_seconds", "How long the operation that has waited longest has been in its state.", "state"),
	"merged_age":            describe("unfinished_release_age_seconds", "Time since the oldest merge whose operation is still open."),
	"finished":              describe("operations_finished_total", "Operations that have ended, by type and final state.", "type", "state"),
	"jobs":                  describe("jobs", "Unfinished jobs of the Git worker.", "kind"),
	"job_age":               describe("job_age_seconds", "How long the oldest unfinished job has existed.", "kind"),
	"apps":                  describe("apps", "Active and retired apps by health and reason.", "tenant", "status", "reason"),
	"observation_age":       describe("observation_age_seconds", "Time since anybody has looked at the app that was not looked at for longest.", "tenant"),
	"changed_outside":       describe("main_changed_outside", "1 while main holds something that the platform did not merge.", "tenant"),
	"emergency_access":      describe("emergency_access_until_timestamp_seconds", "When somebody's emergency access to main has to end. Without such access there is no figure.", "tenant"),
	"write_transaction_age": describe("oldest_write_transaction_seconds", "Age of the oldest open transaction on the database server that has written something. It holds the audit trail back."),
	"hidden_events":         describe("audit_events_hidden", "Events that the audit trail does not show yet, at most 1000."),
	"bytes":                 describe("journal_bytes", "Size of the journal's database."),
}

func describe(name, help string, labels ...string) *prometheus.Desc {
	return prometheus.NewDesc("sanad_"+name, help, labels, nil)
}

func (n numbers) Describe(out chan<- *prometheus.Desc) {
	for _, d := range figures {
		out <- d
	}
}

func (n numbers) Collect(out chan<- prometheus.Metric) {
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second) // Prometheus gives up after ten
	defer stop()
	found, err := n.book.Numbers(ctx)
	if err != nil {
		slog.Warn("cannot read the journal's figures", "error", err.Error())
		return
	}
	for _, f := range found {
		kind := prometheus.GaugeValue
		if f.Name == "finished" {
			kind = prometheus.CounterValue // operations are never deleted, so it only grows
		}
		out <- prometheus.MustNewConstMetric(figures[f.Name], kind, f.Value, f.Labels...)
	}
}
