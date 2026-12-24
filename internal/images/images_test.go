package images

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sanad.internal/internal/remote"
)

// These tests have a cosign of their own, which is this program under another name. It
// answers what the variables say. tests/m3/m3_01_images.py uses the real one.

const builder = "https://builders.example/right"

func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "cosign" {
		os.Exit(cosignStandIn(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// What cosign says about a signature by another key.
const otherKey = "failed to verify signature: could not verify envelope: accepted signatures do not match threshold, Found: 0, Expected 1"

func cosignStandIn(words []string) int {
	where := "REGISTRY"
	if slices.Contains(words, "--local-image") {
		where = "COPY"
	}
	answer := func(name string) string { return os.Getenv("FAKE_" + where + "_" + name) }
	fail := func(code int, text string) int {
		fmt.Fprintf(os.Stderr, "WARNING: something\nError: %s\nerror during command execution: %s\n", text, text)
		return code
	}
	if answer("AWAY") != "" {
		return fail(1, "Get \"http://localhost:5001/v2/\": connection refused")
	}
	switch words[0] {
	case "load":
		if err := os.CopyFS(os.Getenv("FAKE_LOADED"), os.DirFS(words[2])); err != nil {
			return fail(1, err.Error())
		}
	case "save":
		if err := os.CopyFS(words[2], os.DirFS(os.Getenv("FAKE_IMAGE"))); err != nil {
			return fail(1, err.Error())
		}
		if lost := os.Getenv("FAKE_LOST"); lost != "" { // the registry has everything else, also the signatures
			return fail(1, lost)
		}
	case "verify":
		switch answer("SIGNER") {
		case "nobody":
			return fail(10, "no signatures found")
		case "fades": // the registry goes away while cosign reads the signatures, so it finds none
			if os.Mkdir(filepath.Join(os.Getenv("FAKE_IMAGE"), "gone"), 0o700) == nil {
				return fail(10, "no signatures found")
			}
			return fail(1, "Get \"http://localhost:5001/v2/\": connection refused")
		case "other":
			return fail(1, "no matching attestations: "+otherKey)
		case "others":
			return fail(1, "no matching attestations: "+otherKey+"\n"+otherKey)
		case "unreadable":
			return fail(1, "no matching attestations: "+otherKey+"\nGet \"http://localhost:5001/v2/\": connection refused")
		}
	case "verify-attestation":
		if answer("BUILDERS") == "" {
			return fail(1, "none of the attestations matched the predicate type: https://slsa.dev/provenance/v1, found: https://sigstore.dev/cosign/sign/v1")
		}
		for _, id := range strings.Fields(answer("BUILDERS")) {
			statement := fmt.Sprintf(`{"predicateType":%q,"predicate":{"runDetails":{"builder":{"id":%q}}}}`, provenance, id)
			fmt.Printf("{\"payloadType\":\"application/vnd.in-toto+json\",\"payload\":%q}\n", base64.StdEncoding.EncodeToString([]byte(statement)))
		}
	}
	return 0
}

// newKeeper returns a keeper whose image is right in every way, and the image. The store is
// a local folder, or a new one on the computer in IMAGE_STORE.
func newKeeper(t *testing.T) (Keeper, string) {
	t.Helper()
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	folder := t.TempDir()
	if err := os.Symlink(program, filepath.Join(folder, "cosign")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", folder+":"+os.Getenv("PATH"))
	for _, where := range []string{"REGISTRY", "COPY"} {
		t.Setenv("FAKE_"+where+"_SIGNER", "right")
		t.Setenv("FAKE_"+where+"_BUILDERS", builder)
		t.Setenv("FAKE_"+where+"_AWAY", "")
	}
	copies := remote.Folder{Path: filepath.Join(t.TempDir(), "images")}
	if host := os.Getenv("IMAGE_STORE"); host != "" {
		store := remote.Folder{Host: host, Path: "sanad-recovery/test-images-" + filepath.Base(filepath.Dir(folder))}
		copies = remote.Folder{Host: host, Path: store.Path + "/images"}
		t.Cleanup(func() {
			if _, err := store.Run(context.Background(), nil, `rm -rf "$folder"`); err != nil {
				t.Error(err)
			}
		})
	}
	k := Keeper{Key: "release.pub", Builder: builder, Copies: copies, Work: filepath.Join(t.TempDir(), "work")}
	return k, build(t, "one platform", "layer 1", "layer 2")
}

// build saves an image as cosign does, and makes it the one that the registry has.
func build(t *testing.T, config string, layers ...string) string {
	t.Helper()
	folder := t.TempDir()
	index := map[string]any{"schemaVersion": 2, "manifests": []any{manifest(t, folder, config, layers...)}}
	return finish(t, folder, index["manifests"].([]any)[0].(map[string]any)["digest"].(string))
}

func finish(t *testing.T, folder, digest string) string {
	t.Helper()
	put(t, filepath.Join(folder, "index.json"), []byte(`{"manifests":[{"digest":"`+digest+`"}]}`))
	put(t, filepath.Join(folder, "oci-layout"), []byte(`{"imageLayoutVersion":"1.0.0"}`))
	t.Setenv("FAKE_IMAGE", folder)
	return "localhost:5001/approved/demo@" + digest
}

func put(t *testing.T, file string, content []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, content, 0o600); err != nil {
		t.Fatal(err)
	}
}

func blob(t *testing.T, folder string, content []byte) map[string]any {
	t.Helper()
	sum := sha256.Sum256(content)
	digest := hex.EncodeToString(sum[:])
	put(t, filepath.Join(folder, "blobs", "sha256", digest), content)
	return map[string]any{"digest": "sha256:" + digest, "size": len(content)}
}

func manifest(t *testing.T, folder, config string, layers ...string) map[string]any {
	t.Helper()
	var parts []any
	for _, layer := range layers {
		parts = append(parts, blob(t, folder, []byte(layer)))
	}
	text, err := json.Marshal(map[string]any{"schemaVersion": 2, "config": blob(t, folder, []byte(config)), "layers": parts})
	if err != nil {
		t.Fatal(err)
	}
	return blob(t, folder, text)
}

// attach adds a signature or a provenance as cosign does: a manifest of its own that names the image as
// its subject. The index in the folder does not name it.
func attach(t *testing.T, folder, digest, bundle string) {
	t.Helper()
	text, err := json.Marshal(map[string]any{"schemaVersion": 2, "config": blob(t, folder, []byte("{}")), "layers": []any{blob(t, folder, []byte(bundle))},
		"subject": map[string]any{"digest": digest}, "artifactType": "application/vnd.dev.sigstore.bundle.v0.3+json"})
	if err != nil {
		t.Fatal(err)
	}
	blob(t, folder, text)
}

// on returns the names of all files on the store, without the folders of other images.
func on(t *testing.T, k Keeper) []string {
	t.Helper()
	out, err := k.Copies.Run(context.Background(), nil, `[ ! -d "$folder" ] || (cd "$folder" && find . -type f)`)
	if err != nil {
		t.Fatal(err)
	}
	return slices.Sorted(slices.Values(strings.Fields(out)))
}

func TestWhichImagesCanBeTrusted(t *testing.T) {
	k, image := newKeeper(t)
	cases := []struct {
		signer, builders, wrong string
	}{
		{"right", builder, ""},
		{"right", "https://builders.example/other " + builder, ""},
		{"nobody", builder, "no signature"},
		{"other", builder, "no signature"},
		{"others", builder, "no signature"},
		{"right", "", "no provenance"},
		{"right", "https://builders.example/other", "another builder"},
		{"right", builder + "/x", "another builder"},
	}
	for _, c := range cases {
		t.Setenv("FAKE_REGISTRY_SIGNER", c.signer)
		t.Setenv("FAKE_REGISTRY_BUILDERS", c.builders)
		wrong, err := k.Check(t.Context(), image)
		if err != nil || (wrong == "") != (c.wrong == "") || !strings.Contains(wrong, c.wrong) {
			t.Errorf("signed by %s and built by %q: %q, %v, want %q", c.signer, c.builders, wrong, err, c.wrong)
		}
	}
	for _, signer := range []string{"unreadable", "fades"} {
		t.Setenv("FAKE_REGISTRY_SIGNER", signer)
		if wrong, err := k.Check(t.Context(), image); err == nil || wrong != "" {
			t.Errorf("%s: a signature that could not be read must give no answer, not %q", signer, wrong)
		}
	}
	t.Setenv("FAKE_REGISTRY_AWAY", "yes")
	if wrong, err := k.Check(t.Context(), image); err == nil || wrong != "" {
		t.Errorf("without the registry there must be no answer, not %q", wrong)
	}
}

// The first test of package 3.1.
func TestACopyIsCompleteOrDoesNotCount(t *testing.T) {
	k, image := newKeeper(t)
	digest, _ := Digest(image)
	if found, err := k.Copied(t.Context()); err != nil || len(found) != 0 {
		t.Errorf("an empty store has %v, %v", found, err)
	}
	source := os.Getenv("FAKE_IMAGE")
	parts, err := os.ReadDir(filepath.Join(source, "blobs", "sha256"))
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 4 {
		t.Fatalf("the image has %d parts", len(parts))
	}
	for _, part := range parts {
		file := filepath.Join(source, "blobs", "sha256", part.Name())
		right, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
		if err := k.Copy(t.Context(), image, false); err == nil {
			t.Errorf("the image was copied without the part %s", part.Name())
		}
		put(t, file, append(slices.Clone(right), ' ')) // another content under the old name
		if err := k.Copy(t.Context(), image, false); err == nil {
			t.Errorf("the image was copied with a wrong part %s", part.Name())
		}
		put(t, file, right)
	}
	for _, name := range on(t, k) {
		t.Errorf("a copy that failed has left %s on the store", name)
	}
	if err := k.Copy(t.Context(), image, false); err != nil {
		t.Fatal(err)
	}
	if found, err := k.Copied(t.Context()); err != nil || len(found) != 1 || !found[digest] {
		t.Errorf("the store has %v, %v", found, err)
	}
	if files := on(t, k); len(files) != 5 {
		t.Errorf("the store has %d files instead of four parts and the index: %v", len(files), files)
	}
	if left, err := os.ReadDir(k.Work); err != nil || len(left) != 0 {
		t.Errorf("something is left in the work folder: %v, %v", left, err)
	}
}

func TestTheCopyIsCheckedLikeTheOriginal(t *testing.T) {
	k, image := newKeeper(t)
	for name, value := range map[string]string{"SIGNER": "nobody", "BUILDERS": "https://builders.example/other", "AWAY": "yes"} {
		right := os.Getenv("FAKE_COPY_" + name)
		t.Setenv("FAKE_COPY_"+name, value)
		if err := k.Copy(t.Context(), image, false); err == nil {
			t.Errorf("a copy counts with %s=%s", name, value)
		}
		t.Setenv("FAKE_COPY_"+name, right)
	}
	if files := on(t, k); len(files) != 0 {
		t.Errorf("the store has %v", files)
	}
}

func TestImagesShareTheirParts(t *testing.T) {
	k, first := newKeeper(t)
	if err := k.Copy(t.Context(), first, false); err != nil {
		t.Fatal(err)
	}
	second := build(t, "another configuration", "layer 1", "layer 3")
	if err := k.Copy(t.Context(), second, false); err != nil {
		t.Fatal(err)
	}
	if files := on(t, k); len(files) != 4+3+2 {
		t.Errorf("four parts, three new ones and two indexes are expected, not %v", files)
	}
	// All parts are there already, for example because only the index was lost.
	digest, _ := Digest(second)
	if _, err := k.Copies.Run(t.Context(), nil, `rm "$folder/`+digest+`.json"`); err != nil {
		t.Fatal(err)
	}
	if err := k.Copy(t.Context(), second, false); err != nil {
		t.Error(err)
	}
	if files := on(t, k); len(files) != 9 {
		t.Errorf("the second try has left %v", files)
	}
	t.Setenv("FAKE_REGISTRY_AWAY", "yes")
	if err := k.Copy(t.Context(), second, false); err != nil {
		t.Errorf("a complete copy needs no registry: %v", err)
	}
}

// This is needed before a rollback, whose image the registry can have lost since.
func TestACopyDoesNotShowThatTheRegistryHasTheImage(t *testing.T) {
	k, image := newKeeper(t)
	for _, again := range []bool{false, true} {
		if err := k.Copy(t.Context(), image, again); err != nil {
			t.Fatal(err)
		}
	}
	before := on(t, k)
	t.Setenv("FAKE_REGISTRY_AWAY", "yes")
	if err := k.Copy(t.Context(), image, false); err != nil {
		t.Errorf("a copy that is there was not enough: %v", err)
	}
	if err := k.Copy(t.Context(), image, true); err == nil {
		t.Error("without the registry, the image counts as read again")
	}
	if after := on(t, k); !slices.Equal(before, after) {
		t.Errorf("the store had %v and has %v now", before, after)
	}
}

func TestAnImageForSeveralPlatforms(t *testing.T) {
	k, _ := newKeeper(t)
	folder := t.TempDir()
	text, err := json.Marshal(map[string]any{"schemaVersion": 2, "manifests": []any{
		manifest(t, folder, "for amd64", "layer a"), manifest(t, folder, "for arm64", "layer b")}})
	if err != nil {
		t.Fatal(err)
	}
	image := finish(t, folder, blob(t, folder, text)["digest"].(string))
	sum := sha256.Sum256([]byte("layer b"))
	last := filepath.Join(folder, "blobs", "sha256", hex.EncodeToString(sum[:]))
	if err := os.Rename(last, last+".gone"); err != nil {
		t.Fatal(err)
	}
	if err := k.Copy(t.Context(), image, false); err == nil {
		t.Error("the copy counts, although one platform lacks its layer")
	}
	if err := os.Rename(last+".gone", last); err != nil {
		t.Fatal(err)
	}
	if err := k.Copy(t.Context(), image, false); err != nil {
		t.Error(err)
	}
}

// The answers are those of cosign 3.1.7 and the lab's registry.
func TestSignaturesDoNotShowThatTheImageIsThere(t *testing.T) {
	k, image := newKeeper(t)
	if wrong, err := k.Whole(t.Context(), image); err != nil || wrong != "" {
		t.Fatalf("a complete image: %q, %v", wrong, err)
	}
	for _, answer := range []string{
		"signed entity: entity not found in registry, error: GET http://localhost:5001/v2/approved/fixture/manifests/sha256:e7a1: MANIFEST_UNKNOWN: manifest unknown; unknown manifest name=approved/fixture revision=sha256:e7a1",
		"appending signed image: GET http://localhost:5001/v2/approved/fixture/blobs/sha256:70f3: BLOB_UNKNOWN: blob unknown to registry; sha256:70f3",
	} {
		t.Setenv("FAKE_LOST", answer)
		if wrong, err := k.Check(t.Context(), image); err != nil || wrong != "" {
			t.Errorf("the signatures are still there: %q, %v", wrong, err)
		}
		if wrong, err := k.Whole(t.Context(), image); err != nil || wrong != "the registry has lost a part of it" {
			t.Errorf("%q, %v after %s", wrong, err, answer)
		}
	}
	t.Setenv("FAKE_LOST", `getting referrers: Get "http://localhost:5001/v2/": dial tcp 127.0.0.1:5001: connect: connection refused`)
	if wrong, err := k.Whole(t.Context(), image); err == nil || wrong != "" {
		t.Errorf("a registry that does not answer has lost nothing: %q, %v", wrong, err)
	}
	if left, err := os.ReadDir(k.Work); err != nil || len(left) != 0 {
		t.Errorf("something is left in the work folder: %v, %v", left, err)
	}
}

// Packages 3.1 and 4.5: the registry was lost, and the recovery store has the image.
func TestARestoredImageIsTheSameAndIsCheckedAgain(t *testing.T) {
	k, _ := newKeeper(t)
	folder := t.TempDir()
	text, err := json.Marshal(map[string]any{"schemaVersion": 2, "manifests": []any{
		manifest(t, folder, "for amd64", "layer a", "layer c"), manifest(t, folder, "for arm64", "layer b", "layer c")}})
	if err != nil {
		t.Fatal(err)
	}
	image := finish(t, folder, blob(t, folder, text)["digest"].(string))
	digest, _ := Digest(image)
	attach(t, folder, "sha256:"+digest, "the signature")
	attach(t, folder, "sha256:"+digest, "the provenance")
	loaded := func(name string) string {
		into := filepath.Join(t.TempDir(), name)
		t.Setenv("FAKE_LOADED", into)
		return into
	}

	into := loaded("nothing")
	if err := k.Restore(t.Context(), image); err == nil || !strings.Contains(err.Error(), "no copy of it") {
		t.Errorf("an image without a copy came back: %v", err)
	}
	// What belongs to another image stays on the store, also if it mentions this one.
	another := t.TempDir()
	if text, err = json.Marshal(map[string]any{"schemaVersion": 2, "manifests": []any{manifest(t, another, "for amd64", "layer a", "layer c"), map[string]any{"digest": "sha256:" + digest}}}); err != nil {
		t.Fatal(err)
	}
	other := blob(t, another, text)["digest"].(string)
	attach(t, another, other, "another signature")
	if _, err := k.Copies.Run(t.Context(), nil, `mkdir -p "$folder"/blobs/sha256`); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(another, "blobs", "sha256", "*"))
	for _, file := range files {
		content, err := os.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		defer content.Close()
		if _, err := k.Copies.Run(t.Context(), content, `cat >"$folder"/blobs/sha256/`+filepath.Base(file)); err != nil {
			t.Fatal(err)
		}
	}
	if err := k.Copy(t.Context(), image, false); err != nil {
		t.Fatal(err)
	}
	if err := k.Restore(t.Context(), image); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"index.json", "oci-layout"} {
		want, _ := os.ReadFile(filepath.Join(folder, name))
		if got, err := os.ReadFile(filepath.Join(into, name)); err != nil || strings.ReplaceAll(string(got), " ", "") != strings.ReplaceAll(string(want), " ", "") {
			t.Errorf("%s is %q, %v", name, got, err)
		}
	}
	// Eight parts of the image, and the signature and the provenance with a manifest each and an empty configuration for both.
	want, _ := os.ReadDir(filepath.Join(folder, "blobs", "sha256"))
	got, _ := os.ReadDir(filepath.Join(into, "blobs", "sha256"))
	names := func(files []os.DirEntry) (out []string) {
		for _, file := range files {
			out = append(out, file.Name())
		}
		return out
	}
	if len(want) != 13 || !slices.Equal(names(got), names(want)) {
		t.Errorf("%d of %d parts came back", len(got), len(want))
	}

	into = loaded("not trusted")
	t.Setenv("FAKE_REGISTRY_SIGNER", "other")
	if err := k.Restore(t.Context(), image); err == nil || !strings.Contains(err.Error(), "cannot be trusted") {
		t.Errorf("an image by another signer came back: %v", err)
	}
	t.Setenv("FAKE_REGISTRY_SIGNER", "right")

	into = loaded("damaged")
	if _, err := k.Copies.Run(t.Context(), nil, `echo >>"$folder"/blobs/sha256/`+want[0].Name()); err != nil {
		t.Fatal(err)
	}
	if err := k.Restore(t.Context(), image); err == nil || !strings.Contains(err.Error(), "is damaged") {
		t.Errorf("a damaged copy of %s came back: %v", digest, err)
	}
	if _, err := os.Stat(into); err == nil {
		t.Error("the registry got a part of a damaged image")
	}
	if left, err := os.ReadDir(k.Work); err != nil || len(left) != 0 {
		t.Errorf("something is left in the work folder: %v, %v", left, err)
	}
}
