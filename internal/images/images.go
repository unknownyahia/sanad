// Package images finds out whether an image can be trusted, and keeps a copy of it on the
// recovery store. cosign does what concerns signatures and registries.
//
// The copies have the standard layout of images on disk. They share their parts, and each
// image has an index of its own beside them:
//
//	blobs/sha256/DIGEST   a part of an image, a signature or a provenance
//	DIGEST.json           the index of the image with this digest
//
// The index comes last, so its existence means that the copy is complete. In a folder with
// this index, the blobs and the file oci-layout, `cosign load` brings the image back into a
// registry, together with its signature and its provenance. The index names only the image. The
// manifests of the other two name it as their subject.
package images

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"sanad.internal/internal/remote"
)

// Keeper checks images and copies them.
type Keeper struct {
	Key     string        // file with the public key of the release signer
	Builder string        // the ID of the only build service whose images may run
	Copies  remote.Folder // where the copies are
	Work    string        // folder for an image on its way
}

// The API and admission check the form as well. Here the digest becomes the name of a file,
// and the whole name becomes an argument of cosign.
var pinned = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/-]*@sha256:([0-9a-f]{64})$`)

// Digest returns the 64 digits at the end of an image's name.
func Digest(image string) (string, error) {
	if found := pinned.FindStringSubmatch(image); found != nil {
		return found[1], nil
	}
	return "", fmt.Errorf("%q is no image with a digest", image)
}

// Check looks at the signature and the provenance of an image in the registry. It returns
// what is wrong with them, or "". An error says that there is no answer yet, for example
// because the registry is away.
func (k Keeper) Check(ctx context.Context, image string) (wrong string, err error) {
	if _, err := Digest(image); err != nil {
		return "", err
	}
	wrong, err = k.check(ctx, image)
	if wrong != "" {
		// A no ends the request, so it has to be certain. If the registry goes away while
		// cosign reads the signatures, it may only find fewer of them. Then the second
		// attempt gets no answer at all.
		wrong, err = k.check(ctx, image)
	}
	return wrong, err
}

const provenance = "https://slsa.dev/provenance/v1"

// The answers of cosign 3.1.7 that mean no. It ends with 10 if there is no signature at all.
// If there are some, but none that it asks for, it ends with 1, as for every other problem. It
// then names one reason for each of them. Only if each is by another key, that is a no.
const noSignature = 10

var nothingRight = regexp.MustCompile(`(?:no matching (?:attestations|signatures):(?: failed to verify signature: could not verify envelope: accepted signatures do not match threshold, Found: 0, Expected 1)+|none of the attestations matched the predicate type: \S+, found: .*)$`)

// check is Check for an image in the registry, or in a folder after "--local-image".
func (k Keeper) check(ctx context.Context, image ...string) (wrong string, err error) {
	ask := func(what string, options ...string) (answer []byte, no bool, err error) {
		limited, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		words := slices.Concat([]string{what, "--key", k.Key, "--rekor-threshold=0"}, options, image)
		answer, err = cosign(limited, words...)
		var ended *exec.ExitError
		if errors.As(err, &ended) && (ended.ExitCode() == noSignature || nothingRight.MatchString(err.Error())) {
			return nil, true, nil
		}
		return answer, false, err
	}
	if _, no, err := ask("verify"); err != nil {
		return "", err
	} else if no {
		return "it has no signature by the release signer", nil
	}
	answer, no, err := ask("verify-attestation", "--type", provenance)
	if err != nil {
		return "", err
	} else if no {
		return "it has no provenance by the release signer", nil
	}
	var others []string
	for lines := json.NewDecoder(strings.NewReader(string(answer))); ; {
		var envelope struct{ Payload []byte }
		if err := lines.Decode(&envelope); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return "", fmt.Errorf("reading the provenance: %w", err)
		}
		var statement struct {
			PredicateType string
			Predicate     struct {
				RunDetails struct {
					Builder struct{ ID string }
				}
			}
		}
		if err := json.Unmarshal(envelope.Payload, &statement); err != nil {
			return "", fmt.Errorf("reading the provenance: %w", err)
		}
		if builder := statement.Predicate.RunDetails.Builder.ID; statement.PredicateType == provenance && builder == k.Builder {
			return "", nil
		} else {
			others = append(others, builder)
		}
	}
	return fmt.Sprintf("its provenance names another builder: %.200q", others), nil
}

// cosign returns what the command prints. An error ends with its reasons, all in one line.
func cosign(ctx context.Context, words ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "cosign", words...)
	var problems strings.Builder
	cmd.Stderr = &problems
	out, err := cmd.Output()
	if err != nil {
		// It prints its reasons twice, first after "Error:".
		text := problems.String()
		if _, after, found := strings.Cut(text, "Error: "); found {
			text, _, _ = strings.Cut(after, "error during command execution")
		}
		return nil, fmt.Errorf("cosign %s: %w: %s", words[0], err, strings.Join(strings.Fields(text), " "))
	}
	return out, nil
}

// Copied returns the digests of all images that have a complete copy.
func (k Keeper) Copied(ctx context.Context) (map[string]bool, error) {
	out, err := k.Copies.Ask(ctx, nil, "image-list")
	if err != nil {
		return nil, err
	}
	found := map[string]bool{}
	for _, file := range strings.Fields(out) {
		found[strings.TrimSuffix(filepath.Base(file), ".json")] = true
	}
	return found, nil
}

// Copy brings an image to the recovery store, with everything that is attached to it. It can
// be repeated, and then sends only what is missing. A copy that is there is enough. With
// again, the image is read once more all the same, and an error can mean that the registry
// has lost a part of it.
//
// The copy is checked like the original. The recovery store compares every part with its
// digest before it counts, and never replaces a copy that it has.
func (k Keeper) Copy(ctx context.Context, image string, again bool) error {
	digest, err := Digest(image)
	if err != nil {
		return err
	}
	there, err := k.Copies.Ask(ctx, strings.NewReader(digest+".json\n"), "image-files")
	if err != nil || there != "" && !again {
		return err
	}
	work, err := k.save(ctx, image, digest)
	defer os.RemoveAll(work)
	if err != nil {
		return err
	}
	if err := k.leaveOut(ctx, work, digest); err != nil {
		return err
	}
	read, write := io.Pipe()
	go func() { write.CloseWithError(pack(write, work)) }()
	defer read.Close() // ends the function above if the store does not take everything
	_, err = k.Copies.Ask(ctx, read, "image-add", digest)
	return err
}

// save brings an image from the registry into a new folder, with everything that is attached to
// it, and checks all of it. The folder has to be removed also after an error.
func (k Keeper) save(ctx context.Context, image, digest string) (folder string, err error) {
	if err := os.MkdirAll(k.Work, 0o700); err != nil {
		return "", err
	}
	if folder, err = os.MkdirTemp(k.Work, digest[:12]+"-"); err != nil {
		return "", err
	}
	if _, err := cosign(ctx, "save", "--dir", folder, image); err != nil {
		return folder, err
	}
	if wrong, err := k.check(ctx, "--local-image", folder); err != nil {
		return folder, fmt.Errorf("checking the copy: %w", err)
	} else if wrong != "" {
		return folder, fmt.Errorf("the copy is not like the original: %s", wrong)
	}
	return folder, complete(folder, digest)
}

// What the registry answers when it does not have something.
var gone = regexp.MustCompile(`\b(?:NAME|MANIFEST|BLOB)_UNKNOWN\b`)

// Whole is Check for the whole image. Check reads only the signatures, and the registry can still
// have them when a part of the image itself is lost. This reads every part, so it takes longer.
func (k Keeper) Whole(ctx context.Context, image string) (wrong string, err error) {
	if wrong, err = k.Check(ctx, image); err != nil || wrong != "" {
		return wrong, err
	}
	digest, err := Digest(image)
	if err != nil {
		return "", err
	}
	folder, err := k.save(ctx, image, digest)
	os.RemoveAll(folder)
	if err != nil && gone.MatchString(err.Error()) {
		return "the registry has lost a part of it", nil
	}
	return "", err
}

// Restore brings an image from its copy back into the registry, with its signature and its
// provenance, and then checks them there. The tag that it gets only helps people.
//
// The key of the merge service can add copies and cannot read one, so this needs a login with a
// shell on the store.
func (k Keeper) Restore(ctx context.Context, image string) error {
	digest, err := Digest(image)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(k.Work, 0o700); err != nil {
		return err
	}
	work, err := os.MkdirTemp(k.Work, digest[:12]+"-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	parts := filepath.Join(work, "blobs", "sha256")
	if err := os.MkdirAll(parts, 0o700); err != nil {
		return err
	}
	index, err := k.Copies.Run(ctx, nil, `cat "$folder"/`+digest+`.json`)
	if err != nil {
		return fmt.Errorf("the store has no copy of it: %w", err)
	}
	for name, text := range map[string]string{"index.json": index, "oci-layout": `{"imageLayoutVersion": "1.0.0"}`} {
		if err := os.WriteFile(filepath.Join(work, name), []byte(text), 0o600); err != nil {
			return err
		}
	}
	others, err := attached(ctx, k, digest, parts)
	if err != nil {
		return err
	}
	// The index names manifests, and these name everything else.
	for manifests := append(others, filepath.Join(work, "index.json")); len(manifests) > 0; {
		var wanted, next []string
		for _, file := range manifests {
			m, err := readManifest(file)
			if err != nil {
				return err
			}
			for _, part := range m.parts() {
				if _, err := os.Stat(filepath.Join(parts, part)); err != nil && !slices.Contains(wanted, part) {
					wanted = append(wanted, part)
				}
			}
			for _, inner := range m.Manifests {
				next = append(next, filepath.Join(parts, bare(inner.Digest)))
			}
		}
		if err := k.fetch(ctx, wanted, parts); err != nil {
			return err
		}
		manifests = next
	}
	name, _, _ := strings.Cut(image, "@")
	if _, err := cosign(ctx, "load", "--dir", work, name+":restored-"+digest[:12]); err != nil {
		return err
	}
	if wrong, err := k.Whole(ctx, image); err != nil {
		return err
	} else if wrong != "" {
		return fmt.Errorf("the restored image cannot be trusted: %s", wrong)
	}
	return nil
}

// fetch reads parts of images from the store, and refuses one that is not what its name says.
func (k Keeper) fetch(ctx context.Context, names []string, folder string) error {
	if len(names) == 0 {
		return nil
	}
	reader, writer := io.Pipe()
	defer reader.Close()
	go func() { // a Mac would otherwise add files of its own to the archive
		writer.CloseWithError(k.Copies.Read(ctx, strings.NewReader(strings.Join(names, "\n")+"\n"), writer,
			`cd "$folder"/blobs/sha256 && COPYFILE_DISABLE=1 tar --format ustar -cf - -T -`))
	}()
	for archive := tar.NewReader(reader); ; {
		header, err := archive.Next()
		if err == io.EOF {
			break
		} else if err != nil {
			return err
		}
		if !slices.Contains(names, header.Name) {
			return fmt.Errorf("the store sent %q, which nobody has asked for", header.Name)
		}
		file, err := os.Create(filepath.Join(folder, header.Name))
		if err != nil {
			return err
		}
		sum := sha256.New()
		_, err = io.Copy(io.MultiWriter(file, sum), archive)
		if err = errors.Join(err, file.Close()); err != nil {
			return err
		}
		if found := hex.EncodeToString(sum.Sum(nil)); found != header.Name {
			return fmt.Errorf("the part %s on the store is damaged", header.Name)
		}
	}
	_, err := io.Copy(io.Discard, reader)
	return err
}

// pack writes the parts and the index of a saved image as a tar without folders. The store
// knows where they belong.
func pack(out io.Writer, work string) error {
	files, err := filepath.Glob(filepath.Join(work, "blobs", "sha256", "*"))
	if err != nil {
		return err
	}
	archive := tar.NewWriter(out)
	for _, name := range append(files, filepath.Join(work, "index.json")) {
		file, err := os.Open(name)
		if err != nil {
			return err
		}
		defer file.Close()
		about, err := file.Stat()
		if err != nil {
			return err
		}
		if err := archive.WriteHeader(&tar.Header{Name: about.Name(), Mode: 0o600, Size: about.Size()}); err != nil {
			return err
		}
		if _, err := io.Copy(archive, file); err != nil {
			return err
		}
	}
	return archive.Close()
}

// leaveOut removes those parts from the folder that the store has already. The image's own
// manifest stays, so there is always something to send.
func (k Keeper) leaveOut(ctx context.Context, work, digest string) error {
	parts, err := os.ReadDir(filepath.Join(work, "blobs", "sha256"))
	if err != nil {
		return err
	}
	var names strings.Builder
	for _, part := range parts {
		if part.Name() != digest {
			names.WriteString(part.Name() + "\n")
		}
	}
	there, err := k.Copies.Ask(ctx, strings.NewReader(names.String()), "image-files")
	if err != nil {
		return err
	}
	for _, name := range strings.Fields(there) {
		if err := os.Remove(filepath.Join(work, "blobs", "sha256", filepath.Base(name))); err != nil {
			return err
		}
	}
	return nil
}

// contents is what a manifest says about its parts. That of an image names a configuration and layers,
// and an index names further manifests.
type contents struct {
	Config    *part
	Layers    []part
	Manifests []part
}

type part struct{ Digest string }

// bare returns the digits of a digest, as the name of a file.
func bare(digest string) string { return filepath.Base(strings.TrimPrefix(digest, "sha256:")) }

func readManifest(file string) (m contents, err error) {
	text, err := os.ReadFile(file)
	if err != nil {
		return m, fmt.Errorf("the copy is not complete: %w", err)
	}
	if err := json.Unmarshal(text, &m); err != nil {
		return m, fmt.Errorf("reading the manifest %s: %w", filepath.Base(file), err)
	}
	return m, nil
}

// parts returns the files that a manifest names.
func (m contents) parts() (names []string) {
	all := slices.Concat(m.Layers, m.Manifests)
	if m.Config != nil {
		all = append(all, *m.Config)
	}
	for _, p := range all {
		names = append(names, bare(p.Digest))
	}
	return names
}

// complete makes sure that a saved image has every part that its manifests name. An image
// for several platforms has a manifest for each.
func complete(folder, digest string) error {
	m, err := readManifest(filepath.Join(folder, "blobs", "sha256", bare(digest)))
	if err != nil {
		return err
	}
	for _, name := range m.parts() {
		if _, err := os.Stat(filepath.Join(folder, "blobs", "sha256", name)); err != nil {
			return fmt.Errorf("the copy is not complete: %w", err)
		}
	}
	for _, next := range m.Manifests {
		if err := complete(folder, next.Digest); err != nil {
			return err
		}
	}
	return nil
}

// attached brings the manifests of an image's signatures and provenances from the store into a folder.
// Each of them names the image as its subject, and cosign does not mention them in the index.
func attached(ctx context.Context, k Keeper, digest, folder string) (manifests []string, err error) {
	// A manifest is small. grep ends with an error if it finds nothing, and then the check of the
	// restored image says what is missing.
	out, err := k.Copies.Run(ctx, nil, `cd "$folder"/blobs/sha256 && { find . -type f -size -64k -exec grep -lF sha256:`+digest+` {} + || true; }`)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, name := range strings.Fields(out) {
		names = append(names, filepath.Base(name))
	}
	if err := k.fetch(ctx, names, folder); err != nil {
		return nil, err
	}
	for _, name := range names {
		file := filepath.Join(folder, name)
		text, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		// Others can mention the image as well, for example an index for several platforms.
		var about struct{ Subject part }
		if json.Unmarshal(text, &about) == nil && about.Subject.Digest == "sha256:"+digest {
			manifests = append(manifests, file)
		} else if err := os.Remove(file); err != nil {
			return nil, err
		}
	}
	return manifests, nil
}
