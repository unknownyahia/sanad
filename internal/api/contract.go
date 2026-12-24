package api

import (
	"bytes"
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	"sigs.k8s.io/yaml"

	"sanad.internal/contracts"
)

// contract is openapi.yaml. Every body is compared with it, so the text that clients read
// is also what the API enforces.
type contract struct {
	compiler *jsonschema.Compiler
	bodies   map[string]*jsonschema.Schema // by operationId
	normal   *jsonschema.Schema            // of a spec in its normal form
	values   map[string]*jsonschema.Schema // of the values that come in a path, query or header
}

func readContract() (*contract, error) {
	text, err := yaml.YAMLToJSON(contracts.OpenAPI)
	if err != nil {
		return nil, err
	}
	tree, err := jsonschema.UnmarshalJSON(bytes.NewReader(text))
	if err != nil {
		return nil, err
	}
	c := &contract{jsonschema.NewCompiler(), map[string]*jsonschema.Schema{}, nil, map[string]*jsonschema.Schema{}}
	c.compiler.AssertFormat()
	if err := c.compiler.AddResource("contract.json", tree); err != nil {
		return nil, err
	}
	var doc struct {
		Paths map[string]map[string]jsontext.Value `json:"paths"`
	}
	if err := json.Unmarshal(text, &doc); err != nil {
		return nil, err
	}
	for path, entries := range doc.Paths {
		for method, entry := range entries {
			var o struct {
				OperationID string         `json:"operationId"`
				RequestBody jsontext.Value `json:"requestBody"`
			}
			if entry.Kind() != '{' {
				continue // the parameters that all methods of this path share
			}
			if err := json.Unmarshal(entry, &o); err != nil {
				return nil, err
			}
			if o.RequestBody == nil {
				continue
			}
			if c.bodies[o.OperationID], err = c.schema("paths", path, method, "requestBody", "content", "application/json", "schema"); err != nil {
				return nil, err
			}
		}
	}
	if c.normal, err = c.schema("components", "schemas", "ApplicationSpec"); err != nil {
		return nil, err
	}
	for name, place := range map[string][]string{"name": {"schemas", "Name"}, "epoch": {"schemas", "RecoveryEpoch"},
		"key": {"parameters", "IdempotencyKey", "schema"}, "id": {"parameters", "OperationId", "schema"}} {
		if c.values[name], err = c.schema(append([]string{"components"}, place...)...); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// schema finds a part of the contract by its place.
func (c *contract) schema(place ...string) (*jsonschema.Schema, error) {
	pointer := ""
	for _, name := range place {
		pointer += "/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(name)
	}
	return c.compiler.Compile("contract.json#" + (&url.URL{Fragment: pointer}).EscapedFragment())
}

// valid reports whether a single value has the form of the contract.
func (c *contract) valid(kind, value string) bool { return c.values[kind].Validate(value) == nil }

// The contract allows 64 KiB for one request.
const largestBody = 64 << 10

// body reads a request into the given type, after comparing it with the contract.
func (c *contract) body(call *call, operation string, into any) error {
	if kind, _, err := mime.ParseMediaType(call.Header.Get("Content-Type")); err != nil || kind != "application/json" {
		return problem(unsupportedMediaType, "Send the request as application/json.")
	}
	text, err := io.ReadAll(http.MaxBytesReader(call.w, call.Body, largestBody))
	if _, large := err.(*http.MaxBytesError); large {
		return problem(requestTooLarge, "A request can have at most 64 KiB.")
	} else if err != nil {
		return problem(invalidRequest, "The request ended early.")
	}
	var tree any
	if err := json.Unmarshal(text, &tree); err != nil { // refuses a name that comes twice
		return problem(invalidRequest, "The body is not valid JSON.")
	}
	if found := violations(c.bodies[operation].Validate(tree)); len(found) > 0 {
		// Everything below the spec is about the app. The rest is about the request itself.
		if slices.ContainsFunc(found, func(v violation) bool { return !strings.HasPrefix(v.Field, "spec.") }) {
			return problem(invalidRequest, "The request does not match the contract.", found...)
		}
		return problem(invalidSpec, "The spec does not match the contract.", found...)
	}
	if err := json.Unmarshal(text, into); err != nil {
		// The schema takes 8080.0 and 8.08e3 for whole numbers, and Go's types do not.
		return problem(invalidSpec, "Write whole numbers without a point or an exponent.")
	}
	return nil
}

// forms says in words what the contract's patterns ask for, because few people can read a pattern.
var forms = map[string]string{
	`^[a-z]([-a-z0-9]{0,38}[a-z0-9])?$`:                            "1 to 40 small letters, digits or hyphens, with a letter first and no hyphen at the end",
	`^[a-z0-9.-]+(:[0-9]+)?/[a-z0-9._/-]+@sha256:[a-f0-9]{64}$`:    "a registry, a name and a digest, such as registry/name@sha256:... with 64 characters after the colon. A tag is not enough",
	`^([a-z0-9.-]+(:[0-9]+)?/[a-z0-9._/-]+@)?sha256:[a-f0-9]{64}$`: "a digest, such as sha256:... with 64 characters after the colon, with or without the image's name before it",
	`^[1-9][0-9]*m$`:                                  "whole millicores, such as 250m",
	`^[1-9][0-9]*Mi$`:                                 "whole mebibytes, such as 128Mi",
	`^/[A-Za-z0-9._~/-]*$`:                            "a path that begins with a slash, with letters, digits and the characters . _ ~ / - in it",
	`^[A-Z][A-Z0-9_]*$`:                               "capital letters, digits and underscores, with a letter first",
	`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`:                 "small letters, digits and hyphens, with no hyphen at either end",
	`^[-._a-zA-Z0-9]+$`:                               "letters, digits, dots, hyphens and underscores",
	`^rel-[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`: "the ID of a release, as the app's history shows it",
}

// violations turns the validator's tree of errors into a flat list of fields.
func violations(err error) []violation {
	if err == nil {
		return nil
	}
	top, ok := err.(*jsonschema.ValidationError)
	if !ok {
		return []violation{{"", err.Error()}}
	}
	var out []violation
	var walk func(e *jsonschema.ValidationError)
	walk = func(e *jsonschema.ValidationError) {
		for _, cause := range e.Causes {
			walk(cause)
		}
		if len(e.Causes) > 0 {
			return
		}
		add := func(message string, more ...string) {
			out = append(out, violation{field(append(slices.Clone(e.InstanceLocation), more...)), message})
		}
		switch k := e.ErrorKind.(type) {
		case *kind.Required:
			for _, name := range k.Missing {
				add("it is missing", name)
			}
		case *kind.AdditionalProperties:
			for _, name := range k.Properties {
				add("there is no such field", fmt.Sprintf("%.80s", name))
			}
		case *kind.Type:
			add("it has to be " + map[string]string{"string": "a text", "integer": "a whole number", "object": "an object", "array": "a list",
				"boolean": "true or false"}[k.Want[0]])
		case *kind.Enum:
			var all []string
			for _, v := range k.Want {
				all = append(all, fmt.Sprint(v))
			}
			add("use one of these: " + strings.Join(all, ", "))
		case *kind.Pattern:
			add("it has to be " + cmp.Or(forms[k.Want], "in the form "+k.Want))
		case *kind.Format:
			add("it is no " + k.Want)
		case *kind.MinLength:
			add(fmt.Sprintf("it needs at least %d characters", k.Want))
		case *kind.MaxLength:
			add(fmt.Sprintf("it can have at most %d characters", k.Want))
		case *kind.Minimum:
			add("it has to be at least " + k.Want.RatString())
		case *kind.Maximum:
			add("it can be at most " + k.Want.RatString())
		case *kind.MaxItems:
			add(fmt.Sprintf("it can have at most %d entries", k.Want))
		case *kind.MaxProperties:
			add(fmt.Sprintf("it can have at most %d entries", k.Want))
		default:
			add("it does not match the contract")
		}
	}
	walk(top)
	slices.SortStableFunc(out, func(a, b violation) int { return strings.Compare(a.Field, b.Field) })
	return out
}

// field writes a place as people do: spec.config.secretRefs[0].env.
func field(place []string) string {
	var out strings.Builder
	for _, name := range place {
		if _, err := strconv.Atoi(name); err == nil {
			out.WriteString("[" + name + "]")
			continue
		}
		if out.Len() > 0 {
			out.WriteString(".")
		}
		out.WriteString(name)
	}
	return out.String()
}
