package cli

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json/v2"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// The lab's addresses. `sanad auth login` keeps others in the session.
const (
	labAPI    = "http://127.0.0.1:8081"
	labIssuer = "http://127.0.0.1:8080/realms/sanad"
	clientID  = "sanad-cli"
)

// session is what a sign-in leaves behind. The file is as secret as a password.
type session struct {
	API      string    `json:"api"`
	Issuer   string    `json:"issuer,omitzero"`
	TokenURL string    `json:"tokenUrl,omitzero"`
	Name     string    `json:"name,omitzero"`
	Access   string    `json:"accessToken"`
	Refresh  string    `json:"refreshToken,omitzero"`
	Expires  time.Time `json:"expiresAt,omitzero"`
}

func (c *call) file() string { return filepath.Join(c.Folder, "session.json") }

// open finds the session. A job without a person brings its own access token.
func (c *call) open() error {
	if token := c.Getenv("SANAD_TOKEN"); token != "" {
		c.session = &session{API: or(c.Getenv("SANAD_API"), labAPI), Access: token}
		return nil
	}
	text, err := os.ReadFile(c.file())
	if errors.Is(err, os.ErrNotExist) {
		return signIn("Nobody has signed in here.")
	} else if err != nil {
		return err
	}
	c.session = new(session)
	if err := json.Unmarshal(text, c.session); err != nil {
		return signIn("The session in " + c.file() + " is damaged.")
	}
	return nil
}

func signIn(why string) *problem {
	return &problem{Code: "unauthenticated", Title: "Sign in first", Detail: why + " Use sanad auth login.", exit: notAllowed}
}

// save replaces the file in one step, so that another sanad never reads half of it.
func (c *call) save() error {
	text, err := json.Marshal(c.session)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(c.Folder, 0o700); err != nil {
		return err
	}
	fresh, err := os.CreateTemp(c.Folder, "session-*") // only this user can read it
	if err != nil {
		return err
	}
	_, err = fresh.Write(text)
	if err = errors.Join(err, fresh.Close()); err == nil {
		err = os.Rename(fresh.Name(), c.file())
	}
	if err != nil {
		_ = os.Remove(fresh.Name())
	}
	return err
}

// token returns an access token that is still good for a moment. Two commands at once may
// both renew it. Keycloak allows that.
func (c *call) token(ctx context.Context) (string, error) {
	s := c.session
	if s.Refresh == "" || time.Until(s.Expires) > 30*time.Second {
		return s.Access, nil
	}
	config := oauth2.Config{ClientID: clientID, Endpoint: oauth2.Endpoint{TokenURL: s.TokenURL, AuthStyle: oauth2.AuthStyleInParams}}
	fresh, err := config.TokenSource(oidc.ClientContext(ctx, c.HTTP), &oauth2.Token{RefreshToken: s.Refresh}).Token()
	var answer *oauth2.RetrieveError
	if errors.As(err, &answer) && answer.ErrorCode == "invalid_grant" {
		return "", signIn("The session has ended.")
	} else if err != nil {
		return "", &problem{Code: "no_answer", Title: "The identity provider does not answer", Detail: err.Error(), exit: unavailable}
	}
	s.Access, s.Refresh, s.Expires = fresh.AccessToken, or(fresh.RefreshToken, s.Refresh), fresh.Expiry
	return s.Access, c.save()
}

// login signs a person in with the authorization code flow and PKCE. The password only ever
// goes to the identity provider's own page.
func (c *call) login(ctx context.Context) error {
	api := c.flags.String("api", or(c.Getenv("SANAD_API"), labAPI), "`ADDRESS` of the platform's API")
	issuer := c.flags.String("issuer", or(c.Getenv("SANAD_ISSUER"), labIssuer), "`ADDRESS` of the identity provider")
	silent := c.flags.Bool("no-browser", false, "only print the link, and open no browser")
	limit := c.flags.Duration("timeout", 5*time.Minute, "how long to wait for the sign-in, such as 5m")
	if _, err := c.parse(); err != nil {
		return err
	}
	ctx, stop := context.WithTimeout(oidc.ClientContext(ctx, c.HTTP), *limit)
	defer stop()
	provider, err := oidc.NewProvider(ctx, *issuer)
	if err != nil {
		return &problem{Code: "no_answer", Title: "The identity provider does not answer", Detail: err.Error(), exit: unavailable}
	}
	line, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer line.Close()
	config := oauth2.Config{ClientID: clientID, Endpoint: provider.Endpoint(), Scopes: []string{oidc.ScopeOpenID},
		RedirectURL: "http://" + line.Addr().String() + "/callback"}
	state, nonce, verifier := rand.Text(), rand.Text(), oauth2.GenerateVerifier()
	address := config.AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier))
	fmt.Fprintf(c.Err, "Sign in here:\n\n  %s\n\n", address)
	if !*silent {
		if err := c.Browse(address); err != nil {
			fmt.Fprintln(c.Err, "The browser cannot be opened from here, so open the link yourself.")
		}
	}

	code, err := receive(ctx, line, state, *issuer)
	if err != nil {
		return err
	}
	token, err := config.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		return &problem{Code: "unauthenticated", Title: "The sign-in did not work", Detail: err.Error(), exit: notAllowed}
	}
	written, _ := token.Extra("id_token").(string)
	who, err := provider.Verifier(&oidc.Config{ClientID: clientID}).Verify(ctx, written)
	if err != nil || subtle.ConstantTimeCompare([]byte(who.Nonce), []byte(nonce)) != 1 {
		return &problem{Code: "unauthenticated", Title: "The sign-in did not work", Detail: "The identity token is not valid.", exit: notAllowed}
	}
	var claims struct {
		Name string `json:"preferred_username"`
	}
	if err := who.Claims(&claims); err != nil {
		return err
	}
	c.session = &session{API: strings.TrimRight(*api, "/"), Issuer: *issuer, TokenURL: provider.Endpoint().TokenURL, Name: or(claims.Name, who.Subject),
		Access: token.AccessToken, Refresh: token.RefreshToken, Expires: token.Expiry}
	if err := c.save(); err != nil {
		return err
	}
	return c.introduce(ctx)
}

// receive waits for the browser to come back with the code. Anything else that finds the
// port cannot know the state, and gets no further.
func receive(ctx context.Context, line net.Listener, state, issuer string) (string, error) {
	type result struct {
		code string
		err  error
	}
	done := make(chan result, 1)
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/callback" || subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 {
			http.NotFound(w, r)
			return
		}
		out, says := result{code: q.Get("code")}, "You are signed in. You can close this page."
		if from := q.Get("iss"); q.Get("error") != "" || out.code == "" || from != "" && from != issuer {
			says = "The sign-in did not work. " + or(q.Get("error_description"), q.Get("error"))
			out = result{err: &problem{Code: "unauthenticated", Title: "The sign-in did not work", Detail: or(q.Get("error_description"), q.Get("error")), exit: notAllowed}}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, "<!doctype html><html lang=en><title>Sanad</title><p>%s</p></html>", html.EscapeString(says))
		select {
		case done <- out:
		default:
		}
	})}
	go func() { _ = server.Serve(line) }()
	defer func() {
		last, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second) // so that the page still arrives
		defer stop()
		_ = server.Shutdown(last)
	}()
	select {
	case out := <-done:
		return out.code, out.err
	case <-ctx.Done():
		return "", &problem{Code: "unauthenticated", Title: "Nobody has signed in", Detail: "The time for it is over.", exit: notAllowed}
	}
}

func (c *call) whoami(ctx context.Context) error {
	if _, err := c.parse(); err != nil {
		return err
	}
	if err := c.open(); err != nil {
		return err
	}
	return c.introduce(ctx)
}

// introduce says who has signed in and what the platform knows about them.
func (c *call) introduce(ctx context.Context) error {
	body, err := c.get(ctx, "/v1/tenants", nil)
	if err != nil {
		return err
	}
	var found struct {
		Items []membership `json:"items"`
	}
	if err := json.Unmarshal(body, &found); err != nil {
		return err
	}
	if c.json {
		c.print(map[string]any{"name": c.session.Name, "api": c.session.API, "tenants": found.Items})
		return nil
	}
	fmt.Fprintf(c.Out, "Signed in as %s at %s.\n", or(c.session.Name, "the owner of SANAD_TOKEN"), c.session.API)
	if len(found.Items) == 0 {
		fmt.Fprintln(c.Out, "The platform knows no tenant of this account yet. The operator adds you to one.")
	}
	for _, m := range found.Items {
		fmt.Fprintf(c.Out, "  %s: %s\n", m.Name, strings.Join(m.Roles, ", "))
	}
	return nil
}

func (c *call) logout(ctx context.Context) error {
	if _, err := c.parse(); err != nil {
		return err
	}
	text, err := os.ReadFile(c.file())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var s session
	if json.Unmarshal(text, &s) == nil && s.Refresh != "" {
		// The file goes in any case. If the identity provider is away, its session ends by itself.
		if err := c.revoke(ctx, s); err != nil {
			fmt.Fprintln(c.Err, "The identity provider could not be told, so the session there ends by itself:", err)
		}
	}
	if err := os.Remove(c.file()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if c.json {
		c.print(map[string]bool{"signedOut": true})
	} else {
		fmt.Fprintln(c.Out, "Signed out.")
	}
	return nil
}

func (c *call) revoke(ctx context.Context, s session) error {
	provider, err := oidc.NewProvider(oidc.ClientContext(ctx, c.HTTP), s.Issuer)
	if err != nil {
		return err
	}
	var found struct {
		Revocation string `json:"revocation_endpoint"`
	}
	if err := provider.Claims(&found); err != nil || found.Revocation == "" {
		return errors.Join(err, errors.New("it names no address for that"))
	}
	form := url.Values{"client_id": {clientID}, "token": {s.Refresh}, "token_type_hint": {"refresh_token"}}
	request, err := http.NewRequestWithContext(ctx, "POST", found.Revocation, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	answer, err := c.HTTP.Do(request)
	if err != nil {
		return err
	}
	defer answer.Body.Close()
	if answer.StatusCode != http.StatusOK {
		return fmt.Errorf("it answered %s", answer.Status)
	}
	return nil
}
