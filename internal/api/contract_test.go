package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"sigs.k8s.io/yaml"

	"sanad.internal/contracts"
)

// document is openapi.yaml, as far as the tests need it.
type document struct {
	Paths      map[string]map[string]json.RawMessage
	Components struct{ Responses map[string]response }
	compiler   *jsonschema.Compiler
}

type operation struct {
	OperationID string `json:"operationId"`
	Tags        []string
	Security    *[]any
	Responses   map[string]response
}

type response struct {
	Ref     string `json:"$ref"`
	Headers map[string]struct{ Required bool }
	Content map[string]any
}

func readContract(t testing.TB) *document {
	t.Helper()
	text, err := yaml.YAMLToJSON(contracts.OpenAPI)
	if err != nil {
		t.Fatal(err)
	}
	d := &document{compiler: jsonschema.NewCompiler()}
	if err := json.Unmarshal(text, d); err != nil {
		t.Fatal(err)
	}
	tree, err := jsonschema.UnmarshalJSON(bytes.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	d.compiler.AssertFormat()
	if err := d.compiler.AddResource("contract.json", tree); err != nil {
		t.Fatal(err)
	}
	return d
}

// operations returns every operation of the contract, by "METHOD /path".
func (d *document) operations(t testing.TB) map[string]operation {
	t.Helper()
	out := map[string]operation{}
	for path, methods := range d.Paths {
		for method, text := range methods {
			if method == "parameters" {
				continue
			}
			var o operation
			if err := json.Unmarshal(text, &o); err != nil {
				t.Fatal(err)
			}
			out[strings.ToUpper(method)+" "+path] = o
		}
	}
	return out
}

// check compares an answer with the contract.
func (d *document) check(route string, o operation, status int, header http.Header, body []byte) error {
	listed := fmt.Sprint(status)
	found, ok := o.Responses[listed]
	if !ok {
		listed = "default"
		if found, ok = o.Responses[listed]; !ok {
			return fmt.Errorf("the contract has no answer %d", status)
		}
	}
	method, path, _ := strings.Cut(route, " ")
	pointer := "/paths/" + strings.ReplaceAll(path, "/", "~1") + "/" + strings.ToLower(method) + "/responses/" + listed
	if found.Ref != "" {
		pointer = strings.TrimPrefix(found.Ref, "#")
		found = d.Components.Responses[pointer[strings.LastIndex(pointer, "/")+1:]]
	}
	for name, h := range found.Headers {
		if h.Required && header.Get(name) == "" {
			return fmt.Errorf("the header %s is missing", name)
		}
	}
	if len(found.Content) == 0 {
		return nil
	}
	kind := header.Get("Content-Type")
	if _, ok := found.Content[kind]; !ok {
		return fmt.Errorf("the content type is %q", kind)
	}
	schema, err := d.compiler.Compile("contract.json#" + (&url.URL{Fragment: pointer + "/content/" + strings.ReplaceAll(kind, "/", "~1") + "/schema"}).EscapedFragment())
	if err != nil {
		return err
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(body))
	if err != nil {
		return err
	}
	return schema.Validate(value)
}

// checked is a client's way to the API that compares every answer with the contract.
type checked struct {
	t      testing.TB
	doc    *document
	routes *http.ServeMux
	all    map[string]operation
	next   http.RoundTripper
	seen   func(route string, status int, body []byte)
}

func (c *checked) RoundTrip(r *http.Request) (*http.Response, error) {
	answer, err := c.next.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(answer.Body)
	answer.Body.Close()
	if err != nil {
		return nil, err
	}
	answer.Body = io.NopCloser(bytes.NewReader(body))
	_, route := c.routes.Handler(r)
	if route != "" {
		if err := c.doc.check(route, c.all[route], answer.StatusCode, answer.Header, body); err != nil {
			c.t.Errorf("%s answered %d, which is not in the contract: %v\n%s", route, answer.StatusCode, err, body)
		}
	}
	if c.seen != nil {
		c.seen(route, answer.StatusCode, body)
	}
	return answer, nil
}

func (d *document) client(t testing.TB) *checked {
	c := &checked{t: t, doc: d, routes: http.NewServeMux(), all: d.operations(t), next: http.DefaultTransport}
	for route := range c.all {
		c.routes.Handle(route, http.NotFoundHandler())
	}
	return c
}
