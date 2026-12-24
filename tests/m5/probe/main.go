// Command probe asks other apps of its tenant for something, at times that are fixed in advance,
// and prints one line for each request. The measurements of M5 use it.
//
//	probe web=10,1s,http://web/ load=6,5s,http://web/work?ms=50      # NAME=REQUESTS A SECOND,TIME LIMIT,ADDRESS
//	probe stop                                                       # ends the other one, after its last answer
//
// It never waits for an answer before it asks again, so a slow app gets as many requests as a
// fast one, and the time counts from the moment that was fixed. Each request has a connection of
// its own, because a Service chooses the Pod once for each connection.
//
// The times are nanoseconds of the kernel's CLOCK_MONOTONIC. All containers of the lab and every
// program on this computer share it, so a line can be compared with what a script has seen.
//
// Without an argument it is an app like every other one, which does nothing. The platform then
// checks and approves its image in the normal way, and the measurements need no exception.
package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

func monotonic() int64 {
	var t syscall.Timespec
	const clockMonotonic = 1
	if _, _, err := syscall.Syscall(syscall.SYS_CLOCK_GETTIME, clockMonotonic, uintptr(unsafe.Pointer(&t)), 0); err != 0 {
		log.Fatal(err)
	}
	return t.Nano()
}

type target struct {
	name, address string
	every, limit  time.Duration
}

func parse(text string) (target, error) {
	name, rest, _ := strings.Cut(text, "=")
	parts := strings.SplitN(rest, ",", 3)
	if len(parts) != 3 {
		return target{}, fmt.Errorf("%q is not NAME=RATE,LIMIT,ADDRESS", text)
	}
	rate, err := strconv.ParseFloat(parts[0], 64)
	if err != nil || rate <= 0 {
		return target{}, fmt.Errorf("%q is no rate", parts[0])
	}
	limit, err := time.ParseDuration(parts[1])
	return target{name, parts[2], time.Duration(float64(time.Second) / rate), limit}, err
}

// printer writes whole lines, whoever has something to say.
type printer struct {
	sync.Mutex
	*csv.Writer
}

func (p *printer) line(words ...any) {
	row := make([]string, len(words))
	for i, word := range words {
		row[i] = fmt.Sprint(word)
	}
	p.Lock()
	defer p.Unlock()
	p.Write(row)
	p.Flush()
}

func ask(client *http.Client, t target, number int, due int64, out *printer) {
	ctx, cancel := context.WithTimeout(context.Background(), t.limit)
	defer cancel()
	var answer struct {
		Version, Pod string
		Config       map[string]string
	}
	sent, status, problem := monotonic(), 0, ""
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, t.address, nil)
	if err == nil {
		var got *http.Response
		if got, err = client.Do(r); err == nil {
			var body []byte
			body, err = io.ReadAll(io.LimitReader(got.Body, 1<<16))
			got.Body.Close()
			status = got.StatusCode
			_ = json.Unmarshal(body, &answer)
		}
	}
	if err != nil {
		problem = err.Error()
	}
	out.line(t.name, number, due, sent, monotonic(), status, answer.Version, answer.Pod, answer.Config["FIXTURE_ATTEMPT"], problem)
}

func main() {
	stop, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer cancel()
	if len(os.Args) == 1 {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, `{"version":"probe"}`) })
		server := &http.Server{Addr: ":8080", Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		go func() { <-stop.Done(); server.Close() }()
		if err := server.ListenAndServe(); err != http.ErrServerClosed {
			log.Fatal(err)
		}
		return
	}
	if os.Args[1] == "stop" { // somebody calls this in the same Pod, so that no answer is cut off
		_ = syscall.Kill(1, syscall.SIGTERM)
		time.Sleep(time.Second)
		return
	}
	out := &printer{Writer: csv.NewWriter(os.Stdout)}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	first := monotonic() + int64(500*time.Millisecond)
	var all sync.WaitGroup
	for _, word := range os.Args[1:] {
		t, err := parse(word)
		if err != nil {
			log.Fatal(err)
		}
		all.Go(func() {
			for number := 0; ; number++ {
				due := first + int64(number)*int64(t.every)
				select {
				case <-stop.Done():
					return
				case <-time.After(time.Duration(due - monotonic())):
				}
				all.Go(func() { ask(client, t, number, due, out) })
			}
		})
	}
	all.Wait()
}
