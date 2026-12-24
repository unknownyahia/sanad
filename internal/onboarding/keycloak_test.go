package onboarding

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
)

// keycloak stands in for the part of Keycloak that the setup uses. Like the real one, it adds
// something of its own to every client.
type keycloak struct {
	clients map[string]map[string]any
	made    int
}

func (k *keycloak) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply := func(status int, body any) {
		w.WriteHeader(status)
		_ = json.MarshalWrite(w, body)
	}
	id := r.PathValue("id")
	switch route := r.Method + " " + r.URL.Path; {
	case route == "POST /realms/master/protocol/openid-connect/token":
		if r.PostFormValue("username") != "admin" || r.PostFormValue("password") != "the-password" {
			reply(401, map[string]string{"error": "invalid_grant"})
			return
		}
		reply(200, map[string]string{"access_token": "the-token"})
	case r.Header.Get("Authorization") != "Bearer the-token":
		reply(401, nil)
	case route == "GET /admin/realms/sanad/users":
		reply(200, map[string][]any{"dana": {map[string]string{"id": "4711"}}}[r.URL.Query().Get("username")])
	case route == "GET /admin/realms/sanad/clients":
		found := []any{}
		for _, c := range k.clients {
			if c["clientId"] == r.URL.Query().Get("clientId") {
				found = append(found, c)
			}
		}
		reply(200, found)
	case route == "POST /admin/realms/sanad/clients":
		var c map[string]any
		if err := json.UnmarshalRead(r.Body, &c); err != nil {
			reply(400, nil)
			return
		}
		k.made++
		id = fmt.Sprint("client-", k.made)
		c["id"], c["notBefore"] = id, 0.0
		c["attributes"].(map[string]any)["client.secret.creation.time"] = "1"
		k.clients[id] = c
		w.WriteHeader(201)
	case r.Method == "DELETE" && k.clients[r.URL.Path[len("/admin/realms/sanad/clients/"):]] != nil:
		delete(k.clients, r.URL.Path[len("/admin/realms/sanad/clients/"):])
		w.WriteHeader(204)
	default:
		reply(404, nil)
	}
}

func TestThePortalCanOnlySignPeopleIn(t *testing.T) {
	other := map[string]any{"id": "x", "clientId": "sanad-cli"}
	stand := &keycloak{clients: map[string]map[string]any{"x": other}}
	server := httptest.NewServer(stand)
	defer server.Close()
	k := Keycloak{Address: server.URL, Realm: "sanad", Password: "the-password", HTTP: server.Client()}
	prepare := func(address, secret string, wants bool) map[string]any {
		t.Helper()
		changed, err := k.Portal(t.Context(), address, secret)
		if err != nil || changed != wants || len(stand.clients) != 2 || !maps.Equal(stand.clients["x"], other) {
			t.Fatalf("changed: %t, error: %v, clients: %v", changed, err, stand.clients)
		}
		return stand.clients[fmt.Sprint("client-", stand.made)]
	}
	const address = "http://localhost:8082"
	made := prepare(address, "first", true)
	for name, want := range map[string]any{"publicClient": false, "implicitFlowEnabled": false, "directAccessGrantsEnabled": false, "serviceAccountsEnabled": false, "fullScopeAllowed": false, "secret": "first"} {
		if made[name] != want {
			t.Errorf("%s is %v", name, made[name])
		}
	}
	prepare(address, "first", false)
	prepare(address, "second", true)
	// Whatever somebody has added or taken away is put right again.
	for _, spoil := range []func(map[string]any){
		func(c map[string]any) { c["redirectUris"] = append(c["redirectUris"].([]any), "http://evil.test/*") },
		func(c map[string]any) { c["webOrigins"] = []any{"*"} },
		func(c map[string]any) { c["directAccessGrantsEnabled"] = true },
		func(c map[string]any) { delete(c["attributes"].(map[string]any), "pkce.code.challenge.method") },
		func(c map[string]any) { c["protocolMappers"] = c["protocolMappers"].([]any)[:1] },
		func(c map[string]any) {
			c["protocolMappers"].([]any)[1].(map[string]any)["config"].(map[string]any)["claim.value"] = "sanad-cli"
		},
	} {
		spoil(stand.clients[fmt.Sprint("client-", stand.made)])
		prepare(address, "second", true)
		prepare(address, "second", false)
	}
	if again := prepare("https://portal.test", "second", true); fmt.Sprint(again["redirectUris"]) != "[https://portal.test/callback]" {
		t.Errorf("it comes back to %v", again["redirectUris"])
	}

	k.Password = "wrong"
	if _, err := k.Portal(t.Context(), address, "x"); err == nil || errors.Is(err, ErrAway) {
		t.Errorf("a wrong password: %v", err)
	}
	server.Close()
	if _, err := k.Portal(t.Context(), address, "x"); !errors.Is(err, ErrAway) {
		t.Errorf("Keycloak is away: %v", err)
	}
}

func TestAPersonIsFoundByName(t *testing.T) {
	server := httptest.NewServer(&keycloak{})
	defer server.Close()
	k := Keycloak{Address: server.URL, Realm: "sanad", Password: "the-password", HTTP: server.Client()}
	if id, err := k.Subject(t.Context(), "dana"); err != nil || id != "4711" {
		t.Errorf("%q, %v", id, err)
	}
	if id, err := k.Subject(t.Context(), "nobody"); err == nil {
		t.Errorf("found %q", id)
	}
}
