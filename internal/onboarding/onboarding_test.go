package onboarding

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sanad.internal/internal/journal"
)

func TestTheDescriptionOfATenant(t *testing.T) {
	d, err := Read([]byte("name: alpha\ndevelopers: [dana]\nmaintainers: [mona, rita]\n"))
	if err != nil || d.Quota.Pods != 30 || d.Quota.CPU.String() != "4" || d.Quota.Memory.String() != "8Gi" {
		t.Fatalf("%+v, %v", d, err)
	}
	d, err = Read([]byte("name: alpha\ndevelopers: [dana]\nmaintainers: [mona]\nquota: {pods: 5, cpu: 500m, memory: 512Mi}\nforgeAccounts: {mona: [mona, mona-2]}\n"))
	if err != nil || d.Quota.Pods != 5 || d.Quota.CPU.MilliValue() != 500 || strings.Join(d.accounts("mona"), " ") != "mona mona-2" || strings.Join(d.accounts("dana"), " ") != "dana" {
		t.Fatalf("%+v, %v", d, err)
	}
	for name, text := range map[string]string{
		"no name":                           "developers: [dana]\nmaintainers: [mona]\n",
		"a name that no namespace can have": "name: Alpha\ndevelopers: [dana]\nmaintainers: [mona]\n",
		"nobody who approves":               "name: alpha\ndevelopers: [dana, omar]\n",
		"nobody who asks":                   "name: alpha\nmaintainers: [mona, rita]\n",
		"one person for everything":         "name: alpha\ndevelopers: [dana]\nmaintainers: [dana]\n",
		"somebody twice":                    "name: alpha\ndevelopers: [dana, dana]\nmaintainers: [mona]\n",
		"a name with a path":                "name: alpha\ndevelopers: [../dana]\nmaintainers: [mona]\n",
		"an account of a stranger":          "name: alpha\ndevelopers: [dana]\nmaintainers: [mona]\nforgeAccounts: {omar: [omar]}\n",
		"a misspelled field":                "name: alpha\ndeveloper: [dana]\nmaintainers: [mona]\n",
		"no room for a Pod":                 "name: alpha\ndevelopers: [dana]\nmaintainers: [mona]\nquota: {pods: 0}\n",
		"a part of a mebibyte":              "name: alpha\ndevelopers: [dana]\nmaintainers: [mona]\nquota: {memory: 1G}\n",
	} {
		if d, err := Read([]byte(text)); err == nil {
			t.Errorf("%s was accepted: %+v", name, d)
		}
	}
}

// Somebody asks for a removal, and another maintainer approves it.
func TestEveryTenantOfTheLabCanRemoveAnApp(t *testing.T) {
	files, _ := filepath.Glob("../../deploy/local/team-*.yaml")
	if len(files) < 2 {
		t.Fatalf("the lab has too few tenants: %v", files)
	}
	for _, file := range files {
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if d, err := Read(text); err != nil || len(d.Maintainers) < 2 {
			t.Errorf("%s needs two maintainers and has %v, %v", filepath.Base(file), d.Maintainers, err)
		}
	}
}

// The forge refuses an owner whose name is longer than 40 characters, or has two hyphens in a
// row or one at the end.
func TestNobodyCanGuessTheRepositoryOfATenant(t *testing.T) {
	form := regexp.MustCompile(`^[a-z](-?[a-z0-9])*-[a-z2-7]{8}/apps$`)
	for tenant, start := range map[string]string{
		"alpha":                 "alpha-",
		"a":                     "a-",
		strings.Repeat("b", 40): strings.Repeat("b", 31) + "-",
		strings.Repeat("c", 30) + "-" + strings.Repeat("d", 9): strings.Repeat("c", 30) + "-",
	} {
		seen := map[string]bool{}
		for range 100 {
			name := journal.NewRepository(tenant)
			owner, _, _ := strings.Cut(name, "/")
			if !strings.HasPrefix(name, start) || len(owner) != len(start)+8 || len(owner) > 40 || !form.MatchString(name) || seen[name] {
				t.Fatalf("%s got the repository %s", tenant, name)
			}
			seen[name] = true
		}
	}
}

func TestTheObjectsOfATenant(t *testing.T) {
	all, err := objects(journal.Tenant{Name: "alpha", Repository: "alpha-x7/apps", Pods: 7, Millicores: 1500, Mebibytes: 768})
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, o := range all {
		kinds[o["kind"].(string)]++
		if o["kind"] == "ResourceQuota" {
			hard := o["spec"].(object)["hard"].(object)
			for name, want := range map[string]string{"pods": "7", "requests.cpu": "1500m", "limits.cpu": "3000m", "requests.memory": "768Mi", "limits.memory": "768Mi", "services": "20"} {
				if hard[name] != want {
					t.Errorf("the quota allows %v of %s instead of %s", hard[name], name, want)
				}
			}
		}
	}
	text, _ := json.Marshal(all)
	if n := strings.Count(string(text), `"http://sanad-forge:3000/alpha-x7/apps.git"`); n != 2 || strings.Contains(string(text), "TENANT") || strings.Contains(string(text), "REPOSITORY") {
		t.Errorf("the project and the Argo CD application have to name the repository, and nothing may be left open: %s", text)
	}
	for _, kind := range []string{"Namespace", "ConfigMap", "ServiceAccount", "ResourceQuota", "NetworkPolicy", "AppProject", "Application"} {
		if kinds[kind] != 1 {
			t.Errorf("%d objects of the kind %s", kinds[kind], kind)
		}
	}
}
