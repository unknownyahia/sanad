package forge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func answering(t *testing.T, answer http.HandlerFunc) *Client {
	server := httptest.NewServer(answer)
	t.Cleanup(server.Close)
	return New(server.URL, "token", 5*time.Second)
}

func TestAProposalIsWhatTheForgeSays(t *testing.T) {
	c := answering(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repos/a/apps/pulls/7" || r.Header.Get("Authorization") != "token token" {
			t.Errorf("%s with %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		fmt.Fprint(w, `{"number": 7, "state": "open", "merged": false, "head": {"sha": "abc"}}`)
	})
	p, err := c.Proposal(context.Background(), "a/apps", 7)
	if err != nil || p.Number != 7 || p.State != "open" || p.Head.SHA != "abc" {
		t.Errorf("%+v, %v", p, err)
	}
}

func TestReviewsComeInTheirOrderFromEveryPage(t *testing.T) {
	c := answering(t, func(w http.ResponseWriter, r *http.Request) {
		first, last := 51, 100 // the forge sorts by whole seconds, so newer reviews can come first
		if r.URL.Query().Get("page") == "2" {
			first, last = 1, 10
		}
		var part []Review
		for id := last; id >= first; id-- {
			part = append(part, Review{ID: int64(id)})
		}
		_ = json.NewEncoder(w).Encode(part)
	})
	reviews, err := c.Reviews(context.Background(), "a/apps", 7)
	if err != nil || len(reviews) != 60 {
		t.Fatalf("%d reviews, %v", len(reviews), err)
	}
	for i := 1; i < len(reviews); i++ {
		if reviews[i-1].ID >= reviews[i].ID {
			t.Fatalf("%d comes before %d", reviews[i-1].ID, reviews[i].ID)
		}
	}
}

// Only a clear refusal proves that nothing was merged.
func TestAMergeIsRefusedUnclearOrDone(t *testing.T) {
	for _, c := range []struct {
		name          string
		answer        http.HandlerFunc
		done, refused bool
	}{
		{"done", func(w http.ResponseWriter, _ *http.Request) {}, true, false},
		{"another head", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, `{"message": "head out of date"}`, 409) }, false, true},
		{"a server error", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, `{}`, 500) }, false, false},
		{"a cut line", func(w http.ResponseWriter, _ *http.Request) { panic(http.ErrAbortHandler) }, false, false},
	} {
		err := answering(t, c.answer).Merge(context.Background(), "a/apps", 7, "abc", "Merge")
		said, refused := err.(*StatusError) // as the merge service asks
		if (err == nil) != c.done || refused != c.refused || refused && said.Message != "head out of date" {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}
