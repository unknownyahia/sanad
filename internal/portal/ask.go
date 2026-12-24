package portal

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"sanad.internal/internal/answers"
)

// problem is something that did not work, in the words of the API or in those of the portal.
type problem struct {
	Title       string              `json:"title"`
	Status      int                 `json:"status"`
	Detail      string              `json:"detail"`
	Code        string              `json:"code"`
	Correlation string              `json:"correlationId"`
	Operation   string              `json:"operationId"`
	Violations  []answers.Violation `json:"violations"`
}

func (p *problem) Error() string { return p.Code + ": " + p.Title + ". " + p.Detail }

// forPeople puts other words in the place of the API's advice to repeat a request with its key.
// That is for programs. Whoever sees a page knows no key, and has often sent no request.
func (p *problem) forPeople(advice string) *problem {
	if p.Code != "internal_error" && p.Code != "dependency_unavailable" {
		return p
	}
	other := *p
	other.Detail = advice
	return &other
}

// passes reports whether the same request can have another answer in a moment.
func (p *problem) passes() bool {
	return p.Code == "no_answer" || p.Code == "internal_error" || p.Code == "dependency_unavailable" || p.Code == "throttled"
}

// errSignIn means that the session is over.
var errSignIn = errors.New("sign in again")

const (
	patience = 12 * time.Second // the API answers within ten, or not at all
	largest  = 16 << 20         // of an answer
)

// ask sends one request to the API in the name of the person, and reads the answer.
func (p *page) ask(method, path string, query url.Values, body any, head map[string]string, into any) error {
	ctx, stop := context.WithTimeout(p.r.Context(), patience)
	defer stop()
	token, err := p.access(ctx, p.who)
	if err != nil {
		return err
	}
	var text []byte
	if body != nil {
		if text, err = json.Marshal(body, json.Deterministic(true)); err != nil {
			return &problem{Title: "The form cannot be read", Status: http.StatusBadRequest}
		}
	}
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	request, err := http.NewRequestWithContext(ctx, method, p.API+path, bytes.NewReader(text))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("User-Agent", "sanad-portal")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	for name, value := range head {
		request.Header.Set(name, value)
	}
	silent := &problem{Title: "The platform does not answer", Code: "no_answer", Status: http.StatusBadGateway,
		Detail: "Nobody can say anything about the apps at the moment. They go on without the platform. Try again later."}
	answer, err := p.HTTP.Do(request)
	if err != nil {
		if p.r.Context().Err() != nil {
			return p.r.Context().Err() // the person has left
		}
		return silent
	}
	defer answer.Body.Close()
	if text, err = io.ReadAll(io.LimitReader(answer.Body, largest)); err != nil {
		return silent
	}
	if answer.StatusCode < 300 {
		if err := json.Unmarshal(text, into); err != nil {
			return fmt.Errorf("%s %s: %w", method, path, err)
		}
		return nil
	}
	found := new(problem)
	if json.Unmarshal(text, found) != nil || found.Code == "" {
		return silent // something else has answered
	}
	if answer.StatusCode == http.StatusUnauthorized {
		p.sessions.end(p.who)
		return errSignIn
	}
	found.Status = answer.StatusCode
	return found
}

func read[T any](p *page, path string, query url.Values) (T, error) {
	var out T
	err := p.ask("GET", path, query, nil, nil, &out)
	return out, err
}

// at builds a path of the API.
func at(parts ...string) string { return "/v1" + link(parts...) }

// link builds a path from names, whatever characters they have.
func link(parts ...string) string {
	var out strings.Builder
	for _, part := range parts {
		out.WriteString("/" + url.PathEscape(part))
	}
	return out.String()
}

// ago says how long something has been, in the largest unit that fits.
func ago(d time.Duration) string {
	count, unit := int(d.Seconds()), "second"
	switch {
	case d < 2*time.Second:
		return "just now"
	case d >= 48*time.Hour:
		count, unit = int(d.Hours()/24), "day"
	case d >= 2*time.Hour:
		count, unit = int(d.Hours()), "hour"
	case d >= 2*time.Minute:
		count, unit = int(d.Minutes()), "minute"
	}
	return fmt.Sprintf("%d %ss ago", count, unit)
}

// minute is a time for a list, where the year stands only if it is another one.
func minute(t, now time.Time) string {
	if t, now = t.UTC(), now.UTC(); t.Year() != now.Year() {
		return t.Format("2 Jan 2006, 15:04")
	}
	return t.Format("2 Jan, 15:04")
}

// halves are the two parts of a long name, of which a page shows only one.
type halves struct{ Front, Back string }

// byTail leaves the end of the ID of a request or a release in sight. Its beginning says when it was made,
// so the ones of an hour look alike, and only the end tells them apart.
func byTail(id string) halves {
	if len(id) < 36 {
		return halves{"", id}
	}
	return halves{id[:len(id)-8], id[len(id)-8:]}
}

// byDigest leaves the first twelve characters of the digest of an image in sight. Every other value stays whole.
func byDigest(value string) halves {
	name, sum, ok := strings.Cut(value, "@sha256:")
	if !ok || len(sum) != 64 {
		return halves{value, ""}
	}
	return halves{name + "@sha256:" + sum[:12], sum[12:]}
}
