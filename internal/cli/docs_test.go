package cli

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Whoever follows a runbook copies its commands. So each one that a document shows has to be one
// that sanad takes: the command exists, with these flags and with as many other words.
func TestTheDocumentsShowCommandsThatWork(t *testing.T) {
	root := filepath.Join("..", "..")
	documents, _ := filepath.Glob(filepath.Join(root, "*.md"))
	err := filepath.WalkDir(filepath.Join(root, "docs"), func(path string, _ fs.DirEntry, err error) error {
		if filepath.Ext(path) == ".md" {
			documents = append(documents, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	shown := regexp.MustCompile("(?m)`sanad ([a-z][^`]*)`|^ *(?:lab/bin/)?sanad ([a-z].*)$")
	fenced := regexp.MustCompile(`(?sm)^ *~~~(?:bash|sh)\n(.*?)^ *~~~`)
	seen := 0
	for _, path := range documents {
		text, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		blocks := ""
		for _, block := range fenced.FindAllStringSubmatch(string(text), -1) {
			blocks += strings.ReplaceAll(block[1], "\\\n", " ") + "\n"
		}
		prose := fenced.ReplaceAllString(string(text), "")
		for _, found := range append(shown.FindAllStringSubmatch(prose, -1), shown.FindAllStringSubmatch(blocks, -1)...) {
			line := found[1] + found[2]
			if first, _, _ := strings.Cut(line, " "); line == first+" ..." || line == first && first != "version" {
				continue // the name of a whole group, such as sanad admin
			}
			seen++
			if trouble := cannot(words(line)); trouble != "" {
				t.Errorf("%s: sanad %s: %s", strings.TrimPrefix(path, root+"/"), line, trouble)
			}
		}
	}
	if seen < 40 {
		t.Errorf("only %d commands were found, so the test looks in the wrong place", seen)
	}
	for line, right := range map[string]bool{"app status --name web --tenant team-alpha": true, "app status web --tenant team-alpha": false, "app status --app web": false,
		"operation get ID --watch": true, "operation get --tenant team-alpha": false, "app stop": false, "operation close": true} {
		if trouble := cannot(words(line)); (trouble == "") != right {
			t.Errorf("sanad %s: %q", line, trouble)
		}
	}
}

// words takes a command line apart like a shell, up to a comment, a pipe or the next command.
func words(line string) (out []string) {
	for _, word := range regexp.MustCompile(`"[^"]*"|'[^']*'|\$\([^)]*\)|[^\s"']+`).FindAllString(line, -1) {
		if strings.ContainsAny(word[:1], "#|;&>)") {
			break
		}
		if short := strings.TrimRight(word, ";)"); short != word {
			return append(out, short)
		}
		out = append(out, strings.Trim(word, `"'`))
	}
	return out
}

// cannot says what sanad has against a command, without carrying it out. Whoever only names a
// command, without any other word, does not have to say what it needs.
func cannot(args []string) string {
	var out, wrong bytes.Buffer
	nothing := func(string) string { return "" }
	if Run(context.Background(), Env{Out: &out, Err: &wrong, Getenv: nothing}, append(args, "--help")) != worked {
		return strings.TrimSpace(wrong.String())
	}
	_, usage, ok := strings.Cut(out.String(), "Usage: sanad ")
	if !ok || strings.HasPrefix(usage, "COMMAND") {
		return "there is no such command"
	}
	usage, _, _ = strings.Cut(usage, "\n")
	takes := map[string]bool{} // whether a flag is followed by a value
	for _, flag := range regexp.MustCompile(`(?m)^  (--[a-z-]+)( [A-Z]+)? `).FindAllStringSubmatch(out.String(), -1) {
		takes[flag[1]] = flag[2] != ""
	}
	want, got := 0, 0
	for _, word := range strings.Fields(usage) {
		if strings.ToUpper(word) == word {
			want++
		}
	}
	rest := args[len(strings.Fields(usage))-want-1:]
	if len(rest) == 0 {
		return ""
	}
	for i := 0; i < len(rest); i++ {
		if name, _, whole := strings.Cut(rest[i], "="); !strings.HasPrefix(name, "-") {
			got++
		} else if takes[name] && !whole {
			i++
		}
	}
	if got != want {
		return "it has to be: sanad " + usage
	}
	return ""
}
