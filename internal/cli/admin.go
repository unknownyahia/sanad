package cli

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"sanad.internal/internal/answers"
)

// The commands of the platform's administrators. The runbooks under docs/runbooks/ say when to
// use which one.

type (
	writeMode  = answers.WriteMode
	quota      = answers.Quota
	onboarding = answers.Onboarding
	revocation = answers.Revocation
)

func (c *call) comment() *string {
	return c.flags.String("comment", "", "`TEXT` that says why, for the record")
}

// waiting has the flags of a command whose effect comes a moment after the answer.
func (c *call) waiting(until string) (watch *bool, limit *time.Duration) {
	return c.flags.Bool("watch", false, "go on until "+until),
		c.flags.Duration("timeout", 0, "how long --watch waits, such as 10m; without it there is no limit")
}

func (c *call) adminStatus(ctx context.Context) error {
	return c.ask(ctx, func() (string, url.Values, error) {
		_, err := c.parse()
		return at("admin", "write-mode"), nil, err
	}, c.showMode)
}

// restrict pauses all new work. What has begun before comes to its end, and --watch waits for it.
func (c *call) restrict(ctx context.Context) error {
	watch, limit := c.waiting("no work from before the pause is left")
	body, err := c.setMode(ctx, "restricted")
	if err != nil {
		return err
	}
	return c.until(ctx, *watch, *limit, body, func() ([]byte, error) { return c.get(ctx, at("admin", "write-mode"), nil) }, func(body []byte) (bool, error) {
		var m writeMode
		err := json.Unmarshal(body, &m)
		return m.Unfinished.Merges+m.Unfinished.Jobs == 0, err
	}, c.showMode)
}

func (c *call) reopen(ctx context.Context) error {
	body, err := c.setMode(ctx, "open")
	if err != nil {
		return err
	}
	return c.answer(body, c.showMode)
}

func (c *call) setMode(ctx context.Context, mode string) ([]byte, error) {
	comment := c.comment()
	if _, err := c.parse(); err != nil {
		return nil, err
	}
	if err := required("comment", *comment); err != nil {
		return nil, err
	}
	return c.put(ctx, "PUT", at("admin", "write-mode"), map[string]string{"mode": mode, "comment": *comment})
}

// put opens the session and sends something that can be repeated without harm.
func (c *call) put(ctx context.Context, method, path string, body any) ([]byte, error) {
	if err := c.open(); err != nil {
		return nil, err
	}
	text, err := json.Marshal(body, json.Deterministic(true))
	if err != nil {
		return nil, err
	}
	answer, _, err := c.send(ctx, method, path, text, nil)
	return answer, err
}

// until shows an answer, and with watch it asks again and shows every other one, until it is
// what somebody waits for. An outage of the platform does not end that.
func (c *call) until(ctx context.Context, watch bool, limit time.Duration, body []byte, ask func() ([]byte, error), done func([]byte) (bool, error), show func([]byte) error) error {
	if limit > 0 {
		limited, stop := context.WithTimeout(ctx, limit)
		defer stop()
		ctx = limited
	}
	for shown := ""; ; c.wait(ctx) {
		if ctx.Err() != nil {
			return exit(stillOpen)
		}
		if body == nil {
			var p *problem
			var err error
			if body, err = ask(); errors.As(err, &p) && p.passes() {
				continue
			} else if err != nil {
				return err
			}
		}
		if string(body) != shown {
			shown = string(body)
			if err := c.answer(body, show); err != nil {
				return err
			}
		}
		if over, err := done(body); over || err != nil || !watch {
			return err
		}
		body = nil
	}
}

func (c *call) adminTenants(ctx context.Context) error {
	return c.ask(ctx, func() (string, url.Values, error) {
		_, err := c.parse()
		return at("admin", "tenants"), nil, err
	}, c.showOnboardings)
}

// quotaFlags take the numbers in the same form as the file of a tenant.
func (c *call) quotaFlags() func() (quota, error) {
	pods := c.flags.Int("pods", 0, "`NUMBER` of Pods at the same time")
	cpu := c.flags.String("cpu", "", "`AMOUNT` of CPU for all Pods together, such as 4 or 500m")
	memory := c.flags.String("memory", "", "`AMOUNT` of memory for all Pods together, such as 8Gi")
	return func() (q quota, err error) {
		if *pods == 0 {
			return q, misuse("--pods is missing.")
		}
		if err := required("cpu", *cpu, "memory", *memory); err != nil {
			return q, err
		}
		much, err := resource.ParseQuantity(*cpu)
		if err != nil {
			return q, misuse("--cpu %s is no amount of CPU, such as 4 or 500m.", *cpu)
		}
		room, err := resource.ParseQuantity(*memory)
		if err != nil {
			return q, misuse("--memory %s is no amount of memory, such as 8Gi.", *memory)
		}
		return quota{Pods: *pods, CPU: int(much.MilliValue()), Memory: int(room.Value() >> 20)}, nil
	}
}

func (c *call) addTenant(ctx context.Context) error {
	numbers := c.quotaFlags()
	words, err := c.parse()
	if err != nil {
		return err
	}
	q, err := numbers()
	if err != nil {
		return err
	}
	body, err := c.put(ctx, "POST", at("admin", "tenants"), map[string]any{"name": words[0], "quota": q})
	if err != nil {
		return err
	}
	return c.answer(body, c.showOnboarding)
}

func (c *call) setQuota(ctx context.Context) error {
	numbers := c.quotaFlags()
	watch, limit := c.waiting("the cluster has the new quota")
	words, err := c.parse()
	if err != nil {
		return err
	}
	q, err := numbers()
	if err != nil {
		return err
	}
	body, err := c.put(ctx, "PUT", at("admin", "tenants", words[0], "quota"), q)
	if err != nil {
		return err
	}
	// Somebody can set another quota in the meantime, so this must not send its own again.
	return c.until(ctx, *watch, *limit, body, func() ([]byte, error) {
		var page struct {
			Items []jsontext.Value `json:"items"`
		}
		if err := c.read(ctx, at("admin", "tenants"), &page); err != nil {
			return nil, err
		}
		for _, item := range page.Items {
			var o onboarding
			if err := json.Unmarshal(item, &o); err != nil || o.Name == words[0] {
				return item, err
			}
		}
		return nil, fmt.Errorf("the platform no longer has the tenant %s", words[0])
	}, func(body []byte) (bool, error) {
		var o onboarding
		err := json.Unmarshal(body, &o)
		return o.InForce, err
	}, c.showOnboarding)
}

// revokeImage is final, so whoever wants it has to type the beginning of the digest, as sanad app
// history shows it.
func (c *call) revokeImage(ctx context.Context) error {
	comment := c.comment()
	confirm := c.flags.String("confirm", "", "`TEXT` the first 12 characters of the digest once more; without it, sanad asks")
	watch, limit := c.waiting("no Pod can start with the image any more")
	words, err := c.parse()
	if err == nil {
		err = required("comment", *comment)
	}
	if err != nil {
		return err
	}
	_, digest, _ := strings.Cut(words[0], "sha256:")
	if len(digest) != 64 {
		return misuse("%s does not end with a digest, such as sha256:1111… with 64 characters.", words[0])
	}
	if *confirm == "" {
		if c.json {
			return misuse("Add --confirm %s to say that you mean it.", digest[:12])
		}
		fmt.Fprintf(c.Err, "Nobody can take this back. No new Pod can start with the image, for whichever app and in whichever tenant.\nType the first 12 characters of its digest to go on: ")
		*confirm, _ = bufio.NewReader(io.LimitReader(c.In, 200)).ReadString('\n')
		*confirm = strings.TrimSpace(*confirm)
	}
	if *confirm != digest[:12] {
		return misuse("%q is not the beginning of the digest, so nothing was revoked.", *confirm)
	}
	ask := func() ([]byte, error) {
		return c.put(ctx, "POST", at("admin", "revocations"), map[string]string{"image": words[0], "comment": *comment})
	}
	body, err := ask()
	if err != nil {
		return err
	}
	return c.until(ctx, *watch, *limit, body, ask, func(body []byte) (bool, error) {
		var r revocation
		err := json.Unmarshal(body, &r)
		return r.InForce, err
	}, c.showRevocation)
}

func (c *call) revocations(ctx context.Context) error {
	page := c.pages()
	return c.ask(ctx, func() (string, url.Values, error) {
		_, err := c.parse()
		return at("admin", "revocations"), page(), err
	}, c.showRevocations)
}

func (c *call) changes(ctx context.Context) error {
	page, between := c.pages(), c.between()
	return c.ask(ctx, func() (string, url.Values, error) {
		_, err := c.parse()
		return at("admin", "events"), between(page()), err
	}, c.showChanges)
}

func (c *call) showMode(body []byte) error {
	var m writeMode
	if err := json.Unmarshal(body, &m); err != nil {
		return err
	}
	fmt.Fprintln(c.Out, answers.Modes[m.Mode])
	rows := [][]string{{"  Since", when(m.At) + " by " + dash(m.By)}, {"  Comment", dash(m.Comment)}}
	if m.Mode != "open" {
		rows = append(rows, []string{"  Unfinished", m.Left()})
	}
	for _, o := range m.Obstacles {
		rows = append(rows, []string{"  In the way", o.Message})
	}
	return table(c.Out, rows...)
}

func (c *call) showOnboarding(body []byte) error {
	var o onboarding
	if err := json.Unmarshal(body, &o); err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "%s is %s, with a quota of %s. %s\n", o.Name, o.Status, o.Quota, dash(o.Reached()))
	return nil
}

func (c *call) showOnboardings(body []byte) error {
	var page answers.Page[onboarding]
	if err := json.Unmarshal(body, &page); err != nil {
		return err
	}
	rows := [][]string{{"TENANT", "STATUS", "PODS", "MILLICORES", "MIB", "IN THE CLUSTER", "REASON"}}
	for _, o := range page.Items {
		rows = append(rows, []string{o.Name, o.Status, fmt.Sprint(o.Quota.Pods), fmt.Sprint(o.Quota.CPU), fmt.Sprint(o.Quota.Memory), yes(o.InForce), dash(o.Reason)})
	}
	return table(c.Out, rows...)
}

func yes(is bool) string {
	if is {
		return "yes"
	}
	return "not yet"
}

func (c *call) showRevocation(body []byte) error {
	var r revocation
	if err := json.Unmarshal(body, &r); err != nil {
		return err
	}
	if !r.InForce {
		fmt.Fprintf(c.Out, "The platform refuses every new request with %s. The cluster gets the revocation within seconds.\n", r.Image)
		return nil
	}
	fmt.Fprintf(c.Out, "%s is revoked. No new Pod can start with it.\n", r.Image)
	if len(r.Apps) == 0 {
		fmt.Fprintln(c.Out, "No app needs it.")
	} else {
		fmt.Fprintf(c.Out, "These apps need a release with another image: %s\n", r.NeededBy())
	}
	return nil
}

func (c *call) showRevocations(body []byte) error {
	var page answers.Page[revocation]
	if err := json.Unmarshal(body, &page); err != nil {
		return err
	}
	rows := [][]string{{"REVOKED", "IN FORCE", "BY", "IMAGE", "NEEDED BY", "COMMENT"}}
	for _, r := range page.Items {
		rows = append(rows, []string{when(r.At), yes(r.InForce), dash(r.By), r.Image, dash(r.NeededBy()), dash(r.Comment)})
	}
	if err := table(c.Out, rows...); err != nil {
		return err
	}
	return next(c.Out, body)
}

func (c *call) showChanges(body []byte) error {
	var page answers.Page[answers.Change]
	if err := json.Unmarshal(body, &page); err != nil {
		return err
	}
	rows := [][]string{{"TIME", "WHO", "CHANGE", "TENANT", "PERSON", "VALUES", "COMMENT"}}
	for _, e := range page.Items {
		rows = append(rows, []string{when(e.At), e.Actor, e.Title(), dash(e.Tenant), dash(e.Person), dash(e.Values()), dash(e.Comment)})
	}
	if err := table(c.Out, rows...); err != nil {
		return err
	}
	return next(c.Out, body)
}
