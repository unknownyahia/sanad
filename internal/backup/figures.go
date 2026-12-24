package backup

import (
	"context"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// These figures are times and not ages. So an age goes on growing when this process stands still.
var (
	until = promauto.NewGaugeVec(prometheus.GaugeOpts{Name: "sanad_backup_log_until_timestamp_seconds",
		Help: "Until when the whole log has left this place for the next one, apart from the minute that a file needs to be finished."}, []string{"place"})
	newest = promauto.NewGaugeVec(prometheus.GaugeOpts{Name: "sanad_backup_newest_timestamp_seconds",
		Help: "When the newest daily copy in the recovery store was begun, or 0 if there is none."}, []string{"copy"})
	stored = promauto.NewGaugeVec(prometheus.GaugeOpts{Name: "sanad_backup_bytes",
		Help: "Size of all copies of this kind in the recovery store."}, []string{"copy"})
	missing = promauto.NewGauge(prometheus.GaugeOpts{Name: "sanad_backup_log_files_missing",
		Help: "Log files that a restore from the newest copy would need, and that the recovery store does not have."})
	still = promauto.NewGaugeVec(prometheus.GaugeOpts{Name: "sanad_backup_stands_still",
		Help: "1 while this process has stopped the service, because it copies its data."}, []string{"service"})
	free = promauto.NewGaugeVec(prometheus.GaugeOpts{Name: "sanad_free_bytes",
		Help: "Free room on a disk, or memory that is available."}, []string{"place"})
	apart = promauto.NewGauge(prometheus.GaugeOpts{Name: "sanad_backup_elsewhere",
		Help: "1 if the recovery store is on another computer, and 0 if its copies get lost together with this one."})
)

// show begins the figures that an alert has to notice even if this process never gets any further.
func show(host string) {
	if host != "" {
		apart.Set(1)
	}
	for _, place := range []string{"database", "store"} {
		until.WithLabelValues(place).SetToCurrentTime()
	}
	still.WithLabelValues("forge").Set(0)
}

// show tells what the store has.
func (c copies) show() {
	last := c.newestBase("", time.Now().Add(time.Hour)) // of the database in use, if there have been several
	_, forge := c.newestForge(time.Now().Add(time.Hour))
	for kind, at := range map[string]time.Time{"journal": last.at, "forge": forge} {
		if at.IsZero() {
			newest.WithLabelValues(kind).Set(0)
		} else {
			newest.WithLabelValues(kind).Set(float64(at.Unix()))
		}
	}
	sizes := map[string]int64{"journal": 0, "log": 0, "forge": 0}
	for name, size := range c {
		switch name[:3] {
		case "bas":
			sizes["journal"] += size
		case "log":
			sizes["log"] += size
		case "for":
			sizes["forge"] += size
		}
	}
	for kind, size := range sizes {
		stored.WithLabelValues(kind).Set(float64(size))
	}
	var holes []string
	if last.name != "" {
		holes = gaps(c.log(last.system), place(last.start))
	}
	if len(holes) > 0 {
		slog.Error("the log in the recovery store has a gap", "alert", "log_gap", "files", len(holes), "first", holes[0])
	}
	missing.Set(float64(len(holes)))
}

var available = regexp.MustCompile(`MemAvailable:\s+([0-9]+) kB`)

// measure looks how much room is left. A figure that cannot be read disappears.
func (k *Keeper) measure(ctx context.Context) {
	set := func(place string, bytes float64, known bool) {
		if known {
			free.WithLabelValues(place).Set(bytes)
		} else {
			free.DeleteLabelValues(place)
		}
	}
	var disk syscall.Statfs_t
	err := syscall.Statfs(k.Work, &disk)
	set("disk of this computer", float64(disk.Bavail)*float64(disk.Bsize), err == nil)

	text, _ := os.ReadFile("/proc/meminfo")
	kb := 0.0
	found := available.FindSubmatch(text)
	if found != nil {
		kb, err = strconv.ParseFloat(string(found[1]), 64)
	}
	set("memory of this computer", kb*1024, found != nil && err == nil)

	ctx, stop := context.WithTimeout(ctx, time.Minute)
	defer stop()
	answer, err := k.Store.Ask(ctx, nil, "backup-room")
	if err == nil {
		kb, err = strconv.ParseFloat(answer, 64)
	}
	set("disk of the recovery store", kb*1024, err == nil)
}
