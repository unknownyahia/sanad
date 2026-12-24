// Package cli is the command line sanad. It uses the platform's API and nothing else, so it
// can do exactly what the person who has signed in may do.
package cli

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"time"
)

// The exit codes are a contract with scripts. docs/cli.md explains them.
const (
	worked       = 0
	unexpected   = 1
	misused      = 2
	notAllowed   = 3
	missing      = 4
	refused      = 5
	conflicts    = 6
	unavailable  = 7
	unsuccessful = 8
	stillOpen    = 9
	interrupted  = 130
)

// Env is the world around the program. The tests bring their own.
type Env struct {
	In       io.Reader
	Out, Err io.Writer
	Getenv   func(string) string
	Folder   string                     // keeps the session
	Browse   func(address string) error // opens a page in the browser
	HTTP     *http.Client
	Patience time.Duration // for one answer, with all its repetitions
	Pause    time.Duration // between two looks at something that is being followed
}

// System is the environment of the real program.
func System() Env {
	folder, err := os.UserConfigDir()
	if err != nil {
		folder = "." // without a home folder, for example in a container
	}
	return Env{In: os.Stdin, Out: os.Stdout, Err: os.Stderr, Getenv: os.Getenv, Folder: filepath.Join(folder, "sanad"), Browse: browse,
		HTTP: &http.Client{Timeout: 20 * time.Second}, Patience: 45 * time.Second, Pause: 2 * time.Second}
}

func browse(address string) error {
	for _, command := range map[string][]string{"darwin": {"open"}, "windows": {"explorer"}}[runtime.GOOS] {
		return exec.Command(command, address).Start()
	}
	for _, command := range []string{"wslview", "xdg-open"} {
		if path, err := exec.LookPath(command); err == nil {
			return exec.Command(path, address).Start()
		}
	}
	return errors.New("no browser found")
}

// command is one thing that sanad can do.
type command struct {
	name, args, says string
	run              func(*call, context.Context) error
}

var commands = []command{
	{"auth login", "", "Sign in with the browser", (*call).login},
	{"auth status", "", "Show who is signed in, and their tenants and roles", (*call).whoami},
	{"auth logout", "", "End the session", (*call).logout},
	{"platform status", "", "Show whether the platform takes new work", (*call).platform},
	{"tenant list", "", "List your tenants and roles", (*call).tenants},
	{"app list", "", "List the apps of a tenant", (*call).apps},
	{"app plan", "", "Show what a request would ask for. Changes nothing.", (*call).plan},
	{"app create", "", "Request a new app", (*call).create},
	{"app update", "", "Request a changed app", (*call).update},
	{"app status", "", "Show whether an app is Ready, and which release serves", (*call).status},
	{"app history", "", "List the releases of an app", (*call).history},
	{"app rollback", "", "Request an earlier verified release again", (*call).rollback},
	{"app decommission", "", "Request that an app is removed from the cluster", (*call).decommission},
	{"app archive", "", "Request that the name of a removed app becomes free", (*call).archive},
	{"operation get", "ID", "Show one operation, or follow it to its end with --watch", (*call).operation},
	{"operation list", "", "List the operations of a tenant, newest first", (*call).operations},
	{"operation close", "ID", "Withdraw a request, or stop waiting for a merged release", (*call).close},
	{"audit list", "", "List the audit events of a tenant, oldest first", (*call).audit},
	{"admin status", "", "Show whether new work is paused, by whom, and what is in the way of opening", (*call).adminStatus},
	{"admin restrict", "", "Pause all new work", (*call).restrict},
	{"admin open", "", "Let new work begin again", (*call).reopen},
	{"admin tenants", "", "List every tenant with its quota", (*call).adminTenants},
	{"admin add-tenant", "NAME", "Write down that somebody wants a tenant. make tenant sets it up", (*call).addTenant},
	{"admin quota", "NAME", "Set the quota of a tenant", (*call).setQuota},
	{"admin revoke", "IMAGE", "Revoke an image for good", (*call).revokeImage},
	{"admin revocations", "", "List the revoked images, newest first", (*call).revocations},
	{"admin changes", "", "List what was changed in the settings, tenants, roles and images, newest first", (*call).changes},
	{"version", "", "Show the version of this program", (*call).version},
}

// call is one run of the program.
type call struct {
	Env
	command
	args  []string
	flags *flag.FlagSet
	json  bool

	session *session
}

// Run does what the arguments say, and returns the exit code.
func Run(ctx context.Context, env Env, args []string) int {
	if len(args) == 0 || slices.Contains([]string{"help", "-h", "-help", "--help"}, args[0]) {
		help(env.Out, "")
		return worked
	}
	c := &call{Env: env, json: wantsJSON(args)}
	for _, known := range commands {
		words := strings.Fields(known.name)
		if len(args) >= len(words) && slices.Equal(args[:len(words)], words) {
			c.command, c.args = known, args[len(words):]
		}
	}
	if c.run == nil {
		if help(env.Err, args[0]); len(args) > 1 && slices.Contains([]string{"help", "-h", "-help", "--help"}, args[1]) {
			return worked
		}
		return c.fail(misuse("sanad has no command %q.", strings.Join(args[:min(2, len(args))], " ")))
	}
	c.flags = flag.NewFlagSet("sanad "+c.name, flag.ContinueOnError)
	c.flags.SetOutput(io.Discard)
	c.flags.Func("output", "`FORMAT` of the answer: text or json", func(value string) error {
		c.json = value == "json"
		if value != "text" && value != "json" {
			return errors.New("it has to be text or json")
		}
		return nil
	})
	err := c.run(c, ctx)
	if errors.Is(err, flag.ErrHelp) {
		c.usage(env.Out)
		return worked
	}
	if ctx.Err() != nil {
		return interrupted
	}
	return c.fail(err)
}

// wantsJSON looks for --output json before the command line is read, because a script has to
// find the problem in the right place also if the command line is wrong.
func wantsJSON(args []string) bool {
	for i, arg := range args {
		name, value, _ := strings.Cut(strings.TrimPrefix(arg, "-"), "=")
		if value == "" && i+1 < len(args) {
			value = args[i+1]
		}
		if (name == "-output" || name == "output") && strings.HasPrefix(arg, "-") {
			return value == "json"
		}
	}
	return false
}

// parse reads the command line. Flags can stand before and after the other words, and there
// have to be as many of those as the command has names for.
func (c *call) parse() (words []string, err error) {
	for rest := c.args; ; {
		if err := c.flags.Parse(rest); errors.Is(err, flag.ErrHelp) {
			return nil, err
		} else if err != nil {
			return nil, misuse("%s.", err)
		}
		if c.flags.NArg() == 0 {
			break
		}
		words = append(words, c.flags.Arg(0))
		rest = c.flags.Args()[1:]
	}
	if names := strings.Fields(c.command.args); len(words) != len(names) {
		return nil, misuse("Write it as: sanad %s %s", c.name, strings.Join(append(names, "[flags]"), " "))
	}
	return words, nil
}

// exit is an error that only carries an exit code, because everything is said already.
type exit int

func (e exit) Error() string { return fmt.Sprintf("exit code %d", int(e)) }

// problem is an error that people and scripts can read. Its fields are those of the API's
// problems, and most of them come from there.
type problem struct {
	Title       string      `json:"title"`
	Status      int         `json:"status,omitzero"`
	Detail      string      `json:"detail,omitzero"`
	Code        string      `json:"code"`
	Correlation string      `json:"correlationId,omitzero"`
	Operation   string      `json:"operationId,omitzero"`
	Violations  []violation `json:"violations,omitempty"`

	// With these two, the same request can be sent again after its answer was lost.
	Key   string `json:"idempotencyKey,omitzero"`
	Epoch string `json:"recoveryEpoch,omitzero"`

	Rest jsontext.Value `json:",embed"` // everything else that the API says
	exit int
}

type violation struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

func (p *problem) Error() string { return strings.TrimSpace(p.Title + ". " + p.Detail) }

// misuse is a problem of the command line, which the API never sees.
func misuse(format string, words ...any) *problem {
	return &problem{Code: "usage", Title: "The command cannot be used like this", Detail: fmt.Sprintf(format, words...), exit: misused}
}

// fail tells what went wrong. A script finds the problem where it would find the answer.
func (c *call) fail(err error) int {
	var code exit
	var p *problem
	switch {
	case err == nil:
		return worked
	case errors.As(err, &code):
		return int(code)
	case !errors.As(err, &p):
		p = &problem{Code: "unexpected", Title: "Something unexpected happened", Detail: err.Error(), exit: unexpected}
	}
	if c.json {
		c.print(p)
		return p.exit
	}
	fmt.Fprintf(c.Err, "%s.", p.Title)
	if p.Detail != "" {
		fmt.Fprintf(c.Err, " %s", p.Detail)
	}
	fmt.Fprintln(c.Err)
	for _, v := range p.Violations {
		fmt.Fprintf(c.Err, "  %s: %s\n", v.Field, v.Message)
	}
	if p.Operation != "" {
		fmt.Fprintf(c.Err, "The operation is %s.\n", p.Operation)
	}
	if p.Key != "" {
		fmt.Fprintf(c.Err, "The request may have arrived. Send the same one again with these flags, and it is never carried out twice:\n  --idempotency-key %s --recovery-epoch %s\n", p.Key, p.Epoch)
	}
	if p.exit == unexpected && p.Correlation != "" {
		fmt.Fprintf(c.Err, "The operator can find it by its correlation ID %s.\n", p.Correlation)
	}
	return p.exit
}

// print writes one JSON document on one line.
func (c *call) print(document any) {
	line, err := json.Marshal(document, jsontext.AllowDuplicateNames(true))
	if err == nil {
		err = (*jsontext.Value)(&line).Compact()
	}
	if err != nil {
		fmt.Fprintln(c.Err, err)
		return
	}
	fmt.Fprintf(c.Out, "%s\n", line)
}

// help lists the commands, or only those that begin with a word if there are any.
func help(w io.Writer, first string) {
	fmt.Fprint(w, "sanad brings approved HTTP services into the cluster.\n\nUsage: sanad COMMAND [flags]\n\n")
	some := slices.ContainsFunc(commands, func(c command) bool { return strings.HasPrefix(c.name, first+" ") })
	for _, known := range commands {
		if !some || strings.HasPrefix(known.name, first+" ") {
			fmt.Fprintf(w, "  %-22s %s\n", strings.TrimSpace(known.name+" "+known.args), known.says)
		}
	}
	fmt.Fprint(w, "\nEach command explains its flags with --help. Every command takes --output json.\n"+
		"docs/cli.md describes the file of an app, the exit codes and the use in scripts.\n")
}

func (c *call) usage(w io.Writer) {
	fmt.Fprintf(w, "%s\n\nUsage: sanad %s [flags]\n\n", c.says, strings.TrimSpace(c.name+" "+c.command.args))
	c.flags.VisitAll(func(f *flag.Flag) {
		value, says := flag.UnquoteUsage(f)
		if f.DefValue != "" && f.DefValue != "false" && f.DefValue != "0s" && f.DefValue != "0" {
			says += " (" + f.DefValue + ")"
		}
		fmt.Fprintf(w, "  %-28s %s\n", strings.TrimSpace("--"+f.Name+" "+value), says)
	})
}

func (c *call) version(context.Context) error {
	if _, err := c.parse(); err != nil {
		return err
	}
	revision, modified := "unknown", ""
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			switch {
			case setting.Key == "vcs.revision":
				revision = setting.Value
			case setting.Key == "vcs.modified" && setting.Value == "true":
				modified = " with changes"
			}
		}
	}
	if c.json {
		c.print(map[string]string{"commit": revision + modified, "go": runtime.Version()})
		return nil
	}
	fmt.Fprintf(c.Out, "sanad, commit %s%s, %s\n", revision, modified, runtime.Version())
	return nil
}

// setting is a value that a flag gives, or else a variable of the environment.
func (c *call) setting(name, variable, says string) *string {
	value := c.flags.String(name, c.Getenv(variable), says+", or the variable "+variable)
	return value
}

func (c *call) tenantFlag() *string {
	return c.setting("tenant", "SANAD_TENANT", "`NAME` of the tenant")
}

func required(names ...string) error {
	for i := 0; i < len(names); i += 2 {
		if names[i+1] == "" {
			return misuse("--%s is missing.", names[i])
		}
	}
	return nil
}

func or(value, fallback string) string { return cmp.Or(value, fallback) }
