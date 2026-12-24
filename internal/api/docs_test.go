package api

import (
	"os"
	"regexp"
	"testing"
)

// docs/apps.md explains the refusals that developers meet, with the titles that they read.
func TestTheDevelopersPageNamesRealRefusals(t *testing.T) {
	page, err := os.ReadFile("../../docs/apps.md")
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile("problems.go")
	if err != nil {
		t.Fatal(err)
	}
	titles := map[string]bool{}
	for _, found := range regexp.MustCompile(`code\{"[a-z_]+", \d+, "([^"]+)"`).FindAllSubmatch(source, -1) {
		titles[string(found[1])] = true
	}
	named := regexp.MustCompile(`\*\*"([^"]+)"\*\*`).FindAllSubmatch(page, -1)
	if len(named) < 5 {
		t.Fatalf("found only %d titles", len(named))
	}
	for _, found := range named {
		if !titles[string(found[1])] {
			t.Errorf("the API never says %q", found[1])
		}
	}
}
