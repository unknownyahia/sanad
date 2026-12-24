package portal

import (
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	"sanad.internal/internal/answers"
)

// The pages for the platform's administrators. The API decides who is one.

func (p *page) mode() error {
	found, err := read[answers.WriteMode](p, at("admin", "write-mode"), nil)
	if err != nil {
		return err
	}
	return p.showMode(http.StatusOK, found, nil)
}

func (p *page) showMode(status int, found answers.WriteMode, mistakes []mistake) error {
	return p.show(status, "mode", view{Title: "The platform", Section: "mode", Mistakes: mistakes, Data: struct {
		answers.WriteMode
		Means, Graphs string
	}{found, answers.Modes[found.Mode], p.Graphs}})
}

func (p *page) setMode() error {
	mode, comment := p.r.PostForm.Get("mode"), strings.TrimSpace(p.r.PostForm.Get("comment"))
	var found answers.WriteMode
	var err error
	if comment == "" {
		if found, err = read[answers.WriteMode](p, at("admin", "write-mode"), nil); err != nil {
			return err
		}
		return p.showMode(http.StatusUnprocessableEntity, found, []mistake{{"comment", "Reason", "It is missing. It stays in the record."}})
	}
	if err := p.ask("PUT", at("admin", "write-mode"), nil, map[string]string{"mode": mode, "comment": comment}, nil, &found); err != nil {
		return err
	}
	return p.redirect("/admin")
}

// quotaForm is a quota as somebody has written it, for a new tenant or for one that is there.
type quotaForm struct {
	Name, Pods, CPU, Memory string
	Known                   bool
}

var name = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,38}[a-z0-9])?$`)

// read turns it into numbers, in the same form as the file of a tenant and the command line.
func (q quotaForm) read() (out answers.Quota, found []mistake) {
	wrong := func(id, label, text string) { found = append(found, mistake{id, label, text}) }
	if !name.MatchString(q.Name) {
		wrong("name", "Name", "It has to be 1 to 40 small letters, digits or hyphens, with a letter first and no hyphen at the end.")
	}
	var err error
	if out.Pods, err = strconv.Atoi(q.Pods); err != nil || out.Pods < 1 {
		wrong("pods", "Pods", "It has to be a whole number, such as 30.")
	}
	if cpu, err := resource.ParseQuantity(q.CPU); err != nil || cpu.MilliValue() < 1 {
		wrong("cpu", "CPU", "It has to be an amount of CPU, such as 4 or 500m.")
	} else {
		out.CPU = int(cpu.MilliValue())
	}
	if memory, err := resource.ParseQuantity(q.Memory); err != nil || memory.Value()>>20 < 1 {
		wrong("memory", "Memory", "It has to be an amount of memory, such as 8Gi.")
	} else {
		out.Memory = int(memory.Value() >> 20)
	}
	return out, found
}

func (p *page) onboardings() error { return p.showTenants(http.StatusOK, quotaForm{}, nil) }

func (p *page) showTenants(status int, typed quotaForm, mistakes []mistake) error {
	found, err := read[answers.Page[answers.Onboarding]](p, at("admin", "tenants"), nil)
	if err != nil {
		return err
	}
	if chosen := p.r.URL.Query().Get("change"); chosen != "" {
		for _, o := range found.Items {
			if o.Name == chosen {
				typed = quotaForm{o.Name, strconv.Itoa(o.Quota.Pods), strconv.Itoa(o.Quota.CPU) + "m", strconv.Itoa(o.Quota.Memory) + "Mi", true}
			}
		}
	}
	return p.show(status, "tenants", view{Title: "Tenants and quotas", Section: "tenants", Crumbs: []crumb{{"/admin", "Administration"}}, Mistakes: mistakes, Data: struct {
		Items []answers.Onboarding
		Typed quotaForm
	}{found.Items, typed}})
}

func (p *page) typedQuota() quotaForm {
	get := func(name string) string { return strings.TrimSpace(p.r.PostForm.Get(name)) }
	return quotaForm{Name: get("name"), Pods: get("pods"), CPU: get("cpu"), Memory: get("memory")}
}

func (p *page) addTenant() error {
	typed := p.typedQuota()
	quota, mistakes := typed.read()
	if len(mistakes) > 0 {
		return p.showTenants(http.StatusUnprocessableEntity, typed, mistakes)
	}
	var out answers.Onboarding
	if err := p.ask("POST", at("admin", "tenants"), nil, map[string]any{"name": typed.Name, "quota": quota}, nil, &out); err != nil {
		return p.refused(err, typed)
	}
	return p.redirect("/admin/tenants")
}

func (p *page) setQuota() error {
	typed := p.typedQuota()
	typed.Name, typed.Known = p.tenant(), true
	quota, mistakes := typed.read()
	if len(mistakes) > 0 {
		return p.showTenants(http.StatusUnprocessableEntity, typed, mistakes)
	}
	var out answers.Onboarding
	if err := p.ask("PUT", at("admin", "tenants", typed.Name, "quota"), nil, quota, nil, &out); err != nil {
		return p.refused(err, typed)
	}
	return p.redirect("/admin/tenants")
}

// refused shows what the API has against a tenant or a quota beside the form.
func (p *page) refused(err error, typed quotaForm) error {
	var known *problem
	if !errors.As(err, &known) || len(known.Violations) == 0 {
		return err
	}
	var found []mistake
	for _, v := range known.Violations {
		id := map[string]string{"name": "name", "quota.pods": "pods", "quota.cpuMillicores": "cpu", "quota.memoryMebibytes": "memory", "pods": "pods", "cpuMillicores": "cpu", "memoryMebibytes": "memory"}[v.Field]
		if id == "" {
			return err
		}
		found = append(found, mistake{id, strings.ToUpper(id[:1]) + id[1:], sentence(v.Message)})
	}
	return p.showTenants(http.StatusUnprocessableEntity, typed, found)
}

type revokeForm struct{ Image, Comment string }

func (p *page) revocations() error { return p.showRevocations(http.StatusOK, revokeForm{}, nil) }

func (p *page) showRevocations(status int, typed revokeForm, mistakes []mistake) error {
	found, err := read[answers.Page[answers.Revocation]](p, at("admin", "revocations"), p.paged("50"))
	if err != nil {
		return err
	}
	return p.show(status, "images", view{Title: "Revoked images", Section: "images", Crumbs: []crumb{{"/admin", "Administration"}}, Mistakes: mistakes, Data: struct {
		list[answers.Revocation]
		Typed revokeForm
	}{listed(p, found), typed}})
}

// revoke is final, so the person types the beginning of the digest once more.
func (p *page) revoke() error {
	typed := revokeForm{strings.TrimSpace(p.r.PostForm.Get("image")), strings.TrimSpace(p.r.PostForm.Get("comment"))}
	_, digest, _ := strings.Cut(typed.Image, "sha256:")
	var mistakes []mistake
	if len(digest) != 64 {
		mistakes = append(mistakes, mistake{"image", "Image", "It has to end with a digest, such as sha256:1111… with 64 characters after the colon."})
	} else if strings.TrimSpace(p.r.PostForm.Get("confirm")) != digest[:12] {
		mistakes = append(mistakes, mistake{"confirm", "First 12 characters of the digest", "These are not the first 12 characters of the digest above."})
	}
	if typed.Comment == "" {
		mistakes = append(mistakes, mistake{"comment", "Reason", "It is missing. It stays in the record."})
	}
	if len(mistakes) > 0 {
		return p.showRevocations(http.StatusUnprocessableEntity, typed, mistakes)
	}
	var out answers.Revocation
	if err := p.ask("POST", at("admin", "revocations"), nil, map[string]string{"image": typed.Image, "comment": typed.Comment}, nil, &out); err != nil {
		var known *problem
		if errors.As(err, &known) && len(known.Violations) > 0 {
			return p.showRevocations(http.StatusUnprocessableEntity, typed, []mistake{{"image", "Image", sentence(known.Violations[0].Message)}})
		}
		return err
	}
	return p.redirect("/admin/images")
}

func (p *page) record() error {
	since, until, mistakes := p.between()
	v := view{Title: "Record of changes", Section: "record", Crumbs: []crumb{{"/admin", "Administration"}}, Mistakes: mistakes, Data: listed(p, answers.Page[answers.Change]{})}
	if len(mistakes) > 0 {
		return p.show(http.StatusUnprocessableEntity, "record", v)
	}
	found, err := read[answers.Page[answers.Change]](p, at("admin", "events"), p.paged("50", "since", since, "until", until))
	if err != nil {
		return err
	}
	v.Data = listed(p, found)
	return p.show(http.StatusOK, "record", v)
}
