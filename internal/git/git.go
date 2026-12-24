// Package git runs Git on bare repositories. Trees and commits are built directly, so
// nothing depends on a working directory.
package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Repository is a bare repository in a folder of this computer.
type Repository struct {
	Path string
	Env  []string // more variables for every command, such as credentials
}

// Init returns the repository in a folder, and creates an empty one if there is none.
func Init(ctx context.Context, path string, env ...string) (Repository, error) {
	r := Repository{path, env}
	if _, err := os.Stat(filepath.Join(path, "HEAD")); err == nil {
		return r, nil
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		return r, err
	}
	_, err := r.Git(ctx, "init", "-q", "--bare", "-b", "main")
	return r, err
}

// Git runs one command and returns its output without the last line break.
func (r Repository) Git(ctx context.Context, args ...string) (string, error) {
	return r.Run(ctx, "", nil, args...)
}

// silence is how many seconds Git waits for a server that has the connection and says nothing.
// Git's own default is to wait for ever.
const silence = "60"

// Run runs one command with an input and more variables. It ignores the settings of the
// user and the computer, because the same inputs have to give the same commit everywhere.
func (r Repository) Run(ctx context.Context, stdin string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", r.Path}, args...)...)
	cmd.Env = append(append(append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull, "GIT_TERMINAL_PROMPT=0", "LC_ALL=C",
		"GIT_HTTP_LOW_SPEED_LIMIT=1", "GIT_HTTP_LOW_SPEED_TIME="+silence),
		r.Env...), env...)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	// When the context ends, only Git itself is stopped. Its helper for HTTP or SSH still holds
	// the output open, and without a limit this process would wait until the server speaks.
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// Has reports whether the repository holds a commit.
func (r Repository) Has(ctx context.Context, commit string) bool {
	_, err := r.Git(ctx, "cat-file", "-e", commit+"^{commit}")
	return err == nil
}

// Contains reports whether the history of a commit has an older one in it.
func (r Repository) Contains(ctx context.Context, commit, older string) (bool, error) {
	_, err := r.Git(ctx, "merge-base", "--is-ancestor", older, commit)
	var no *exec.ExitError
	if errors.As(err, &no) && no.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
}

// Blob returns the ID of a file in a commit, or "" if the commit does not have it.
func (r Repository) Blob(ctx context.Context, commit, path string) (string, error) {
	line, err := r.Git(ctx, "ls-tree", commit, "--", path)
	if err != nil || line == "" {
		return "", err
	}
	return strings.Fields(line)[2], nil
}

// Write stores a text as a blob and returns its ID.
func (r Repository) Write(ctx context.Context, text string) (string, error) {
	return r.Run(ctx, text, nil, "hash-object", "-w", "--stdin")
}

// Tree returns the ID of a commit's tree.
func (r Repository) Tree(ctx context.Context, commit string) (string, error) {
	return r.Git(ctx, "rev-parse", "--verify", commit+"^{tree}")
}

// TreeWith returns the tree of a commit with one file replaced, or without it when blob is "".
func (r Repository) TreeWith(ctx context.Context, commit, path, blob string) (string, error) {
	folder, err := os.MkdirTemp("", "sanad-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(folder)
	index := []string{"GIT_INDEX_FILE=" + folder + "/index"}
	change := []string{"rm", "-q", "--cached", "--ignore-unmatch", "--", path}
	if blob != "" {
		change = []string{"update-index", "--add", "--cacheinfo", "100644," + blob + "," + path}
	}
	for _, args := range [][]string{{"read-tree", commit}, change} {
		if _, err := r.Run(ctx, "", index, args...); err != nil {
			return "", err
		}
	}
	return r.Run(ctx, "", index, "write-tree")
}

// Commit creates a commit without moving any branch.
func (r Repository) Commit(ctx context.Context, tree string, parents []string, message, name string, seconds int64) (string, error) {
	var env []string
	for _, role := range []string{"AUTHOR", "COMMITTER"} {
		env = append(env, "GIT_"+role+"_NAME="+name, "GIT_"+role+"_EMAIL="+name+"@platform.invalid",
			fmt.Sprintf("GIT_%s_DATE=@%d +0000", role, seconds))
	}
	args := []string{"commit-tree", tree}
	for _, parent := range parents {
		args = append(args, "-p", parent)
	}
	return r.Run(ctx, message, env, args...)
}
