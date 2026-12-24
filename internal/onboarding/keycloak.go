package onboarding

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
)

// Keycloak is used here as its own administrator, to find people and to describe the portal.
type Keycloak struct {
	Address, Realm, Password string
	HTTP                     *http.Client
}

// ErrAway means that the identity provider does not answer.
var ErrAway = errors.New("the identity provider does not answer")

// KeycloakPassword reads the password of Keycloak's administrator. Keycloak takes its first one
// only from the environment, so the file has the name of the variable before the value.
func KeycloakPassword(file string) (string, error) {
	text, err := os.ReadFile(file)
	return strings.TrimPrefix(strings.TrimSpace(string(text)), "KC_BOOTSTRAP_ADMIN_PASSWORD="), err
}

// Subject returns the ID that a person has in every token. People sign in with a name, but it can
// change, so the journal never uses it for a decision.
func (k Keycloak) Subject(ctx context.Context, name string) (string, error) {
	token, err := k.token(ctx)
	if err != nil {
		return "", err
	}
	var found []struct {
		ID string `json:"id"`
	}
	if err := k.call(ctx, token, "GET", "/users?exact=true&username="+url.QueryEscape(name), nil, &found); err != nil {
		return "", err
	}
	if len(found) != 1 {
		return "", errors.New("the identity provider has no such person")
	}
	return found[0].ID, nil
}

// PortalClient is the portal's name at the identity provider.
const PortalClient = "sanad-portal"

// Portal describes the portal at this address, so that it can sign people in, and do nothing else.
// It reports whether something had to be changed. A description that differs in anything is made
// anew, because an old address or an old right could otherwise stay in it.
func (k Keycloak) Portal(ctx context.Context, address, password string) (bool, error) {
	mapper := func(name, kind string, config map[string]any) any {
		return map[string]any{"name": name, "protocol": "openid-connect", "protocolMapper": kind, "config": config}
	}
	wanted := map[string]any{"clientId": PortalClient, "name": "The portal", "enabled": true, "protocol": "openid-connect",
		"publicClient": false, "clientAuthenticatorType": "client-secret", "secret": password, "bearerOnly": false,
		"standardFlowEnabled": true, "implicitFlowEnabled": false, "directAccessGrantsEnabled": false, "serviceAccountsEnabled": false, "fullScopeAllowed": false,
		"redirectUris": []any{address + "/callback"}, "webOrigins": []any{},
		"attributes": map[string]any{"pkce.code.challenge.method": "S256", "access.token.header.type.rfc9068": "true", "use.refresh.tokens": "true"},
		// The same as for the command line in deploy/local/realm.json
		"protocolMappers": []any{
			mapper("the API is the audience", "oidc-audience-mapper", map[string]any{"included.custom.audience": "sanad-api", "access.token.claim": "true", "id.token.claim": "false", "introspection.token.claim": "true"}),
			mapper("RFC 9068 asks for the claim client_id, and Keycloak only sends azp", "oidc-hardcoded-claim-mapper", map[string]any{"claim.name": "client_id", "claim.value": PortalClient, "jsonType.label": "String",
				"access.token.claim": "true", "id.token.claim": "false", "userinfo.token.claim": "false", "introspection.token.claim": "true"}),
		}}
	token, err := k.token(ctx)
	if err != nil {
		return false, err
	}
	var found []map[string]any
	if err := k.call(ctx, token, "GET", "/clients?clientId="+PortalClient, nil, &found); err != nil {
		return false, err
	}
	for _, old := range found {
		if holds(old, wanted) {
			return false, nil
		}
		if err := k.call(ctx, token, "DELETE", "/clients/"+url.PathEscape(fmt.Sprint(old["id"])), nil, nil); err != nil {
			return false, err
		}
	}
	return true, k.call(ctx, token, "POST", "/clients", wanted, nil)
}

// holds reports whether everything that is wanted is there. A list must not have anything else.
// Keycloak adds more fields to a description than anybody has written.
func holds(found, wanted any) bool {
	switch wanted := wanted.(type) {
	case map[string]any:
		have, ok := found.(map[string]any)
		for name, value := range wanted {
			ok = ok && holds(have[name], value)
		}
		return ok
	case []any:
		have, _ := found.([]any)
		return len(have) == len(wanted) && !slices.ContainsFunc(wanted, func(value any) bool {
			return !slices.ContainsFunc(have, func(one any) bool { return holds(one, value) })
		})
	}
	return found == wanted
}

func (k Keycloak) token(ctx context.Context) (string, error) {
	form := url.Values{"client_id": {"admin-cli"}, "grant_type": {"password"}, "username": {"admin"}, "password": {k.Password}}
	request, err := http.NewRequestWithContext(ctx, "POST", k.Address+"/realms/master/protocol/openid-connect/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var token struct {
		Access string `json:"access_token"`
	}
	err = k.ask(request, &token)
	return token.Access, err
}

// call asks for something in the realm.
func (k Keycloak) call(ctx context.Context, token, method, path string, body, into any) error {
	var text []byte
	if body != nil {
		var err error
		if text, err = json.Marshal(body); err != nil {
			return err
		}
	}
	request, err := http.NewRequestWithContext(ctx, method, k.Address+"/admin/realms/"+url.PathEscape(k.Realm)+path, bytes.NewReader(text))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	return k.ask(request, into)
}

func (k Keycloak) ask(request *http.Request, into any) error {
	answer, err := k.HTTP.Do(request)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrAway, err)
	}
	defer answer.Body.Close()
	if answer.StatusCode >= 300 {
		return fmt.Errorf("the identity provider answered %s", answer.Status)
	}
	if into == nil {
		return nil
	}
	return json.NewDecoder(answer.Body).Decode(into)
}
