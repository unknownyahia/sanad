package identity_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"sanad.internal/internal/identity"
	"sanad.internal/internal/identity/identitytest"
)

var access = map[string]any{"typ": "at+jwt"}

func TestAValidTokenSaysWhoIsCalling(t *testing.T) {
	i := identitytest.New(t)
	for name, token := range map[string]string{
		"the usual one":           identitytest.Sign(t, jose.RS256, i.Key, access, i.Claims(nil)),
		"several audiences":       identitytest.Sign(t, jose.RS256, i.Key, access, i.Claims(map[string]any{"aud": []string{"account", identitytest.Audience}})),
		"the type in capitals":    identitytest.Sign(t, jose.RS256, i.Key, map[string]any{"typ": "AT+JWT"}, i.Claims(nil)),
		"the type with a prefix":  identitytest.Sign(t, jose.RS256, i.Key, map[string]any{"typ": "application/at+jwt"}, i.Claims(nil)),
		"another signature (PSS)": identitytest.Sign(t, jose.PS256, i.Key, access, i.Claims(nil)),
	} {
		caller, err := i.Checker().Check(t.Context(), token)
		if err != nil {
			t.Errorf("%s: %v", name, err)
		} else if caller.Issuer != i.URL || caller.Subject != "person-1" || caller.Name != "Dana" {
			t.Errorf("%s: got %+v", name, caller)
		}
	}
	unnamed, err := i.Checker().Check(t.Context(), identitytest.Sign(t, jose.RS256, i.Key, access, i.Claims(map[string]any{"name": nil, "preferred_username": "dana"})))
	if err != nil || unnamed.Name != "dana" {
		t.Errorf("got %+v, %v", unnamed, err)
	}
}

func TestEveryOtherTokenIsRefused(t *testing.T) {
	i, other := identitytest.New(t), identitytest.New(t)
	elliptic, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	public, err := x509.MarshalPKIXPublicKey(i.Key.Public())
	if err != nil {
		t.Fatal(err)
	}
	good := identitytest.Sign(t, jose.RS256, i.Key, access, i.Claims(nil))
	parts := strings.Split(good, ".")
	encode := func(value any) string {
		text, _ := json.Marshal(value)
		return base64.RawURLEncoding.EncodeToString(text)
	}
	long := time.Hour
	tokens := map[string]string{
		"expired":                        identitytest.Sign(t, jose.RS256, i.Key, access, i.Claims(map[string]any{"exp": time.Now().Add(-time.Second).Unix()})),
		"without an end":                 identitytest.Sign(t, jose.RS256, i.Key, access, i.Claims(map[string]any{"exp": nil})),
		"not valid yet":                  identitytest.Sign(t, jose.RS256, i.Key, access, i.Claims(map[string]any{"nbf": time.Now().Add(long).Unix(), "exp": time.Now().Add(2 * long).Unix()})),
		"for another audience":           identitytest.Sign(t, jose.RS256, i.Key, access, i.Claims(map[string]any{"aud": "account"})),
		"without an audience":            identitytest.Sign(t, jose.RS256, i.Key, access, i.Claims(map[string]any{"aud": nil})),
		"an ID token":                    identitytest.Sign(t, jose.RS256, i.Key, map[string]any{"typ": "JWT"}, i.Claims(nil)),
		"without a type":                 identitytest.Sign(t, jose.RS256, i.Key, nil, i.Claims(nil)),
		"a logout token":                 identitytest.Sign(t, jose.RS256, i.Key, map[string]any{"typ": "logout+jwt"}, i.Claims(nil)),
		"of another issuer":              identitytest.Sign(t, jose.RS256, i.Key, access, i.Claims(map[string]any{"iss": other.URL})),
		"signed by another issuer":       identitytest.Sign(t, jose.RS256, other.Key, access, i.Claims(nil)),
		"without a subject":              identitytest.Sign(t, jose.RS256, i.Key, access, i.Claims(map[string]any{"sub": nil})),
		"signed with the public key":     identitytest.Sign(t, jose.HS256, public, access, i.Claims(nil)),
		"signed with another algorithm":  identitytest.Sign(t, jose.ES256, elliptic, access, i.Claims(nil)),
		"not signed at all":              encode(map[string]any{"alg": "none", "typ": "at+jwt"}) + "." + parts[1] + ".",
		"with a changed content":         parts[0] + "." + encode(i.Claims(map[string]any{"sub": "person-2"})) + "." + parts[2],
		"with a changed header":          encode(map[string]any{"alg": "RS256", "kid": "k1", "typ": "at+jwt", "x": 1}) + "." + parts[1] + "." + parts[2],
		"cut off":                        parts[0] + "." + parts[1],
		"no token":                       "",
		"no token either":                "a.b.c",
		"longer than any header can be ": good + strings.Repeat("A", 20<<10),
	}
	for name, token := range tokens {
		caller, err := i.Checker().Check(t.Context(), token)
		if !errors.Is(err, identity.ErrRefused) {
			t.Errorf("%s: got %+v, %v", name, caller, err)
		}
		if err != nil && len(parts[2]) > 0 && strings.Contains(err.Error(), parts[2][:20]) {
			t.Errorf("%s: the error repeats the token", name)
		}
	}
}

// While the issuer is away nobody knows whether a token is good, so that is another answer
// than a refusal. Keys that were read before stay in use.
func TestAnIssuerThatIsAwayIsNoRefusal(t *testing.T) {
	i := identitytest.New(t)
	token := identitytest.Sign(t, jose.RS256, i.Key, access, i.Claims(nil))
	known := i.Checker()
	if _, err := known.Check(t.Context(), token); err != nil {
		t.Fatal(err)
	}
	i.Down = true
	if _, err := known.Check(t.Context(), token); err != nil {
		t.Errorf("with known keys: %v", err)
	}
	if _, err := i.Checker().Check(t.Context(), token); err == nil || errors.Is(err, identity.ErrRefused) {
		t.Errorf("without keys: %v", err)
	}
}

func TestTheIssuerCanChangeItsKey(t *testing.T) {
	i := identitytest.New(t)
	c := i.Checker()
	if _, err := c.Check(t.Context(), identitytest.Sign(t, jose.RS256, i.Key, access, i.Claims(nil))); err != nil {
		t.Fatal(err)
	}
	next, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	i.Served.Keys = []jose.JSONWebKey{{Key: next.Public(), KeyID: "k2", Algorithm: "RS256", Use: "sig"}}
	if _, err := c.Check(t.Context(), identitytest.Sign(t, jose.RS256, next, map[string]any{"typ": "at+jwt", "kid": "k2"}, i.Claims(nil))); err != nil {
		t.Errorf("a token signed with the new key: %v", err)
	}
}
