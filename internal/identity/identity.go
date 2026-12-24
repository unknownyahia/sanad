// Package identity says who is calling the API. The answer comes from an access token of one
// OpenID Connect issuer, checked as RFC 9068 asks for.
//
// It says nothing about what the caller may do. The journal holds the roles, and they are
// read anew for every request. So a role that is taken away counts at once, and an account
// that the issuer has closed can call the API until its last token ends. That is why access
// tokens live for only five minutes.
package identity

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

// ErrRefused means that the token is no valid access token for this API. Any other error
// means that nobody could find out, for example because the issuer is away.
var ErrRefused = errors.New("the token is refused")

// Caller is a person or a program that has signed in.
type Caller struct {
	Issuer, Subject string // together they say who it is
	Name            string // for people to read, never for a decision
}

// Checker checks the tokens of one issuer for one audience.
type Checker struct {
	verifier *oidc.IDTokenVerifier
}

// The algorithms with a private key that the issuer may use. A token signed with a shared
// secret, or not at all, is refused before anything else is looked at.
var algorithms = []string{oidc.RS256, oidc.PS256, oidc.ES256}

// No token of the lab is longer than 2 KB. Reading much more would only cost time.
const longest = 16 << 10

// New returns a checker that gets the issuer's keys from keysURL when it needs them. This
// address can differ from the issuer's own one, because the API may reach it another way
// than a browser does.
func New(issuer, keysURL, audience string) *Checker {
	remote := oidc.NewRemoteKeySet(context.Background(), keysURL)
	// The library was written for ID tokens, but it checks what an access token needs as
	// well: signature, issuer, audience and end. Only the type is missing.
	return &Checker{oidc.NewVerifier(issuer, keys{remote}, &oidc.Config{ClientID: audience, SupportedSigningAlgs: algorithms})}
}

// Check returns who the token was issued for.
func (c *Checker) Check(ctx context.Context, token string) (Caller, error) {
	if len(token) > longest {
		return Caller{}, fmt.Errorf("%w: it is too long", ErrRefused)
	}
	// An ID token of the same issuer is signed with the same key. It is meant for the
	// client, and says nothing about access to this API.
	if kind := typeOf(token); kind != "at+jwt" {
		return Caller{}, fmt.Errorf("%w: its type is %.40q and not at+jwt", ErrRefused, kind)
	}
	var away outage
	ctx, stop := context.WithTimeout(context.WithValue(ctx, outageKey{}, &away), 5*time.Second)
	defer stop()
	found, err := c.verifier.Verify(ctx, token)
	if away.err != nil {
		return Caller{}, fmt.Errorf("the issuer's keys cannot be read: %w", away.err)
	}
	if err != nil {
		return Caller{}, fmt.Errorf("%w: %v", ErrRefused, err)
	}
	if found.Subject == "" {
		return Caller{}, fmt.Errorf("%w: it names nobody", ErrRefused)
	}
	var names struct {
		Name     string `json:"name"`
		Username string `json:"preferred_username"`
	}
	if err := found.Claims(&names); err != nil {
		return Caller{}, fmt.Errorf("%w: %v", ErrRefused, err)
	}
	if names.Name == "" {
		names.Name = names.Username
	}
	return Caller{found.Issuer, found.Subject, names.Name}, nil
}

// typeOf reads the type from the token's header. The type of a JWT is a media type, so
// capitals do not matter and the prefix can be left out.
func typeOf(token string) string {
	first, _, _ := strings.Cut(token, ".")
	text, err := base64.RawURLEncoding.DecodeString(first)
	if err != nil {
		return ""
	}
	var header struct {
		Type string `json:"typ"`
	}
	_ = json.Unmarshal(text, &header) // without a type it is refused
	return strings.TrimPrefix(strings.ToLower(header.Type), "application/")
}

// keys notes when the issuer's keys could not be read. The library reports that in the same
// way as a wrong signature.
type keys struct{ remote oidc.KeySet }

type (
	outage    struct{ err error }
	outageKey struct{}
)

func (k keys) VerifySignature(ctx context.Context, token string) ([]byte, error) {
	content, err := k.remote.VerifySignature(ctx, token)
	if err != nil && strings.HasPrefix(err.Error(), "fetching keys") {
		if away, ok := ctx.Value(outageKey{}).(*outage); ok {
			away.err = err
		}
	}
	return content, err
}
