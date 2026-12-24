// Command fixture-service is the test workload for the lab. It uses only the standard
// library, runs as a non-root user and never writes to disk.
//
//	GET /            version, Pod name and every FIXTURE_ variable, as JSON
//	GET /ready       200, or 503 before FIXTURE_READY_AFTER seconds or when FIXTURE_READY=false
//	GET /health      200, or 503 when FIXTURE_HEALTH=false
//	GET /work?ms=50  keeps one CPU busy for that long, at most 1000 ms
//
// After SIGTERM it reports not ready, serves for FIXTURE_DRAIN_SECONDS (default 5) and
// then stops, so a rolling update loses no request.
package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// version is set at build time: -ldflags "-X main.version=a"
var version = "dev"

func seconds(name string, fallback int) time.Duration {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	return time.Duration(fallback) * time.Second
}

func reply(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

func probe(ok func() bool) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if ok() {
			reply(w, http.StatusOK, map[string]string{"status": "ok"})
			return
		}
		reply(w, http.StatusServiceUnavailable, map[string]string{"status": "failing"})
	}
}

func main() {
	config := map[string]string{}
	for _, pair := range os.Environ() {
		if key, value, _ := strings.Cut(pair, "="); strings.HasPrefix(key, "FIXTURE_") {
			config[key] = value
		}
	}
	host, _ := os.Hostname()
	readyFrom := time.Now().Add(seconds("FIXTURE_READY_AFTER", 0))
	var stopping atomic.Bool

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, map[string]any{"version": version, "pod": host, "config": config})
	})
	mux.HandleFunc("GET /ready", probe(func() bool {
		return !stopping.Load() && config["FIXTURE_READY"] != "false" && time.Now().After(readyFrom)
	}))
	mux.HandleFunc("GET /health", probe(func() bool { return config["FIXTURE_HEALTH"] != "false" }))
	mux.HandleFunc("GET /work", func(w http.ResponseWriter, r *http.Request) {
		ms, err := strconv.Atoi(r.URL.Query().Get("ms"))
		if err != nil || ms < 1 || ms > 1000 {
			reply(w, http.StatusBadRequest, map[string]string{"error": "ms must be 1 to 1000"})
			return
		}
		rounds, end := 0, time.Now().Add(time.Duration(ms)*time.Millisecond)
		for time.Now().Before(end) && r.Context().Err() == nil {
			rounds++
		}
		reply(w, http.StatusOK, map[string]int{"ms": ms, "rounds": rounds})
	})

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	server := &http.Server{Addr: ":" + port, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	signals, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-signals.Done()
		stopping.Store(true)
		time.Sleep(seconds("FIXTURE_DRAIN_SECONDS", 5))
		limit, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		_ = server.Shutdown(limit)
	}()
	log.Printf("fixture-service %s on port %s", version, port)
	if err := server.ListenAndServe(); err != http.ErrServerClosed {
		log.Fatal(err)
	}
	<-done
}
