package onboarding

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"sanad.internal/deploy/base"
	"sanad.internal/internal/forge"
	"sanad.internal/internal/journal"
)

// Cluster runs kubectl with the operator's own access to the cluster.
type Cluster struct{ Context string }

func (c Cluster) kubectl(ctx context.Context, in string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--context", c.Context}, args...)...)
	cmd.Stdin = strings.NewReader(in)
	var out, failed strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &failed
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("kubectl %s: %w: %s", args[0], err, strings.TrimSpace(failed.String()))
	}
	return out.String(), nil
}

type object = map[string]any

// apply brings objects into the cluster, and returns the names of those that it has changed.
// Server-Side Apply leaves alone what others have added. It also keeps no copy of a Secret in
// an annotation, as the other way does.
func (c Cluster) apply(ctx context.Context, objects []object) ([]string, error) {
	text, err := json.Marshal(object{"apiVersion": "v1", "kind": "List", "items": objects})
	if err != nil {
		return nil, err
	}
	before, err := c.look(ctx, string(text))
	if err != nil {
		return nil, err
	}
	if _, err = c.kubectl(ctx, string(text), "apply", "-f", "-", "--server-side", "--force-conflicts", "--field-manager=sanad-onboarding"); err != nil {
		return nil, err
	}
	after, err := c.look(ctx, string(text))
	var changed []string
	for name, now := range after {
		if !reflect.DeepEqual(before[name], now) {
			changed = append(changed, name)
		}
	}
	slices.Sort(changed)
	return changed, err
}

// look returns those of the objects that exist, without what others keep in them. The status
// of a quota, for example, changes with every Pod, and Argo CD notes its running operation.
func (c Cluster) look(ctx context.Context, text string) (map[string]object, error) {
	found := map[string]object{}
	out, err := c.kubectl(ctx, text, "get", "-f", "-", "-o", "json", "--ignore-not-found")
	if err != nil || out == "" {
		return found, err
	}
	var list struct{ Items []object }
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, err
	}
	if len(list.Items) == 0 { // a single object comes without a list
		var one object
		if err := json.Unmarshal([]byte(out), &one); err != nil {
			return nil, err
		}
		list.Items = []object{one}
	}
	for _, o := range list.Items {
		about, _ := o["metadata"].(object)
		delete(o, "status")
		delete(o, "operation")
		for _, kept := range []string{"resourceVersion", "generation", "managedFields", "annotations"} {
			delete(about, kept)
		}
		found[fmt.Sprint(o["kind"], " ", about["name"])] = o
	}
	return found, nil
}

// objects returns everything of tenant.yaml, with this tenant's name, repository and quota.
func objects(t journal.Tenant) (all []object, err error) {
	text := strings.NewReplacer("TENANT", t.Name, "REPOSITORY", t.Repository).Replace(base.Tenant)
	for _, text := range strings.Split(text, "\n---\n") {
		var o object
		if err := yaml.Unmarshal([]byte(text), &o); err != nil {
			return nil, err
		}
		if o["kind"] == "ResourceQuota" {
			hard := o["spec"].(object)["hard"].(object)
			for name, value := range t.Hard() {
				hard[name] = value
			}
		}
		all = append(all, o)
	}
	return all, nil
}

// cluster applies the tenant's objects. The access to the repository comes first, so that
// Argo CD never looks for a repository that it cannot read.
func (s Setup) cluster(ctx context.Context, t journal.Tenant) error {
	if err := s.access(ctx, t); err != nil {
		return err
	}
	all, err := objects(t)
	if err != nil {
		return err
	}
	// A namespace with this name can belong to somebody else, who would then lose it to the tenant.
	owner, err := s.Cluster.kubectl(ctx, "", "get", "namespace", t.Name, "-o", `jsonpath={.metadata.name}/{.metadata.labels.sanad\.internal/tenant}`, "--ignore-not-found")
	if err != nil {
		return err
	}
	if owner != "" && owner != t.Name+"/"+t.Name {
		return fmt.Errorf("the namespace %s belongs to somebody else", t.Name)
	}
	// The lifecycle register belongs to the merge service. It is created here, and never touched again.
	register, err := s.Cluster.kubectl(ctx, "", "get", "configmap", "app-lifecycles", "-n", t.Name, "-o", "name", "--ignore-not-found")
	if err != nil {
		return err
	}
	if register != "" {
		all = slices.DeleteFunc(all, func(o object) bool { return o["kind"] == "ConfigMap" })
	}
	changed, err := s.Cluster.apply(ctx, all)
	if len(changed) > 0 {
		s.Say("cluster: set %s", strings.Join(changed, ", "))
	}
	return err
}

// access gives Argo CD a token that can read this one repository and do nothing else. A token
// that still works stays.
func (s Setup) access(ctx context.Context, t journal.Tenant) error {
	name, project, address := "repository-"+t.Name, "tenant-"+t.Name, s.InCluster+"/"+t.Repository+".git"
	out, err := s.Cluster.kubectl(ctx, "", "get", "secret", name, "-n", "argocd", "-o", "json", "--ignore-not-found")
	if err != nil {
		return err
	}
	if out != "" {
		var now struct{ Data map[string][]byte }
		if err := json.Unmarshal([]byte(out), &now); err != nil {
			return err
		}
		if string(now.Data["url"]) == address && string(now.Data["project"]) == project {
			if works, err := forge.New(s.Forge.Base, string(now.Data["password"]), time.Minute).CanRead(ctx, t.Repository); err != nil || works {
				return err
			}
		}
	}
	token, err := s.Admin.CreateToken(ctx, Reader, "Argo CD for "+t.Name, t.Repository, "read:repository")
	if err != nil {
		return err
	}
	_, err = s.Cluster.apply(ctx, []object{{
		"apiVersion": "v1", "kind": "Secret",
		"metadata":   object{"name": name, "namespace": "argocd", "labels": object{"argocd.argoproj.io/secret-type": "repository"}},
		"stringData": object{"type": "git", "url": address, "project": project, "username": Reader, "password": token},
	}})
	if err == nil {
		s.Say("cluster: Argo CD has a new token that reads %s", t.Repository)
	}
	return err
}
