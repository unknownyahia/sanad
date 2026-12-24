// Package cluster is the small part of the Kubernetes API that the platform's processes
// outside the cluster need. Each process comes with the token of its own account.
package cluster

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// Client talks to one API server with the rights of one account.
type Client struct {
	Address   string
	TokenFile string
	HTTP      *http.Client
}

// Open prepares a client. The CA file can be empty if the address is not encrypted, as in tests.
func Open(address, caFile, tokenFile string) (*Client, error) {
	c := &Client{strings.TrimSuffix(address, "/"), tokenFile, &http.Client{Timeout: 10 * time.Second}}
	if _, err := os.ReadFile(tokenFile); err != nil {
		return nil, err
	}
	if caFile == "" {
		return c, nil
	}
	ca, err := os.ReadFile(caFile)
	if err != nil {
		return nil, err
	}
	trusted := x509.NewCertPool()
	if !trusted.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("%s holds no certificate", caFile)
	}
	c.HTTP.Transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: trusted}, MaxIdleConnsPerHost: 10, IdleConnTimeout: time.Minute}
	return c, nil
}

// StatusError is an answer of the API server that is not a success.
type StatusError struct {
	Status  int
	Reason  string // for programs, such as NotFound
	Message string // for people
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("the API server answered %d %s: %s", e.Status, e.Reason, e.Message)
}

// IsNotFound reports whether the API server knows no such object.
func IsNotFound(err error) bool { return hasStatus(err, http.StatusNotFound) }

// IsConflict reports whether an object has changed since it was read.
func IsConflict(err error) bool { return hasStatus(err, http.StatusConflict) }

func hasStatus(err error, status int) bool {
	var answer *StatusError
	return errors.As(err, &answer) && answer.Status == status
}

// Get reads an object or a list.
func (c *Client) Get(ctx context.Context, path string, into any) error {
	return c.Call(ctx, http.MethodGet, path, nil, nil, into)
}

// Call sends one request. header can be nil, and so can body and into.
func (c *Client) Call(ctx context.Context, method, path string, header map[string]string, body, into any) error {
	var send io.Reader
	if body != nil {
		text, err := json.Marshal(body)
		if err != nil {
			return err
		}
		send = bytes.NewReader(text)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Address+path, send)
	if err != nil {
		return err
	}
	// Read for every call, because the token is replaced long before the process ends.
	token, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	for name, value := range header {
		req.Header.Set(name, value)
	}
	answer, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer answer.Body.Close()
	text, err := io.ReadAll(io.LimitReader(answer.Body, 64<<20))
	if err != nil {
		return err
	}
	if answer.StatusCode >= 300 {
		var said struct{ Reason, Message string }
		if json.Unmarshal(text, &said) != nil {
			said.Message = fmt.Sprintf("%.300s", text)
		}
		return &StatusError{answer.StatusCode, said.Reason, said.Message}
	}
	if into == nil {
		return nil
	}
	return json.Unmarshal(text, into)
}

// List is a ConfigMap that the admission rules read.
type List struct{ Namespace, Name string }

func (l List) path() string { return "/api/v1/namespaces/" + l.Namespace + "/configmaps/" + l.Name }

type entries struct {
	Metadata struct {
		ResourceVersion string `json:"resourceVersion,omitempty"`
	} `json:"metadata"`
	Data map[string]string `json:"data"`
}

// Entries returns a list, and its version.
func (c *Client) Entries(ctx context.Context, l List) (data map[string]string, version string, err error) {
	var found entries
	err = c.Get(ctx, l.path(), &found)
	return found.Data, found.Metadata.ResourceVersion, err
}

// SetEntries changes some entries, but only while the list still has the given version.
// IsConflict tells if it has another one.
func (c *Client) SetEntries(ctx context.Context, l List, version string, data map[string]string) error {
	change := entries{Data: data}
	change.Metadata.ResourceVersion = version
	return c.Call(ctx, http.MethodPatch, l.path(), map[string]string{"Content-Type": "application/merge-patch+json"}, change, nil)
}

// SetQuota changes limits of the ResourceQuota tenant-quota, and leaves its other limits alone.
func (c *Client) SetQuota(ctx context.Context, namespace string, hard map[string]string) error {
	change := map[string]any{"spec": map[string]any{"hard": hard}}
	return c.Call(ctx, http.MethodPatch, "/api/v1/namespaces/"+namespace+"/resourcequotas/tenant-quota", map[string]string{"Content-Type": "application/merge-patch+json"}, change, nil)
}
