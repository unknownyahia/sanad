package cli

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/yaml"
)

// ask reads the command line, opens the session, and prints the answer to one question.
func (c *call) ask(ctx context.Context, path func() (string, url.Values, error), show func([]byte) error) error {
	address, query, err := path()
	if err == nil {
		err = c.open()
	}
	if err != nil {
		return err
	}
	body, err := c.get(ctx, address, query)
	if err != nil {
		return err
	}
	return c.answer(body, show)
}

// answer prints what the API has said, for a script as it is and for a person in words.
func (c *call) answer(body []byte, show func([]byte) error) error {
	if c.json {
		c.print(jsonText(body))
		return nil
	}
	return show(body)
}

func (c *call) platform(ctx context.Context) error {
	return c.ask(ctx, func() (string, url.Values, error) {
		_, err := c.parse()
		return "/v1/platform", nil, err
	}, c.showPlatform)
}

func (c *call) tenants(ctx context.Context) error {
	return c.ask(ctx, func() (string, url.Values, error) {
		_, err := c.parse()
		return "/v1/tenants", nil, err
	}, c.showTenants)
}

// pages adds the flags of a list that the API gives out in parts.
func (c *call) pages() func() url.Values {
	limit := c.flags.Int("limit", 50, "`NUMBER` of entries, at most 100")
	cursor := c.flags.String("cursor", "", "`TEXT` nextCursor of the page before")
	return func() url.Values {
		q := url.Values{"limit": {strconv.Itoa(*limit)}}
		if *cursor != "" {
			q.Set("cursor", *cursor)
		}
		return q
	}
}

func (c *call) apps(ctx context.Context) error {
	tenant, page := c.tenantFlag(), c.pages()
	return c.ask(ctx, func() (string, url.Values, error) {
		if _, err := c.parse(); err != nil {
			return "", nil, err
		}
		return at("tenants", *tenant, "applications"), page(), required("tenant", *tenant)
	}, c.showApps)
}

func (c *call) history(ctx context.Context) error {
	tenant, name, page := c.tenantFlag(), c.flags.String("name", "", "`NAME` of the app"), c.pages()
	return c.ask(ctx, func() (string, url.Values, error) {
		if _, err := c.parse(); err != nil {
			return "", nil, err
		}
		return at("tenants", *tenant, "applications", *name, "releases"), page(), required("tenant", *tenant, "name", *name)
	}, c.showHistory)
}

func (c *call) operations(ctx context.Context) error {
	tenant, name, page := c.tenantFlag(), c.flags.String("name", "", "`NAME` of an app, if only its operations matter"), c.pages()
	open := c.flags.Bool("open", false, "only operations that have not ended")
	return c.ask(ctx, func() (string, url.Values, error) {
		if _, err := c.parse(); err != nil {
			return "", nil, err
		}
		q := page()
		if *name != "" {
			q.Set("application", *name)
		}
		if *open {
			q.Set("open", "true")
		}
		return at("tenants", *tenant, "operations"), q, required("tenant", *tenant)
	}, c.showOperations)
}

func (c *call) audit(ctx context.Context) error {
	tenant, page, between := c.tenantFlag(), c.pages(), c.between()
	return c.ask(ctx, func() (string, url.Values, error) {
		if _, err := c.parse(); err != nil {
			return "", nil, err
		}
		return at("tenants", *tenant, "audit"), between(page()), required("tenant", *tenant)
	}, c.showAudit)
}

// between adds the flags of a list that has a time for each entry.
func (c *call) between() func(url.Values) url.Values {
	since := c.flags.String("since", "", "`TIME` of the first event, such as 2026-12-31T08:00:00Z")
	until := c.flags.String("until", "", "`TIME` after the last event")
	return func(q url.Values) url.Values {
		for name, value := range map[string]string{"since": *since, "until": *until} {
			if value != "" {
				q.Set(name, value)
			}
		}
		return q
	}
}

// document is the file of an app: its name and what the developer wants of it.
type document struct {
	Name string `json:"name"`
	Spec any    `json:"spec"`
}

const largestFile = 64 << 10 // the API takes no more

// load reads the file of an app. The API checks what is in it, and names every wrong field.
func (c *call) load(file, name string) (document, error) {
	var out document
	source := io.Reader(c.In)
	if file != "-" {
		opened, err := os.Open(file)
		if err != nil {
			return out, misuse("%s.", err)
		}
		defer opened.Close()
		source = opened
	}
	text, err := io.ReadAll(io.LimitReader(source, largestFile+1))
	if err != nil {
		return out, misuse("%s.", err)
	}
	if len(text) > largestFile {
		return out, misuse("%s is larger than 64 KiB.", file)
	}
	text, err = yaml.YAMLToJSONStrict(text)
	if err == nil {
		err = json.Unmarshal(text, &out, json.RejectUnknownMembers(true))
	}
	if err != nil {
		return out, misuse("%s has to be a YAML or JSON file with name and spec: %s.", file, strings.TrimSuffix(err.Error(), "."))
	}
	if name != "" && out.Name != "" && name != out.Name {
		return out, misuse("--name says %s, and %s says %s.", name, file, out.Name)
	}
	if out.Name = or(out.Name, name); out.Name == "" {
		return out, misuse("%s has no name.", file)
	}
	return out, nil
}

func (c *call) fileFlag() *string {
	return c.flags.String("file", "", "`FILE` that describes the app, or - for the standard input")
}

func (c *call) plan(ctx context.Context) error {
	tenant, name, file := c.tenantFlag(), c.flags.String("name", "", "`NAME` of the app, if the file has none"), c.fileFlag()
	if _, err := c.parse(); err != nil {
		return err
	}
	if err := required("tenant", *tenant, "file", *file); err != nil {
		return err
	}
	app, err := c.load(*file, *name)
	if err == nil {
		err = c.open()
	}
	if err != nil {
		return err
	}
	text, err := json.Marshal(app)
	if err != nil {
		return err
	}
	body, _, err := c.send(ctx, "POST", at("tenants", *tenant, "previews"), text, nil)
	if err != nil {
		return err
	}
	var p preview
	if err := json.Unmarshal(body, &p); err != nil {
		return err
	}
	if err := c.answer(body, func([]byte) error { return c.showPreview(*tenant, app.Name, p) }); err != nil {
		return err
	}
	for _, f := range p.Findings {
		if f.Blocking {
			return exit(refused)
		}
	}
	return nil
}

// mutation has the flags that every request for a change takes.
type mutation struct {
	tenant, name, base, key, epoch *string
	watch                          *bool
	limit                          *time.Duration
}

func (c *call) mutation(based bool) mutation {
	m := mutation{tenant: c.tenantFlag(), name: c.flags.String("name", "", "`NAME` of the app"), base: new(string),
		key:   c.flags.String("idempotency-key", "", "`UUID` of version 7, to send a request again whose answer was lost"),
		epoch: c.flags.String("recovery-epoch", "", "`EPOCH` that belongs to the key")}
	if based {
		m.base = c.flags.String("base", "", "`RELEASE` that the change builds on, if not the current one")
	}
	m.watch, m.limit = c.following()
	return m
}

func (c *call) following() (watch *bool, limit *time.Duration) {
	return c.flags.Bool("watch", false, "follow the operation to its end"),
		c.flags.Duration("timeout", 0, "how long --watch waits, such as 10m; without it there is no limit")
}

// check looks at the flags, and fills in the release that the change builds on. The API
// refuses the request if another change comes first.
func (m *mutation) check(ctx context.Context, c *call, based bool) error {
	if err := required("tenant", *m.tenant, "name", *m.name); err != nil {
		return err
	}
	if (*m.key == "") != (*m.epoch == "") {
		return misuse("--idempotency-key and --recovery-epoch belong together.")
	}
	if err := c.open(); err != nil || !based || *m.base != "" {
		return err
	}
	if *m.key != "" {
		return misuse("Add --base with the release of the first attempt, so that the request stays the same.")
	}
	var app application
	if err := c.read(ctx, at("tenants", *m.tenant, "applications", *m.name), &app); err != nil {
		return err
	}
	*m.base = app.Desired
	return nil
}

// submit sends a request, shows its operation, and follows it if that is wanted.
func (c *call) submit(ctx context.Context, m mutation, path string, body any) error {
	answer, err := c.request(ctx, path, body, *m.key, *m.epoch)
	var p *problem
	if errors.As(err, &p) && p.Key != "" && *m.base != "" {
		p.Detail += " The request builds on " + *m.base + ", so add --base " + *m.base + "."
	}
	if err != nil {
		return err
	}
	var op operation
	if err := json.Unmarshal(answer, &op); err != nil {
		return err
	}
	if err := c.answer(answer, func([]byte) error { return c.showAccepted(op) }); err != nil || !*m.watch {
		return err
	}
	return c.follow(ctx, op.ID, *m.limit, &op)
}

func (c *call) create(ctx context.Context) error {
	m, file := c.mutation(false), c.fileFlag()
	if _, err := c.parse(); err != nil {
		return err
	}
	if err := required("file", *file); err != nil {
		return err
	}
	app, err := c.load(*file, *m.name)
	if err != nil {
		return err
	}
	*m.name = app.Name
	if err := m.check(ctx, c, false); err != nil {
		return err
	}
	return c.submit(ctx, m, at("tenants", *m.tenant, "applications"), app)
}

func (c *call) update(ctx context.Context) error {
	m, file := c.mutation(true), c.fileFlag()
	if _, err := c.parse(); err != nil {
		return err
	}
	if err := required("file", *file); err != nil {
		return err
	}
	app, err := c.load(*file, *m.name)
	if err != nil {
		return err
	}
	*m.name = app.Name
	if err := m.check(ctx, c, true); err != nil {
		return err
	}
	return c.submit(ctx, m, at("tenants", *m.tenant, "applications", *m.name, "changes"), map[string]any{"baseRelease": *m.base, "spec": app.Spec})
}

func (c *call) rollback(ctx context.Context) error {
	m, target := c.mutation(true), c.flags.String("revision", "", "`RELEASE` to go back to, from sanad app history")
	if _, err := c.parse(); err != nil {
		return err
	}
	if err := required("revision", *target); err != nil {
		return err
	}
	if err := m.check(ctx, c, true); err != nil {
		return err
	}
	return c.submit(ctx, m, at("tenants", *m.tenant, "applications", *m.name, "rollback"), map[string]string{"baseRelease": *m.base, "targetRelease": *target})
}

func (c *call) decommission(ctx context.Context) error {
	return c.retire(ctx, "decommission", "This stops %s in %s for good. Nobody can start it again or roll it back. Its name stays reserved until somebody archives the app.")
}

func (c *call) archive(ctx context.Context) error {
	return c.retire(ctx, "archive", "This ends the life of %s in %s. It was removed already and cannot come back. Afterwards somebody else can take the name.")
}

// retire asks for a removal. Whoever wants it has to type the name of the app.
func (c *call) retire(ctx context.Context, what, warning string) error {
	m, confirm := c.mutation(true), c.flags.String("confirm", "", "`NAME` of the app once more; without it, sanad asks")
	if _, err := c.parse(); err != nil {
		return err
	}
	if err := m.check(ctx, c, true); err != nil {
		return err
	}
	if *confirm == "" {
		if c.json {
			return misuse("Add --confirm %s to say that you mean it.", *m.name)
		}
		fmt.Fprintf(c.Err, warning+"\nType the name of the app to go on: ", *m.name, *m.tenant)
		*confirm, _ = bufio.NewReader(io.LimitReader(c.In, 200)).ReadString('\n')
		*confirm = strings.TrimSpace(*confirm)
	}
	if *confirm != *m.name {
		return misuse("%q is not the name of the app, so nothing was requested.", *confirm)
	}
	return c.submit(ctx, m, at("tenants", *m.tenant, "applications", *m.name, what), map[string]string{"baseRelease": *m.base, "confirmName": *confirm})
}

func (c *call) operation(ctx context.Context) error {
	watch, limit := c.following()
	words, err := c.parse()
	if err == nil {
		err = c.open()
	}
	if err != nil {
		return err
	}
	if *watch {
		return c.follow(ctx, words[0], *limit, nil)
	}
	body, err := c.get(ctx, at("operations", words[0]), nil)
	if err != nil {
		return err
	}
	return c.answer(body, c.showOperation)
}

// follow looks at an operation until it has ended, and shows every change. An outage of the
// platform does not end it, because the operation goes on without sanad.
func (c *call) follow(ctx context.Context, id string, limit time.Duration, last *operation) error {
	if limit > 0 {
		limited, stop := context.WithTimeout(ctx, limit)
		defer stop()
		ctx = limited
	}
	silent := false
	for ; ; c.wait(ctx) {
		var op operation
		body, err := c.get(ctx, at("operations", id), nil)
		if err == nil {
			err = json.Unmarshal(body, &op)
		}
		var p *problem
		switch {
		case ctx.Err() != nil:
			if !c.json && last != nil {
				fmt.Fprintf(c.Err, "The time is over, and the operation is still %s. Follow it again with: sanad operation get %s --watch\n", last.State, id)
			}
			return exit(stillOpen)
		case errors.As(err, &p) && p.passes():
			if !silent {
				silent = true
				fmt.Fprintf(c.Err, "%s. The operation goes on, and sanad keeps asking.\n", p.Title)
			}
			continue
		case err != nil:
			return err
		}
		silent = false
		if last == nil || op.State != last.State || op.Reason != last.Reason || op.Message != last.Message {
			if err := c.answer(body, func([]byte) error { return c.showStep(op) }); err != nil {
				return err
			}
		}
		if last = &op; !op.Final {
			continue
		}
		if op.State == "Ready" || op.State == "Deleted" || op.State == "Archived" {
			return nil
		}
		return exit(unsuccessful)
	}
}

func (c *call) wait(ctx context.Context) {
	select {
	case <-time.After(c.Pause):
	case <-ctx.Done():
	}
}

func (c *call) status(ctx context.Context) error {
	tenant, name := c.tenantFlag(), c.flags.String("name", "", "`NAME` of the app")
	watch := c.flags.Bool("watch", false, "show every change until you stop it")
	limit := c.flags.Duration("timeout", 0, "how long --watch goes on, such as 10m; without it there is no limit")
	if _, err := c.parse(); err != nil {
		return err
	}
	if err := required("tenant", *tenant, "name", *name); err != nil {
		return err
	}
	if err := c.open(); err != nil {
		return err
	}
	if *limit > 0 {
		limited, stop := context.WithTimeout(ctx, *limit)
		defer stop()
		ctx = limited
	}
	for shown := ""; ; c.wait(ctx) {
		body, err := c.get(ctx, at("tenants", *tenant, "applications", *name), nil)
		if *watch && ctx.Err() != nil {
			return nil // it was asked to stop here
		}
		var app application
		if err == nil {
			err = json.Unmarshal(body, &app)
		}
		if err != nil {
			return err
		}
		if now := app.Essence(); now != shown {
			shown = now
			if err := c.answer(body, func([]byte) error { return c.showApp(app) }); err != nil {
				return err
			}
		}
		if !*watch {
			return nil
		}
	}
}

func (c *call) close(ctx context.Context) error {
	comment := c.flags.String("comment", "", "`TEXT` that says why, for the audit trail")
	words, err := c.parse()
	if err == nil {
		err = required("comment", *comment)
	}
	if err == nil {
		err = c.open()
	}
	if err != nil {
		return err
	}
	text, err := json.Marshal(map[string]string{"comment": *comment})
	if err != nil {
		return err
	}
	path := at("operations", words[0])
	body, again, err := c.send(ctx, "POST", path+"/close", text, nil)
	var p *problem
	if errors.As(err, &p) && p.Code == "operation_closed" && again {
		body, err = c.get(ctx, path, nil) // the answer to the first attempt was lost
	}
	if err != nil {
		return err
	}
	return c.answer(body, c.showOperation)
}
