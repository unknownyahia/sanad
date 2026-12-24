// Package identitytest is an OpenID Connect issuer for tests.
package identitytest

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"sanad.internal/internal/identity"
)

// Audience is the name of the API in the tokens.
const Audience = "sanad-api"

// Token is a valid access token of a person.
func (i *Issuer) Token(t testing.TB, subject, name string) string {
	return Sign(t, jose.RS256, i.Key, map[string]any{"typ": "at+jwt"}, i.Claims(map[string]any{"sub": subject, "name": name}))
}

// Issuer is an identity provider that can also make wrong tokens.
type Issuer struct {
	*httptest.Server
	Key    *rsa.PrivateKey
	Served jose.JSONWebKeySet
	Down   bool
}

func New(t testing.TB) *Issuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	i := &Issuer{Key: key, Served: jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: key.Public(), KeyID: "k1", Algorithm: "RS256", Use: "sig"}}}}
	i.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if i.Down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(i.Served)
	}))
	t.Cleanup(i.Close)
	return i
}

// Checker trusts this issuer.
func (i *Issuer) Checker() *identity.Checker {
	return identity.New(i.URL, i.URL+"/keys", Audience)
}

// Claims are those of a valid token, with changes. A nil value removes a claim.
func (i *Issuer) Claims(changes map[string]any) map[string]any {
	now := time.Now()
	out := map[string]any{"iss": i.URL, "sub": "person-1", "aud": Audience, "exp": now.Add(time.Minute).Unix(), "iat": now.Unix(),
		"jti": "t1", "client_id": "sanad-cli", "name": "Dana"}
	maps.Copy(out, changes)
	maps.DeleteFunc(out, func(_ string, value any) bool { return value == nil })
	return out
}

// Sign makes a token with any header and claims.
func Sign(t testing.TB, algorithm jose.SignatureAlgorithm, key any, header, claims map[string]any) string {
	t.Helper()
	options := (&jose.SignerOptions{}).WithHeader("kid", "k1")
	for name, value := range header {
		options = options.WithHeader(jose.HeaderKey(name), value)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: algorithm, Key: key}, options)
	if err != nil {
		t.Fatal(err)
	}
	text, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := signer.Sign(text)
	if err != nil {
		t.Fatal(err)
	}
	out, err := signed.CompactSerialize()
	if err != nil {
		t.Fatal(err)
	}
	return out
}
