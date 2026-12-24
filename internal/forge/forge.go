// Package forge is the part of Forgejo that the platform needs: a few calls of its API, and Git.
package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// Client talks to one forge with one account's token.
type Client struct {
	Base  string // for example http://127.0.0.1:3000
	Token string
	HTTP  *http.Client

	// An administrator who signs in with a password instead of a token. The forge makes a token
	// only for somebody who does.
	User, Password string

	started time.Time
	failed  atomic.Int64 // when the forge last failed to answer in time, in nanoseconds since the start
}

// New returns a client whose calls give up after the timeout.
func New(base, token string, timeout time.Duration) *Client {
	return &Client{Base: strings.TrimSuffix(base, "/"), Token: token, HTTP: &http.Client{Timeout: timeout}, started: time.Now()}
}

// A forge that needs longer than this for one answer counts as not answering. A merge
// takes about ten times as long as a fetch, so while the forge answers every fetch within
// this time, a merge that is still running ends within the merge timeout.
const slowAnswer = 5 * time.Second

func (c *Client) answered(started time.Time, well bool) {
	if !well || time.Since(started) > slowAnswer {
		c.failed.Store(int64(time.Since(c.started)))
	}
}

// Steady returns for how long the forge has answered every call of this process in time.
func (c *Client) Steady() time.Duration {
	return time.Since(c.started) - time.Duration(c.failed.Load())
}

// StatusError is a clear answer from the forge that is not a success.
type StatusError struct {
	Status  int
	Message string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("the forge answered %d: %s", e.Status, e.Message)
}

var errAway = errors.New("the forge does not answer")

// IsAway reports whether the forge could not be asked, or was not well. The same call can
// work later.
func IsAway(err error) bool {
	var answer *StatusError
	return errors.Is(err, errAway) || errors.As(err, &answer) && answer.Status >= 500
}

// Patiently does work that may be repeated, until the forge has answered or the time is up. The
// forge stands still for some seconds while it is copied, which can be right after the platform
// has started. waits is called once, before the first repetition.
func Patiently(ctx context.Context, limit time.Duration, waits func(), work func() error) error {
	for end, told := time.Now().Add(limit), false; ; told = true {
		err := work()
		if !IsAway(err) || !time.Now().Before(end) {
			return err
		}
		if !told {
			waits()
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Second):
		}
	}
}

func (c *Client) call(ctx context.Context, method, path string, body, into any) error {
	var send io.Reader
	if body != nil {
		text, err := json.Marshal(body)
		if err != nil {
			return err
		}
		send = bytes.NewReader(text)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Base+"/api/v1"+path, send)
	if err != nil {
		return err
	}
	if c.Password != "" {
		req.SetBasicAuth(c.User, c.Password)
	} else {
		req.Header.Set("Authorization", "token "+c.Token)
	}
	req.Header.Set("Content-Type", "application/json")
	started := time.Now()
	answer, err := c.HTTP.Do(req)
	c.answered(started, err == nil && answer.StatusCode < 500)
	if err != nil {
		return fmt.Errorf("%w: %w", errAway, err)
	}
	defer answer.Body.Close()
	text, err := io.ReadAll(io.LimitReader(answer.Body, 16<<20))
	if err != nil {
		return fmt.Errorf("%w: %w", errAway, err)
	}
	if answer.StatusCode >= 300 {
		var problem struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(text, &problem) // some answers have no body
		return &StatusError{answer.StatusCode, problem.Message}
	}
	if into == nil {
		return nil
	}
	return json.Unmarshal(text, into)
}

// Proposal is a pull request. The forge knows the topic of a proposal that was pushed to
// refs/for/main, but its API leaves it out, so only the head says what a proposal is for.
// Whether it is merged is left out here. Only main shows that, see Merge service in docs/internals.md.
type Proposal struct {
	Number int64  `json:"number"`
	State  string `json:"state"`
	Head   struct {
		SHA string `json:"sha"`
	} `json:"head"`
}

// OpenProposals returns every open proposal against main.
func (c *Client) OpenProposals(ctx context.Context, repo string) ([]Proposal, error) {
	return pages[Proposal](ctx, c, "/repos/"+repo+"/pulls?state=open&")
}

// Proposal returns one proposal.
func (c *Client) Proposal(ctx context.Context, repo string, number int64) (p Proposal, err error) {
	err = c.call(ctx, "GET", fmt.Sprintf("/repos/%s/pulls/%d", repo, number), nil, &p)
	return p, err
}

// Close closes a proposal without merging it.
func (c *Client) Close(ctx context.Context, repo string, number int64) error {
	return c.call(ctx, "PATCH", fmt.Sprintf("/repos/%s/pulls/%d", repo, number), map[string]string{"state": "closed"}, nil)
}

// SetStatus shows a line of text beside a commit, for the people who look at its proposal. It
// allows and prevents nothing. The state is "pending", "success" or "failure".
func (c *Client) SetStatus(ctx context.Context, repo, commit, state, text string) error {
	return c.call(ctx, "POST", fmt.Sprintf("/repos/%s/statuses/%s", repo, commit),
		map[string]string{"context": "sanad", "state": state, "description": text}, nil)
}

// Review is one review, with the commit that it was given for.
type Review struct {
	ID        int64  `json:"id"`
	State     string `json:"state"`
	Commit    string `json:"commit_id"`
	Official  bool   `json:"official"` // the forge's rule counts it
	Dismissed bool   `json:"dismissed"`
	User      struct {
		ID   int64  `json:"id"`
		Name string `json:"login"` // it can change, so only the number says who it is
	} `json:"user"`
}

// Reviews returns every review of a proposal, oldest first.
func (c *Client) Reviews(ctx context.Context, repo string, number int64) ([]Review, error) {
	reviews, err := pages[Review](ctx, c, fmt.Sprintf("/repos/%s/pulls/%d/reviews?", repo, number))
	// The API sorts by whole seconds, so two reviews in one second need their numbers.
	slices.SortFunc(reviews, func(a, b Review) int { return int(a.ID - b.ID) })
	return reviews, err
}

// Merge asks for a merge commit of exactly this head. The error is a *StatusError if the
// forge clearly refused. After any other error, nobody knows whether the merge happened.
func (c *Client) Merge(ctx context.Context, repo string, number int64, head, title string) error {
	err := c.call(ctx, "POST", fmt.Sprintf("/repos/%s/pulls/%d/merge", repo, number),
		map[string]any{"Do": "merge", "head_commit_id": head, "MergeTitleField": title}, nil)
	if status, ok := err.(*StatusError); ok && status.Status >= 500 {
		return fmt.Errorf("unclear answer: %w", err) // it can fail after main has moved
	}
	return err
}

func pages[T any](ctx context.Context, c *Client, path string) ([]T, error) {
	const size = 50
	var all []T
	for page := 1; ; page++ {
		var part []T
		if err := c.call(ctx, "GET", fmt.Sprintf("%slimit=%d&page=%d", path, size, page), nil, &part); err != nil {
			return nil, err
		}
		all = append(all, part...)
		if len(part) < size {
			return all, nil
		}
	}
}
