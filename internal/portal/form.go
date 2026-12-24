package portal

import (
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"sanad.internal/api/v1alpha1"
	"sanad.internal/internal/answers"
)

// field is one value of an app. The form, its mistakes, the preview and the page of the app all
// use the same words for it.
type field struct {
	ID, Path, Label, Help string
	mode                  string // the only way of scaling that has it, or "" for both
	number                bool
	required              bool
}

var fields = []field{
	{ID: "image", Path: "image", Label: "Image", required: true},
	{ID: "port", Path: "port", Label: "Port", required: true, number: true, Help: "Where the app answers HTTP requests inside its Pod, from 1024 to 65535."},
	{ID: "cpu", Path: "resources.requests.cpu", Label: "CPU for each Pod", required: true, Help: "What a Pod is sure to get, such as 100m or 0.1."},
	{ID: "cpu-limit", Path: "resources.limits.cpu", Label: "Most CPU for each Pod", required: true, Help: "What a Pod can use while the worker has more, at most 2 or 2000m."},
	{ID: "memory", Path: "resources.requests.memory", Label: "Memory for each Pod", required: true, Help: "What a Pod is sure to get, such as 64Mi."},
	{ID: "memory-limit", Path: "resources.limits.memory", Label: "Most memory for each Pod", required: true, Help: "A Pod that needs more is stopped and started again. At most 2Gi."},
	{ID: "replicas", Path: "scaling.replicas", Label: "Number of Pods", number: true, mode: v1alpha1.Fixed, Help: "From 1 to 20. A single Pod means that the app is away whenever it is replaced."},
	{ID: "fewest", Path: "scaling.minReplicas", Label: "Fewest Pods", number: true, mode: v1alpha1.Auto, required: true, Help: "From 1 to 20."},
	{ID: "most", Path: "scaling.maxReplicas", Label: "Most Pods", number: true, mode: v1alpha1.Auto, required: true, Help: "From 1 to 20."},
	{ID: "target", Path: "scaling.targetCPUUtilization", Label: "Load to aim for, in percent", number: true, mode: v1alpha1.Auto, Help: "From 10 to 90. If the Pods use more of the CPU that they are sure to get, there will be more Pods."},
	{ID: "available", Path: "disruption.minAvailable", Label: "Pods that stay while a worker is emptied", number: true, Help: "Leave it empty for the default. That is 1, or 0 for an app with a single Pod."},
	{ID: "readiness", Path: "health.readinessPath", Label: "Path that says a Pod can take requests", Help: "It has to answer with 200. Otherwise the Pod gets no requests."},
	{ID: "liveness", Path: "health.livenessPath", Label: "Path that says a Pod is alive", Help: "It has to answer with 200. Otherwise the Pod is started again."},
	{ID: "startup", Path: "health.startupPath", Label: "Path that says a Pod has started", Help: "Until it answers with 200 for the first time, nobody asks the other two."},
}

// groups are the parts of the form that a mistake can be about as a whole.
var groups = map[string]field{
	"resources":          {ID: "resources", Label: "CPU and memory"},
	"scaling":            {ID: "scaling", Label: "Number of Pods"},
	"config.nonSecret":   {ID: "variables", Label: "Variables"},
	"config.secretRefs":  {ID: "secrets", Label: "Values from Secrets"},
	"config":             {ID: "variables", Label: "Variables"},
	"":                   {ID: "form", Label: "The form"},
	"resources.requests": {ID: "resources", Label: "CPU and memory"},
	"resources.limits":   {ID: "resources", Label: "CPU and memory"},
}

type (
	variable  struct{ Name, Value string }
	reference struct{ Env, Secret, Key string }
	mistake   struct{ ID, Label, Text string }
)

// form is an app as somebody has written it. Everything in it is a text, so whatever is wrong
// comes back exactly as it was typed.
type form struct {
	New       bool // or a change of an app
	App, Base string
	Mode      string
	Variables []variable
	Secrets   []reference
	values    map[string]string
	mistakes  []mistake
}

// fill writes an app into a form.
func fill(spec v1alpha1.ApplicationSpec) *form {
	number := func(n int32) string {
		if n == 0 {
			return ""
		}
		return strconv.Itoa(int(n))
	}
	f := &form{Mode: spec.Scaling.Mode, values: map[string]string{
		"image": spec.Image, "port": number(spec.Port),
		"cpu": spec.Resources.Requests.CPU, "cpu-limit": spec.Resources.Limits.CPU, "memory": spec.Resources.Requests.Memory, "memory-limit": spec.Resources.Limits.Memory,
		"replicas": number(spec.Scaling.Replicas), "fewest": number(spec.Scaling.MinReplicas), "most": number(spec.Scaling.MaxReplicas), "target": number(spec.Scaling.TargetCPUUtilization),
		"available": strconv.Itoa(int(spec.Disruption.MinAvailable)),
		"readiness": spec.Health.ReadinessPath, "liveness": spec.Health.LivenessPath, "startup": spec.Health.StartupPath}}
	for _, name := range slices.Sorted(maps.Keys(spec.Config.NonSecret)) {
		f.Variables = append(f.Variables, variable{name, spec.Config.NonSecret[name]})
	}
	for _, ref := range spec.Config.SecretRefs {
		f.Secrets = append(f.Secrets, reference(ref))
	}
	return f
}

// edit is fill for somebody who goes on writing. The default of a value that depends on another
// one stays empty, or it would be a mistake as soon as the other one changes.
func edit(spec v1alpha1.ApplicationSpec) *form {
	f := fill(spec)
	usual := int32(1)
	if max(spec.Scaling.Replicas, spec.Scaling.MinReplicas) == 1 {
		usual = 0
	}
	if spec.Disruption.MinAvailable == usual {
		f.values["available"] = ""
	}
	return f
}

// posted reads the form as the browser has sent it.
func posted(sent url.Values) *form {
	f := &form{App: strings.TrimSpace(sent.Get("name")), Base: sent.Get("base"), Mode: v1alpha1.Fixed, values: map[string]string{}}
	if sent.Get("mode") == v1alpha1.Auto {
		f.Mode = v1alpha1.Auto
	}
	for _, one := range fields {
		f.values[one.ID] = strings.TrimSpace(sent.Get(one.ID))
	}
	column := func(name string, row int) string {
		if all := sent[name]; row < len(all) {
			return all[row]
		}
		return ""
	}
	for row := range sent["variable"] {
		// A browser sends every end of a line as two characters.
		v := variable{strings.TrimSpace(column("variable", row)), strings.ReplaceAll(column("value", row), "\r\n", "\n")}
		if v != (variable{}) {
			f.Variables = append(f.Variables, v)
		}
	}
	for row := range sent["secret-variable"] {
		ref := reference{strings.TrimSpace(column("secret-variable", row)), strings.TrimSpace(column("secret", row)), strings.TrimSpace(column("secret-key", row))}
		if ref != (reference{}) {
			f.Secrets = append(f.Secrets, ref)
		}
	}
	return f
}

// keep takes the values of variables from the release before, where the form cannot show a
// difference. A browser turns every end of a line into the same one.
func (f *form) keep(before v1alpha1.ApplicationSpec) {
	for i, v := range f.Variables {
		if old, ok := before.Config.NonSecret[v.Name]; ok && strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(old) == v.Value {
			f.Variables[i].Value = old
		}
	}
}

// spec is what the API gets. A number that is none goes there as it was typed, because the API
// explains every mistake, and it would be too much to do that twice.
func (f *form) spec() map[string]any {
	out := map[string]any{}
	put := func(path string, value any) {
		into, names := out, strings.Split(path, ".")
		for _, name := range names[:len(names)-1] {
			if into[name] == nil {
				into[name] = map[string]any{}
			}
			into = into[name].(map[string]any)
		}
		into[names[len(names)-1]] = value
	}
	put("scaling.mode", f.Mode)
	put("resources.requests", map[string]any{}) // so that the API names what is missing in them
	put("resources.limits", map[string]any{})
	for _, one := range fields {
		text := f.values[one.ID]
		if text == "" || one.mode != "" && one.mode != f.Mode {
			continue
		}
		if n, err := strconv.ParseInt(text, 10, 32); one.number && err == nil {
			put(one.Path, n)
		} else {
			put(one.Path, text)
		}
	}
	variables, secrets := map[string]any{}, []any{}
	for _, v := range f.Variables {
		variables[v.Name] = v.Value
	}
	for _, ref := range f.Secrets {
		secrets = append(secrets, map[string]any{"env": ref.Env, "secret": ref.Secret, "key": ref.Key})
	}
	put("config", map[string]any{"nonSecret": variables, "secretRefs": secrets})
	return out
}

// own finds the mistakes that the API cannot see any more.
func (f *form) own() {
	for _, one := range fields {
		if one.required && f.values[one.ID] == "" && one.mode == f.Mode {
			f.blame(one.Path, "it is missing")
		}
	}
	seen := map[string]bool{}
	for i, v := range f.Variables {
		switch {
		case v.Name == "":
			f.add(fmt.Sprintf("variable-%d", i), "Variable "+strconv.Itoa(i+1), "its value has no name")
		case seen[v.Name]:
			f.add(fmt.Sprintf("variable-%d", i), "Variable "+strconv.Itoa(i+1), v.Name+" is there twice")
		}
		seen[v.Name] = true
	}
}

func (f *form) add(id, label, text string) {
	for _, known := range f.mistakes {
		if known.ID == id {
			return // one at a time is enough for a field
		}
	}
	f.mistakes = append(f.mistakes, mistake{id, label, sentence(text)})
}

// blame notes a mistake where the person can correct it. path is a place in the request.
func (f *form) blame(path, text string) {
	path = strings.TrimPrefix(strings.TrimPrefix(path, "spec"), ".")
	if path == "name" {
		f.add("name", "Name", text)
		return
	}
	for _, one := range fields {
		if one.Path == path {
			f.add(one.ID, one.Label, text)
			return
		}
	}
	if name, ok := strings.CutPrefix(path, "config.nonSecret."); ok {
		for i, v := range f.Variables {
			if v.Name == name {
				f.add(fmt.Sprintf("value-%d", i), "Value of "+name, text)
				return
			}
		}
	}
	if rest, ok := strings.CutPrefix(path, "config.secretRefs["); ok {
		row, part, _ := strings.Cut(rest, "]")
		if names := map[string][2]string{".env": {"secret-variable", "Variable"}, ".secret": {"secret", "Secret"}, ".key": {"secret-key", "Key"}}[part]; names[0] != "" {
			i, _ := strconv.Atoi(row)
			f.add(names[0]+"-"+row, fmt.Sprintf("%s %d of the values from Secrets", names[1], i+1), text)
			return
		}
	}
	group, ok := groups[path]
	if !ok {
		group = groups[""]
		text = path + ": " + text
	}
	f.add(group.ID, group.Label, text)
}

func (f *form) blameAll(found []answers.Violation) {
	for _, v := range found {
		f.blame(v.Field, v.Message)
	}
}

// Mistakes are in the order of the form.
func (f *form) Mistakes() []mistake {
	place := func(m mistake) int {
		order := []string{"form", "name", "image", "port", "resources", "cpu", "cpu-limit", "memory", "memory-limit", "scaling", "replicas", "fewest", "most", "target", "available",
			"readiness", "liveness", "startup", "variables", "secrets"}
		if i := slices.Index(order, m.ID); i >= 0 {
			return i
		}
		if strings.HasPrefix(m.ID, "secret") {
			return len(order) + 1
		}
		return slices.Index(order, "variables")
	}
	slices.SortStableFunc(f.mistakes, func(a, b mistake) int { return place(a) - place(b) })
	return f.mistakes
}

// Mistake is the one of an input or a group, or "".
func (f *form) Mistake(id string) string {
	for _, m := range f.mistakes {
		if m.ID == id {
			return m.Text
		}
	}
	return ""
}

// input is a field as the page shows it.
type input struct {
	field
	Value, Mistake string
}

func (i input) Number() bool { return i.number }

// Input finds a field by its ID, with whatever stands in it.
func (f *form) Input(id string) input {
	for _, one := range fields {
		if one.ID == id {
			return input{one, f.values[id], f.Mistake(id)}
		}
	}
	return input{field: field{ID: id}}
}

// text is an input of one of the small forms.
func text(v view, id, label, help, value string) input {
	out := input{field: field{ID: id, Label: label, Help: help}, Value: value}
	for _, m := range v.Mistakes {
		if m.ID == id {
			out.Mistake = m.Text
		}
	}
	return out
}

// between are the two inputs that narrow a list down to a time.
func between(v view) []input {
	return []input{text(v, "since", "From", "", v.Asked.Get("since")), text(v, "until", "Until", "", v.Asked.Get("until"))}
}

// cell is one input of a row of variables or Secrets.
type cell struct {
	ID, Name, Label, Value, Mistake string
	Lines                           int // for a value with several, which would lose its ends in a single line
}

// cells makes a row of two for a variable and its value, or of three for a value from a Secret.
func cells(f *form, row int, values ...string) (out struct{ Cells []cell }) {
	names, labels := []string{"variable", "value"}, []string{"Variable %d", "Value %d"}
	if len(values) == 3 {
		names, labels = []string{"secret-variable", "secret", "secret-key"}, []string{"Variable %d from a Secret", "Secret %d", "Key %d in the Secret"}
	}
	for i, value := range values {
		one := cell{ID: names[i] + "-" + strconv.Itoa(row), Name: names[i], Label: fmt.Sprintf(labels[i], row+1), Value: value}
		one.Mistake = f.Mistake(one.ID)
		if n := strings.Count(value, "\n"); n > 0 {
			one.Lines = min(n+2, 12)
		}
		out.Cells = append(out.Cells, one)
	}
	return out
}

// Blank is how many empty rows follow the full ones. Without a script, a page cannot add any.
func (f *form) Blank() []int { return []int{0, 1, 2} }

// sentence makes a finding of the API stand on its own.
func sentence(text string) string {
	letters := []rune(strings.TrimSpace(text))
	if len(letters) == 0 {
		return ""
	}
	letters[0] = unicode.ToUpper(letters[0])
	if !strings.ContainsRune(".!?", letters[len(letters)-1]) {
		letters = append(letters, '.')
	}
	return string(letters)
}

// row is a value of an app with its name, for everything that only shows it.
type row struct{ Label, Value string }

func rows(spec v1alpha1.ApplicationSpec) []row {
	f, out := fill(spec), []row{}
	for _, one := range fields {
		if text := f.values[one.ID]; text != "" && (one.mode == "" || one.mode == f.Mode) {
			out = append(out, row{one.Label, text})
		}
	}
	for _, v := range f.Variables {
		out = append(out, row{"Variable " + v.Name, v.Value})
	}
	for _, ref := range f.Secrets {
		out = append(out, row{"Variable " + ref.Env, "from the key " + ref.Key + " of the Secret " + ref.Secret})
	}
	return out
}

type difference struct{ Label, Before, After string }

// compare returns what is different, in the order of the form.
func compare(before, after v1alpha1.ApplicationSpec) []difference {
	old, out := rows(before), []difference{}
	for _, now := range rows(after) {
		i := slices.IndexFunc(old, func(r row) bool { return r.Label == now.Label })
		if i < 0 {
			out = append(out, difference{now.Label, "", now.Value})
			continue
		}
		if old[i].Value != now.Value {
			out = append(out, difference{now.Label, old[i].Value, now.Value})
		}
		old = slices.Delete(old, i, i+1)
	}
	for _, gone := range old {
		out = append(out, difference{gone.Label, gone.Value, ""})
	}
	return out
}
