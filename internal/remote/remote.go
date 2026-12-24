// Package remote reaches the recovery store. That is another computer, which takes
// connections by SSH, or a folder on this one for a trial.
package remote

import (
	"context"
	_ "embed"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Login is a folder with a process's own key for the recovery store, and with the store's
// public key. On the store, this key can only ask for what its door knows. Without a folder,
// the process signs in like the user who runs it, who has a shell there.
type Login string

// Door is the script that answers a process's key on the recovery store, and the only thing that
// this key reaches there. Each kind of process has a door of its own.
type Door struct{ name, mark, script string }

//go:embed gate.sh
var gate string

//go:embed backups.sh
var backups string

var (
	Records = Door{"sanad-recovery-gate.sh", "sanad-platform", gate} // for the merge service, and for a folder that names no door
	Backups = Door{"sanad-backup-gate.sh", "sanad-backup", backups}  // for the backup process
)

// Options are for every connection. One that breaks off is noticed after a minute, and
// nobody is asked for a password.
var Options = []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=4"}

// SSH returns the words that begin every connection. With a key of its own, a process uses
// nothing else that its user has: no other key, no agent and no settings. So it cannot reach
// more by accident, and it works without that user.
func (l Login) SSH() []string {
	words := []string{"ssh"}
	if l != "" {
		// If the file with the key is missing, the option -i would only warn, and then try the
		// user's keys.
		words = append(words, "-F", "none", "-o", `IdentityFile="`+l.file("key")+`"`, "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none",
			"-o", `UserKnownHostsFile="`+l.file("known_hosts")+`"`, "-o", "GlobalKnownHostsFile=/dev/null", "-o", "StrictHostKeyChecking=yes")
	}
	return append(words, Options...)
}

// Git starts ssh in another folder, so the path has to be a full one.
func (l Login) file(name string) string {
	folder, err := filepath.Abs(string(l))
	if err != nil {
		folder = string(l)
	}
	return filepath.Join(folder, name)
}

// Git returns the same words for GIT_SSH_COMMAND, which a shell reads.
func (l Login) Git() string {
	var words []string
	for _, word := range l.SSH() {
		words = append(words, quote(word))
	}
	return strings.Join(words, " ")
}

func quote(text string) string { return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'" }

// Folder is a place on the recovery store. Host is empty for this computer.
type Folder struct {
	Host, Path string
	Login      Login
	Door       Door
}

func (f Folder) door() Door {
	if f.Door == (Door{}) {
		return Records
	}
	return f.Door
}

// The other computer's shell reads the path, so it has only characters without a meaning there.
var form = regexp.MustCompile(`^(?:([A-Za-z0-9._-]+@[A-Za-z0-9.-]+|[A-Za-z0-9.-]+):)?([A-Za-z0-9._/-]+)$`)

// Parse reads an address in the form of Git: FOLDER, or USER@HOST:FOLDER.
func Parse(address string) (Folder, error) {
	parts := form.FindStringSubmatch(address)
	if parts == nil {
		return Folder{}, fmt.Errorf("%q is no address of a folder", address)
	}
	return Folder{Host: parts[1], Path: parts[2]}, nil
}

// Ask hands a request about this folder to its door, and returns the answer. The folder is one
// of those in a store, and words are what the request needs besides its path.
//
// The same script answers everywhere. A trial without a login brings it along each time, so
// nothing has to be installed for that.
func (f Folder) Ask(ctx context.Context, input io.Reader, what string, words ...string) (string, error) {
	request := strings.Join(append([]string{what, "'" + f.Path + "'"}, words...), " ")
	if f.Login != "" && f.Host != "" {
		return run(ctx, input, append(f.Login.SSH(), f.Host, request))
	}
	command := []string{"env", "SSH_ORIGINAL_COMMAND=" + request, "sh", "-c", f.door().script, f.door().name, path.Dir(f.Path)}
	return f.start(ctx, input, command)
}

// Run gives a script to the shell sh on that computer, and returns what it prints. The
// script finds the folder in the variable "folder". No key of a process can do this.
func (f Folder) Run(ctx context.Context, input io.Reader, script string) (string, error) {
	return f.start(ctx, input, f.script(script))
}

// Read is the same for an answer that is too large for the memory.
func (f Folder) Read(ctx context.Context, input io.Reader, out io.Writer, script string) error {
	return pipe(ctx, input, out, f.there(f.script(script)))
}

func (f Folder) script(text string) []string {
	return []string{"sh", "-c", "folder=" + f.Path + "\n" + text}
}

func (f Folder) start(ctx context.Context, input io.Reader, command []string) (string, error) {
	return run(ctx, input, f.there(command))
}

// there returns the words that start a command on that computer.
func (f Folder) there(command []string) []string {
	if f.Host == "" {
		return command
	}
	// The login shell there can be another one than sh, and it reads these words first.
	for i := range command {
		command[i] = quote(command[i])
	}
	return append(f.Login.SSH(), f.Host, strings.Join(command, " "))
}

func run(ctx context.Context, input io.Reader, command []string) (string, error) {
	var out strings.Builder
	if err := pipe(ctx, input, &out, command); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

func pipe(ctx context.Context, input io.Reader, out io.Writer, command []string) error {
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	var problems strings.Builder
	cmd.Stdin, cmd.Stdout, cmd.Stderr = input, out, &problems
	cmd.WaitDelay = 2 * time.Second // the shell's own commands can outlive it, and they hold the output open
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return fmt.Errorf("the recovery store: %w: %s", err, strings.TrimSpace(problems.String()))
	}
	return nil
}

//go:embed install.sh
var install string

// Install gives a login access to one store through its door, and to nothing else on that
// computer. It returns what it had to change, and creates the key if there is none. For this it
// signs in like the user who runs it.
func (l Login) Install(ctx context.Context, store Folder) (changed string, err error) {
	door := store.door()
	if err := os.MkdirAll(string(l), 0o700); err != nil {
		return "", err
	}
	if _, err := os.Stat(l.file("key")); os.IsNotExist(err) {
		if _, err := run(ctx, nil, []string{"ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", door.mark, "-f", l.file("key")}); err != nil {
			return "", err
		}
	}
	public, err := os.ReadFile(l.file("key.pub"))
	if err != nil {
		return "", err
	}
	parts := strings.Fields(string(public))
	if len(parts) < 2 {
		return "", fmt.Errorf("%s holds no key", l.file("key.pub"))
	}
	// The user has seen the store's key before. The process gets the same one, and no way to
	// accept another.
	name := store.Host[strings.LastIndex(store.Host, "@")+1:]
	known, err := run(ctx, nil, []string{"ssh-keygen", "-F", name})
	if err != nil {
		return "", fmt.Errorf("this user has never signed in to %s: %w", name, err)
	}
	var hosts strings.Builder
	for line := range strings.Lines(known + "\n") {
		if !strings.HasPrefix(line, "#") {
			hosts.WriteString(line)
		}
	}
	if err := os.WriteFile(l.file("known_hosts"), []byte(hosts.String()), 0o600); err != nil {
		return "", err
	}
	store.Login = ""
	return store.Run(ctx, strings.NewReader(door.script), fmt.Sprintf("key=%s size=%d gate=%s mark=%s:$folder\n%s", quote(parts[0]+" "+parts[1]), len(door.script), door.name, door.mark, install))
}
