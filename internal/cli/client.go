package cli

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"uuid"
)

const largest = 16 << 20 // of an answer

// send makes one request and repeats it while there is no answer. That is safe for reading,
// and for a request that carries its own key. again tells whether an earlier attempt may
// have arrived.
func (c *call) send(ctx context.Context, method, path string, body []byte, head map[string]string) (answer []byte, again bool, err error) {
	limited, stop := context.WithTimeout(ctx, c.Patience)
	defer stop()
	for pause := 500 * time.Millisecond; ; pause = min(2*pause, 8*time.Second) {
		answer, wait, err := c.once(limited, method, path, body, head)
		var p *problem
		if err == nil || !errors.As(err, &p) || !p.passes() {
			return answer, again, err
		}
		again = true
		select {
		case <-time.After(max(pause, wait)):
		case <-limited.Done():
			return nil, again, err // what the last attempt said
		}
	}
}

// passes reports whether the same request can have another answer in a moment.
func (p *problem) passes() bool {
	return p.Code == "no_answer" || p.Code == "throttled" || p.Code == "dependency_unavailable" || p.Code == "internal_error" || p.Code == "merge_started"
}

func (c *call) once(ctx context.Context, method, path string, body []byte, head map[string]string) (text []byte, wait time.Duration, err error) {
	token, err := c.token(ctx)
	if err != nil {
		return nil, 0, err
	}
	request, err := http.NewRequestWithContext(ctx, method, c.session.API+path, bytes.NewReader(body))
	if err != nil {
		return nil, 0, misuse("%s is no address of an API.", c.session.API)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("User-Agent", "sanad")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	for name, value := range head {
		request.Header.Set(name, value)
	}
	answer, err := c.HTTP.Do(request)
	if err != nil {
		return nil, 0, silence(err)
	}
	defer answer.Body.Close()
	text, err = io.ReadAll(io.LimitReader(answer.Body, largest))
	if err != nil {
		return nil, 0, silence(err)
	}
	if answer.StatusCode < 300 {
		return text, 0, nil
	}
	seconds, _ := strconv.Atoi(answer.Header.Get("Retry-After"))
	return nil, time.Duration(seconds) * time.Second, explain(answer.StatusCode, text)
}

// silence is what it is called when nobody can say whether a request has arrived.
func silence(err error) *problem {
	var where *url.Error
	if errors.As(err, &where) {
		err = where.Err // without the address, which can be long
	}
	return &problem{Code: "no_answer", Title: "The platform does not answer", Detail: err.Error(), exit: unavailable}
}

func explain(status int, text []byte) *problem {
	p := new(problem)
	if json.Unmarshal(text, p) != nil || p.Code == "" { // something between here and the API has answered
		p = &problem{Code: "no_answer", Title: "The platform does not answer", Detail: fmt.Sprintf("Something else has answered with status %d.", status), Status: status, exit: unexpected}
		if status >= 500 {
			p.exit = unavailable
		}
		return p
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		p.exit = notAllowed
	case status == http.StatusNotFound:
		p.exit = missing
	case status == http.StatusConflict:
		p.exit = conflicts
	case status == http.StatusUnprocessableEntity:
		p.exit = refused
	case status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable:
		p.exit = unavailable
	case status < 500:
		p.exit = misused
	default:
		p.exit = unexpected
	}
	return p
}

func (c *call) get(ctx context.Context, path string, query url.Values) ([]byte, error) {
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	body, _, err := c.send(ctx, "GET", path, nil, nil)
	return body, err
}

func (c *call) read(ctx context.Context, path string, into any) error {
	body, err := c.get(ctx, path, nil)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, into)
}

// request starts an operation. The key and the epoch make sure that it starts only once,
// however often the request has to be sent.
func (c *call) request(ctx context.Context, path string, body any, key, epoch string) ([]byte, error) {
	text, err := json.Marshal(body, json.Deterministic(true)) // the same request always looks the same
	if err != nil {
		return nil, err
	}
	if epoch == "" {
		var platform struct {
			Epoch string `json:"recoveryEpoch"`
		}
		if err := c.read(ctx, "/v1/platform", &platform); err != nil {
			return nil, err
		}
		epoch = platform.Epoch
	}
	key = or(key, uuid.NewV7().String())
	answer, _, err := c.send(ctx, "POST", path, text, map[string]string{"Idempotency-Key": key, "Recovery-Epoch": epoch})
	var p *problem
	if errors.As(err, &p) && (p.exit == unavailable || p.exit == unexpected) && p.Code != "restricted_mode" {
		p.Key, p.Epoch = key, epoch
	}
	return answer, err
}

// at builds a path of the API.
func at(parts ...string) string {
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return "/v1/" + strings.Join(parts, "/")
}
