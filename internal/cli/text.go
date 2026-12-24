package cli

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"sigs.k8s.io/yaml"

	"sanad.internal/internal/answers"
)

type (
	membership  = answers.Membership
	operation   = answers.Operation
	application = answers.Application
	preview     = answers.Preview
)

func jsonText(body []byte) jsontext.Value { return jsontext.Value(body) }

func when(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Local().Format("2006-01-02 15:04:05")
}

func dash(text string) string { return or(text, "-") }

// table prints rows of columns. The first row holds the titles.
func table(w io.Writer, rows ...[]string) error {
	out := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, row := range rows {
		fmt.Fprintln(out, strings.Join(row, "\t"))
	}
	return out.Flush()
}

func next(w io.Writer, body []byte) error {
	var page struct {
		Cursor string `json:"nextCursor"`
	}
	if err := json.Unmarshal(body, &page); err != nil || page.Cursor == "" {
		return err
	}
	_, err := fmt.Fprintf(w, "There is more. Add --cursor %s\n", page.Cursor)
	return err
}

func (c *call) showPlatform(body []byte) error {
	var p answers.Platform
	if err := json.Unmarshal(body, &p); err != nil {
		return err
	}
	fmt.Fprintln(c.Out, answers.Modes[p.Mode])
	return nil
}

func (c *call) showTenants(body []byte) error {
	var page answers.Page[membership]
	if err := json.Unmarshal(body, &page); err != nil {
		return err
	}
	rows := [][]string{{"TENANT", "ROLES"}}
	for _, m := range page.Items {
		rows = append(rows, []string{m.Name, strings.Join(m.Roles, ", ")})
	}
	return table(c.Out, rows...)
}

func (c *call) showApps(body []byte) error {
	var page answers.Page[application]
	if err := json.Unmarshal(body, &page); err != nil {
		return err
	}
	rows := [][]string{{"APP", "HEALTH", "REASON", "PODS", "LIFE", "LAST SEEN"}}
	for _, a := range page.Items {
		rows = append(rows, []string{a.Name, a.Health.Status, dash(a.Health.Reason), a.Health.Pods(),
			a.Lifecycle, when(a.Health.Observed)})
	}
	if err := table(c.Out, rows...); err != nil {
		return err
	}
	return next(c.Out, body)
}

func (c *call) showApp(a application) error {
	h := a.Health
	says := h.Status
	message, next := a.Explain()
	if message != "" {
		says += ": " + message
	}
	serving := dash(a.Serving)
	if a.Serving != "" && a.Serving != a.Desired {
		serving += " (not the desired one)"
	}
	fmt.Fprintf(c.Out, "%s in %s is %s\n", a.Name, a.Tenant, says)
	var rows [][]string
	if next != "" {
		rows = append(rows, []string{"  Next", next})
	}
	rows = append(rows,
		[]string{"  Desired release", dash(a.Desired)},
		[]string{"  Serving release", serving},
		[]string{"  Pods", h.Pods() + " available"},
		[]string{"  Last seen", when(h.Observed)},
		[]string{"  Last operation", dash(a.Latest)})
	if a.Lifecycle != "active" {
		rows = append(rows, []string{"  Life", a.Lifecycle})
	}
	return table(c.Out, rows...)
}

func (c *call) showHistory(body []byte) error {
	var page answers.Page[answers.Release]
	if err := json.Unmarshal(body, &page); err != nil {
		return err
	}
	rows := [][]string{{"RELEASE", "STATE", "REQUESTED", "VERIFIED", "ROLLBACK", "IMAGE"}}
	for _, r := range page.Items {
		possible := "no"
		if r.Eligible {
			possible = "possible"
		}
		rows = append(rows, []string{r.ID, r.State, when(r.Created), when(r.Verified), possible, dash(answers.ShortImage(r.Image))})
	}
	if err := table(c.Out, rows...); err != nil {
		return err
	}
	return next(c.Out, body)
}

func (c *call) showOperations(body []byte) error {
	var page answers.Page[operation]
	if err := json.Unmarshal(body, &page); err != nil {
		return err
	}
	rows := [][]string{{"OPERATION", "APP", "TYPE", "STATE", "REASON", "BY", "REQUESTED"}}
	for _, op := range page.Items {
		rows = append(rows, []string{op.ID, op.App, op.Type, op.State, dash(op.Reason), op.By, when(op.Created)})
	}
	if err := table(c.Out, rows...); err != nil {
		return err
	}
	return next(c.Out, body)
}

func (c *call) showAudit(body []byte) error {
	var page answers.Page[answers.Event]
	if err := json.Unmarshal(body, &page); err != nil {
		return err
	}
	rows := [][]string{{"TIME", "OPERATION", "FROM", "TO", "REASON", "WHO"}}
	for _, e := range page.Items {
		rows = append(rows, []string{when(e.At), e.Operation, dash(e.From), e.To, dash(e.Reason), e.Actor})
	}
	if err := table(c.Out, rows...); err != nil {
		return err
	}
	return next(c.Out, body)
}

func (c *call) showPreview(tenant, name string, p preview) error {
	spec, err := yaml.JSONToYAML(p.Spec)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "This is only a preview. Nothing was requested.\n\n%s in %s would get this spec:\n\n  %s\n", name, tenant,
		strings.ReplaceAll(strings.TrimSpace(string(spec)), "\n", "\n  "))
	fmt.Fprintf(c.Out, "\n%s\n", p.Needs())
	for _, f := range p.Findings {
		kind := "Note"
		if f.Blocking {
			kind = "Not allowed"
		}
		fmt.Fprintf(c.Out, "%s: %s: %s\n", kind, f.Field, f.Message)
	}
	return nil
}

func (c *call) showAccepted(op operation) error {
	fmt.Fprintf(c.Out, "The request to %s %s in %s is %s. Nothing has changed in the cluster yet.\n", op.Type, op.App, op.Tenant, strings.ToLower(op.State))
	fmt.Fprintf(c.Out, "  Operation  %s\n  Release    %s\n", op.ID, dash(op.Release))
	fmt.Fprintf(c.Out, "Follow it with: sanad operation get %s --watch\n", op.ID)
	return nil
}

// showStep is one line for a change of an operation that is being followed.
func (c *call) showStep(op operation) error {
	fmt.Fprintf(c.Out, "%s  %-18s %s\n", when(op.Updated), op.State, op.Message)
	if op.State == "AwaitingApproval" && op.Review != "" {
		fmt.Fprintf(c.Out, "%s  %-18s %s\n", strings.Repeat(" ", 19), "", op.Review)
	}
	if op.Next != "" && (op.Final || op.Reason != "") {
		fmt.Fprintf(c.Out, "%s  %-18s %s\n", strings.Repeat(" ", 19), "", op.Next)
	}
	return nil
}

func (c *call) showOperation(body []byte) error {
	var op operation
	if err := json.Unmarshal(body, &op); err != nil {
		return err
	}
	kind := "open"
	if op.Final {
		kind = "final"
	}
	fmt.Fprintf(c.Out, "%s %s in %s\n", op.Type, op.App, op.Tenant)
	rows := [][]string{{"  State", fmt.Sprintf("%s (%s): %s", op.State, kind, op.Message)}, {"  Next", op.Next}}
	if op.Reason != "" {
		rows = append(rows, []string{"  Reason", op.Reason})
	}
	rows = append(rows, []string{"  Operation", op.ID}, []string{"  Release", dash(op.Release)}, []string{"  Requested", when(op.Created) + " by " + op.By})
	if op.Review != "" {
		rows = append(rows, []string{"  Review", op.Review})
	}
	if op.Reviewer != "" {
		rows = append(rows, []string{"  Approved by", op.Reviewer})
	}
	if op.Merge != "" {
		rows = append(rows, []string{"  Merged as", op.Merge})
	}
	if !op.Final {
		rows = append(rows, []string{"  Deadline", when(op.Deadline)})
	}
	if err := table(c.Out, rows...); err != nil || len(op.Events) == 0 {
		return err
	}
	fmt.Fprintln(c.Out)
	steps := [][]string{{"  TIME", "STATE", "REASON", "WHO"}}
	for _, e := range op.Events {
		steps = append(steps, []string{"  " + when(e.At), e.To, dash(e.Reason), e.Actor})
	}
	return table(c.Out, steps...)
}
