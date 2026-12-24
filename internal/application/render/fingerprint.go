package render

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"sanad.internal/api/v1alpha1"
)

// Fingerprint identifies what a release asks for, whatever its generated IDs are: the
// SHA-256 of the canonical JSON (RFC 8785) of the spec without them. The prefix v1 names
// this rule. Change the prefix if the rule ever changes.
func Fingerprint(spec v1alpha1.ApplicationSpec) string {
	tree := object{}
	mustJSON(spec, &tree)
	delete(tree["release"].(object), "id")
	delete(tree["lifecycle"].(object), "id")
	return digest(tree)
}

// ChildrenFingerprint is the same rule over the rendered resources, without the owner. The
// owner's UID is only known in the cluster.
func ChildrenFingerprint(children []*unstructured.Unstructured) string {
	trees := make([]any, len(children))
	for i, child := range children {
		tree := child.DeepCopy().Object
		delete(tree["metadata"].(object), "ownerReferences")
		trees[i] = tree
	}
	return digest(trees)
}

func digest(value any) string {
	var text jsontext.Value
	mustJSON(value, &text)
	if err := text.Canonicalize(); err != nil {
		panic(err) // the text comes from the line before
	}
	sum := sha256.Sum256(text)
	return "v1:" + hex.EncodeToString(sum[:])
}

// mustJSON writes a value as JSON and reads it back as something else. The API server only
// stores valid UTF-8, and nothing else in these types can fail.
func mustJSON(value, into any) {
	text, err := json.Marshal(value)
	if err == nil {
		err = json.Unmarshal(text, into)
	}
	if err != nil {
		panic(err)
	}
}
