package portal

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// session belongs to one browser. It ends when the person signs out, after half an hour without a
// request, after ten hours, and as soon as the identity provider renews no token any more.
type session struct {
	key     [32]byte
	person  string // the ID at the identity provider
	name    string
	token   string // stands in every form, so nobody else can write one
	begun   time.Time
	used    time.Time // guarded by the list of sessions, like key
	admin   atomic.Bool
	asked   atomic.Int64
	turn    sync.Mutex // guards what is below
	allowed string     // the access token
	refresh string
	expires time.Time
}

const (
	idle    = 30 * time.Minute
	longest = 10 * time.Hour
	most    = 10 // of one person at a time, or somebody could fill the memory
)

type sessions struct {
	turn sync.Mutex
	all  map[[32]byte]*session // by the checksum of the cookie, so the memory holds no cookie
}

func (l *sessions) begin(s *session) (cookie string) {
	cookie, s.token, s.begun, s.used = rand.Text()+rand.Text(), rand.Text(), time.Now(), time.Now()
	s.key = sha256.Sum256([]byte(cookie))
	l.turn.Lock()
	defer l.turn.Unlock()
	var oldest *session
	count := 0
	for key, other := range l.all {
		if other.over() {
			delete(l.all, key)
		} else if other.person == s.person {
			if count++; oldest == nil || other.used.Before(oldest.used) {
				oldest = other
			}
		}
	}
	if count >= most {
		delete(l.all, oldest.key)
	}
	l.all[s.key] = s
	return cookie
}

func (s *session) over() bool { return time.Since(s.used) > idle || time.Since(s.begun) > longest }

func (l *sessions) find(r *http.Request, name string) *session {
	cookie, err := r.Cookie(name)
	if err != nil {
		return nil
	}
	l.turn.Lock()
	defer l.turn.Unlock()
	key := sha256.Sum256([]byte(cookie.Value))
	found := l.all[key]
	if found == nil || found.over() {
		delete(l.all, key)
		return nil
	}
	// A page that looks for news by itself does not keep the session alive.
	if r.Header.Get("Sanad-Look") == "" {
		found.used = time.Now()
	}
	return found
}

func (l *sessions) end(s *session) {
	l.turn.Lock()
	defer l.turn.Unlock()
	delete(l.all, s.key)
}

// cookie is the name of the session's cookie. With a certificate, the browser itself makes sure
// that no other address can set it.
func (s *portal) cookie() string {
	if s.secure {
		return "__Host-sanad"
	}
	return "sanad"
}

func (s *portal) setCookie(w http.ResponseWriter, name, value, path string, age int) {
	// Lax, because the way back from the identity provider begins on its page.
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: path, MaxAge: age, HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteLaxMode})
}

// provider is the identity provider. It is asked for its addresses at the first sign-in, so the
// portal can start before it.
type provider struct {
	turn sync.Mutex
	*oidc.Provider
}

func (s *portal) signsIn(ctx context.Context) (*oidc.Provider, oauth2.Config, error) {
	s.provider.turn.Lock()
	defer s.provider.turn.Unlock()
	if s.provider.Provider == nil {
		found, err := oidc.NewProvider(oidc.ClientContext(ctx, s.HTTP), s.Issuer)
		if err != nil {
			return nil, oauth2.Config{}, err
		}
		s.provider.Provider = found
	}
	to := s.provider.Endpoint()
	to.AuthStyle = oauth2.AuthStyleInParams
	return s.provider.Provider, oauth2.Config{ClientID: s.Client, ClientSecret: s.Secret, Endpoint: to, RedirectURL: s.Address + "/callback", Scopes: []string{oidc.ScopeOpenID}}, nil
}

// attempt is what the browser keeps while its person signs in.
type attempt struct {
	State, Nonce, Verifier, To string
}

const attempting = "sanad-sign-in"

func (s *portal) signIn(w http.ResponseWriter, r *http.Request) {
	_, config, err := s.signsIn(r.Context())
	if err != nil {
		slog.Error("nobody can sign in", "error", err.Error())
		s.write(w, http.StatusBadGateway, "message", view{Title: "The sign-in service does not answer", Data: message{"Apps go on without it. Try again later.", "/", "Try again"}})
		return
	}
	try := attempt{rand.Text(), rand.Text(), oauth2.GenerateVerifier(), local(r.URL.Query().Get("to"))}
	text, err := json.Marshal(try)
	if err != nil {
		slog.Error("cannot begin a sign-in", "error", err.Error())
		return
	}
	s.setCookie(w, attempting, base64.RawURLEncoding.EncodeToString(text), "/callback", 600)
	http.Redirect(w, r, config.AuthCodeURL(try.State, oidc.Nonce(try.Nonce), oauth2.S256ChallengeOption(try.Verifier)), http.StatusFound)
}

// local makes sure that nobody is sent to another site after signing in.
func local(to string) string {
	found, err := url.Parse(to)
	if err != nil || found.IsAbs() || found.Host != "" || !strings.HasPrefix(to, "/") || strings.HasPrefix(to, "//") || strings.ContainsAny(to, "\\\r\n\t") {
		return "/"
	}
	return to
}

func (s *portal) callback(w http.ResponseWriter, r *http.Request) {
	refuse := func(status int, title, detail string) {
		s.write(w, status, "message", view{Title: title, Data: message{detail, "/", "Sign in again"}})
	}
	var try attempt
	if cookie, err := r.Cookie(attempting); err == nil {
		if text, err := base64.RawURLEncoding.DecodeString(cookie.Value); err == nil {
			_ = json.Unmarshal(text, &try)
		}
	}
	s.setCookie(w, attempting, "", "/callback", -1)
	q := r.URL.Query()
	if try.State == "" || subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(try.State)) != 1 {
		refuse(http.StatusBadRequest, "This sign-in did not begin here", "It was begun in another window, or it took longer than ten minutes.")
		return
	}
	who, err := s.exchange(r.Context(), try, q)
	if err != nil {
		slog.Warn("a sign-in did not work", "error", err.Error())
		refuse(http.StatusForbidden, "The sign-in did not work", "The sign-in service has refused it, or it did not answer.")
		return
	}
	s.setCookie(w, s.cookie(), s.sessions.begin(who), "/", 0)
	http.Redirect(w, r, local(try.To), http.StatusSeeOther)
}

// exchange turns what the browser has brought back into a session.
func (s *portal) exchange(ctx context.Context, try attempt, q url.Values) (*session, error) {
	if from := q.Get("iss"); q.Get("error") != "" || q.Get("code") == "" || from != "" && from != s.Issuer {
		return nil, fmt.Errorf("the browser came back with error=%q iss=%q", q.Get("error"), from)
	}
	provider, config, err := s.signsIn(ctx)
	if err != nil {
		return nil, err
	}
	ctx = oidc.ClientContext(ctx, s.HTTP)
	token, err := config.Exchange(ctx, q.Get("code"), oauth2.VerifierOption(try.Verifier))
	if err != nil {
		return nil, brief(err)
	}
	written, _ := token.Extra("id_token").(string)
	identity, err := provider.Verifier(&oidc.Config{ClientID: s.Client}).Verify(ctx, written)
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare([]byte(identity.Nonce), []byte(try.Nonce)) != 1 {
		return nil, errors.New("the identity token is for another sign-in")
	}
	var claims struct {
		Name string `json:"preferred_username"`
	}
	if err := identity.Claims(&claims); err != nil {
		return nil, err
	}
	return &session{person: identity.Subject, name: cmp.Or(claims.Name, identity.Subject), allowed: token.AccessToken, refresh: token.RefreshToken, expires: token.Expiry}, nil
}

// brief leaves out the answer of the identity provider, which can hold more than its error.
func brief(err error) error {
	var answer *oauth2.RetrieveError
	if errors.As(err, &answer) && answer.ErrorCode != "" {
		return errors.New("the identity provider says " + answer.ErrorCode)
	}
	return err
}

// access returns an access token that is still good for a moment, and renews it if necessary.
func (s *portal) access(ctx context.Context, who *session) (string, error) {
	who.turn.Lock()
	defer who.turn.Unlock()
	if time.Until(who.expires) > 30*time.Second {
		return who.allowed, nil
	}
	away := &problem{Title: "The sign-in service does not answer", Detail: "Your session cannot be renewed at the moment. Apps go on without it. Try again later.", Code: "no_answer", Status: http.StatusBadGateway}
	_, config, err := s.signsIn(ctx)
	if err != nil {
		return "", away
	}
	fresh, err := config.TokenSource(oidc.ClientContext(ctx, s.HTTP), &oauth2.Token{RefreshToken: who.refresh}).Token()
	var answer *oauth2.RetrieveError
	if errors.As(err, &answer) && answer.ErrorCode == "invalid_grant" {
		s.sessions.end(who) // it was ended there, or the person may no longer sign in
		return "", errSignIn
	} else if err != nil {
		slog.Error("cannot renew a session", "error", brief(err).Error())
		return "", away
	}
	who.allowed, who.refresh, who.expires = fresh.AccessToken, cmp.Or(fresh.RefreshToken, who.refresh), fresh.Expiry
	return who.allowed, nil
}

// signOut ends the session here and at the identity provider. Otherwise the next person at this
// computer would be signed in again without a password.
func (p *page) signOut() error {
	p.sessions.end(p.who)
	p.setCookie(p.w, p.cookie(), "", "/", -1)
	if err := p.endThere(p.r.Context()); err != nil {
		slog.Error("the identity provider keeps a session", "error", err.Error())
		p.write(p.w, http.StatusOK, "message", view{Title: "You have signed out here only", Data: message{
			"The sign-in service could not be told. Its own session ends after half an hour. Close the browser if other people use this computer.", "/", "Sign in again"}})
		return nil
	}
	return p.redirect("/signed-out")
}

func (p *page) endThere(ctx context.Context) error {
	provider, _, err := p.signsIn(ctx)
	if err != nil {
		return err
	}
	var found struct {
		End string `json:"end_session_endpoint"`
	}
	if err := provider.Claims(&found); err != nil || found.End == "" {
		return errors.Join(err, errors.New("it names no address for that"))
	}
	p.who.turn.Lock()
	form := url.Values{"client_id": {p.Client}, "client_secret": {p.Secret}, "refresh_token": {p.who.refresh}}
	p.who.turn.Unlock()
	request, err := http.NewRequestWithContext(ctx, "POST", found.End, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	answer, err := p.HTTP.Do(request)
	if err != nil {
		return err
	}
	defer answer.Body.Close()
	if answer.StatusCode >= 300 {
		return fmt.Errorf("it answered %s", answer.Status)
	}
	return nil
}
