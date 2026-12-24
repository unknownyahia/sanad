package forge

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"sanad.internal/internal/git"
)

// Clone is a local copy of one tenant repository. It can always be rebuilt from the forge.
type Clone struct {
	git.Repository
	forge   *Client
	address string
	turn    sync.Mutex // two fetches at once would fight for the same references
}

// Clone opens the local copy in a folder, and creates it if there is none.
func (c *Client) Clone(ctx context.Context, folder, repo string) (*Clone, error) {
	address, err := url.JoinPath(c.Base, repo+".git")
	if err != nil {
		return nil, err
	}
	// Not in the arguments, which everyone on the computer can read. The forge takes the
	// account from the token and ignores the name beside it.
	login := base64.StdEncoding.EncodeToString([]byte("token:" + c.Token))
	r, err := git.Init(ctx, folder, "GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic "+login,
		"GIT_CONFIG_KEY_1=gc.auto", "GIT_CONFIG_VALUE_1=0")
	return &Clone{Repository: r, forge: c, address: address}, err
}

// remote runs a command that talks to the forge. It counts as an answer like every other call.
func (c *Clone) remote(ctx context.Context, args ...string) (string, error) {
	limited, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	started := time.Now()
	out, err := c.Git(limited, args...)
	c.forge.answered(started, err == nil)
	if err != nil {
		err = fmt.Errorf("%w: %w", errAway, err)
	}
	return out, err
}

// Fetch reads main, and the heads of some proposals. It returns main.
func (c *Clone) Fetch(ctx context.Context, proposals ...int64) (string, error) {
	c.turn.Lock()
	defer c.turn.Unlock()
	args := []string{"fetch", "-q", "--no-tags", c.address, "+refs/heads/main:refs/heads/main"}
	for _, number := range proposals {
		args = append(args, fmt.Sprintf("+refs/pull/%d/head:refs/proposals/%d", number, number))
	}
	if _, err := c.remote(ctx, args...); err != nil {
		return "", err
	}
	return c.Git(ctx, "rev-parse", "refs/heads/main")
}

// Propose pushes a commit as a proposal for main. The forge has no answer in its API that
// names the topic, so it helps only people.
func (c *Clone) Propose(ctx context.Context, commit, topic string) error {
	_, err := c.remote(ctx, "push", "-q", c.address, commit+":refs/for/main/"+topic)
	return err
}

// ProposalOf returns the number of the proposal with this head, whether it is open or
// closed, or 0 if there is none. One call reads the heads of all proposals.
func (c *Clone) ProposalOf(ctx context.Context, head string) (int64, error) {
	heads, err := c.remote(ctx, "ls-remote", c.address, "refs/pull/*/head")
	if err != nil {
		return 0, err
	}
	var newest int64
	for _, line := range strings.Split(heads, "\n") {
		commit, ref, _ := strings.Cut(line, "\t")
		if commit != head {
			continue
		}
		number, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(ref, "refs/pull/"), "/head"), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("unexpected reference %q", ref)
		}
		newest = max(newest, number)
	}
	return newest, nil
}
