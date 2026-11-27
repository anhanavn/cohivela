//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package login

// The step-up login (09 §9.6, Step-up in the CLI) against the fake issuer and a
// real store in a test directory.

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// stepUpResult is what a step-up ended with.
type stepUpResult struct {
	token  string
	err    error
	prompt *prompt
	rec    *recordingTransport
}

// stepUp runs a step-up as the person of the fixture and plays the browser. during,
// when it is not nil, runs once the browser has been redirected and before the
// callback is requested: the person is at the provider, and the test changes what
// the CLI holds in the meantime. A step-up that ends before it prints a URL
// (no stored login) ends the helper at once.
func (sf *sessionFixture) stepUp(key Key, port int, during func()) stepUpResult {
	sf.t.Helper()
	return sf.stepUpSent(key, sf.login.IDToken, port, during)
}

// stepUpSent is stepUp for a command whose refused request carried sent.
func (sf *sessionFixture) stepUpSent(key Key, sent string, port int, during func()) stepUpResult {
	sf.t.Helper()
	ctx := boundedContext(sf.t)
	res := stepUpResult{prompt: newPrompt(), rec: &recordingTransport{rt: sf.iss.Transport()}}
	deps := StepUpDeps{Clock: sf.clk, Random: &blockRandom{}, Transport: res.rec, Prompt: res.prompt, RequestTimeout: 2 * time.Second}
	type ended struct {
		token string
		err   error
	}
	ch := make(chan ended, 1)
	go func() {
		token, err := StepUp(ctx, sf.store, key, sent, port, deps)
		ch <- ended{token, err}
	}()
	select {
	case <-res.prompt.ready:
	case e := <-ch:
		res.token, res.err = e.token, e.err
		return res
	case <-time.After(testBound):
		sf.t.Fatal("the step-up printed no URL and did not end")
	}
	printed, err := res.prompt.authURL(ctx)
	if err != nil {
		sf.t.Fatal(err)
	}
	loc, err := sf.iss.Authorize(ctx, printed)
	if err != nil {
		sf.t.Fatalf("Authorize: %v", err)
	}
	if during != nil {
		during()
	}
	if p, err := get(ctx, http.MethodGet, loc, ""); err != nil || p.status != http.StatusOK {
		sf.t.Fatalf("the callback answered %d (%v), want 200", p.status, err)
	}
	select {
	case e := <-ch:
		res.token, res.err = e.token, e.err
	case <-time.After(testBound):
		sf.t.Fatal("the step-up did not end")
	}
	return res
}

// authTimeOf is the auth_time of a compact ID token.
func authTimeOf(t testing.TB, token string) time.Time {
	t.Helper()
	n, ok := claimOf(t, token, "auth_time").(float64)
	if !ok {
		t.Fatalf("the token has no auth_time")
	}
	return time.Unix(int64(n), 0).UTC()
}

func TestStepUpLogsThePersonInAgainWithPromptLoginAndMaxAgeZeroAndStoresTheNewLogin(t *testing.T) {
	t.Parallel()
	sf := newSession(t, epoch)
	loginAuth := authTimeOf(t, sf.login.IDToken)
	later := epoch.Add(11 * time.Minute)
	sf.clk.Set(later)

	res := sf.stepUp(sf.key, 0, nil)
	if res.err != nil {
		t.Fatalf("StepUp: %v", res.err)
	}

	stored, err := sf.store.Load(boundedContext(t), sf.key)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if res.token != stored.IDToken || stored.IDToken == sf.login.IDToken {
		t.Error("StepUp must return the ID token it stored, and it must be a new one")
	}
	if got := authTimeOf(t, stored.IDToken); !got.Equal(later) || !loginAuth.Equal(epoch) {
		t.Errorf("auth_time = %v after the step-up and %v before, want %v and %v", got, loginAuth, later, epoch)
	}
	if stored.ServerURL != sf.login.ServerURL || stored.Issuer != sf.login.Issuer || stored.ClientID != sf.login.ClientID {
		t.Error("a step-up changed the server URL, the issuer or the client ID of the login")
	}
	if stored.RefreshToken == "" || stored.RefreshToken == sf.login.RefreshToken {
		t.Error("the new login must carry its own refresh token")
	}
	if got := sf.iss.RefreshTokenState(stored.RefreshToken); got != httpapitest.TokenCurrent {
		t.Errorf("the new refresh token is %s, want current", got)
	}
	if got := sf.iss.RefreshTokenState(sf.login.RefreshToken); got != httpapitest.TokenCurrent {
		t.Errorf("the old refresh token is %s, want current: only logout revokes", got)
	}
	if n := len(sf.iss.RevokeRequests()); n != 0 {
		t.Errorf("the step-up sent %d revocation requests, want none", n)
	}

	// The authorization request of the step-up: the eight parameters of the login
	// and prompt=login and max_age=0, nothing more.
	reqs := sf.iss.AuthorizeRequests()
	if len(reqs) != 2 {
		t.Fatalf("authorization requests = %d, want the login's and the step-up's", len(reqs))
	}
	q := reqs[1].Query
	names := make([]string, 0, len(q))
	for name := range q {
		names = append(names, name)
	}
	slices.Sort(names)
	want := []string{"client_id", "code_challenge", "code_challenge_method", "max_age", "nonce", "prompt", "redirect_uri", "response_type", "scope", "state"}
	if !slices.Equal(names, want) {
		t.Errorf("parameters = %v, want %v", names, want)
	}
	if q.Get("prompt") != "login" || q.Get("max_age") != "0" || q.Get("scope") != "openid" || q.Get("client_id") != sf.login.ClientID {
		t.Errorf("prompt=%q max_age=%q scope=%q client_id=%q", q.Get("prompt"), q.Get("max_age"), q.Get("scope"), q.Get("client_id"))
	}
	if len(reqs[0].Query["prompt"]) != 0 || len(reqs[0].Query["max_age"]) != 0 {
		t.Error("a plain login must not send prompt or max_age")
	}
	if first, _, _ := strings.Cut(res.prompt.String(), "\n"); first != inviteStepUp {
		t.Errorf("first prompt line = %q, want %q", first, inviteStepUp)
	}
	if got := res.rec.hosts(); !slices.Equal(got, []string{sf.host()}) {
		t.Errorf("hosts contacted = %v, want only the issuer's %s", got, sf.host())
	}
}

func TestStepUpRefusesAnotherAccountAndKeepsTheStoredLogin(t *testing.T) {
	t.Parallel()
	sf := newSession(t, epoch)
	sf.clk.Set(epoch.Add(11 * time.Minute))
	sf.iss.Configure(func(b *httpapitest.Behavior) { b.Subject = "another-person" })
	before := sf.fileBytes()

	res := sf.stepUp(sf.key, 0, nil)

	wantFailure(t, res.err, errs.Unauthenticated, RuleAnotherAccount, sf.secrets("another-person")...)
	if sf.fileBytes() != before {
		t.Error("a refused step-up changed the stored login")
	}
}

func TestStepUpRefusesAnIDTokenWithoutAuthTimeAndKeepsTheStoredLogin(t *testing.T) {
	t.Parallel()
	sf := newSession(t, epoch)
	sf.clk.Set(epoch.Add(11 * time.Minute))
	sf.iss.SetIDTokenFault(httpapitest.GrantCode, &httpapitest.IDTokenFault{Claims: map[string]any{"auth_time": nil}})
	before := sf.fileBytes()

	res := sf.stepUp(sf.key, 0, nil)

	wantFailure(t, res.err, errs.Unauthenticated, RuleNoAuthTime, sf.secrets()...)
	if sf.fileBytes() != before {
		t.Error("a refused step-up changed the stored login")
	}
}

func TestStepUpReadsTheFileAgainUnderTheLockAndStoresNothingForAnotherLogin(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		during func(sf *sessionFixture)
		kind   errs.Kind
		rule   string
		file   func(sf *sessionFixture, replaced string) string // the file that must be left; "" is none
	}{
		{"another subject was stored meanwhile", func(sf *sessionFixture) {
			token := sf.iss.Mint(sf.iss.Claims(sf.clk.Now(), map[string]any{"sub": "someone-else"}))
			other := sf.login
			other.IDToken, other.RefreshToken = token, ""
			if err := sf.store.Save(boundedContext(sf.t), other); err != nil {
				sf.t.Fatalf("Save: %v", err)
			}
		}, errs.Unauthenticated, RuleAnotherAccount, func(sf *sessionFixture, _ string) string { return sf.fileBytes() }},
		{"a login for another server was stored meanwhile", func(sf *sessionFixture) {
			other := sf.login
			other.ServerURL = "https://other.example"
			if err := sf.store.Save(boundedContext(sf.t), other); err != nil {
				sf.t.Fatalf("Save: %v", err)
			}
		}, errs.Unauthenticated, RuleNotLoggedIn, func(sf *sessionFixture, _ string) string { return sf.fileBytes() }},
		{"the login was removed meanwhile", func(sf *sessionFixture) {
			if _, err := sf.store.Delete(boundedContext(sf.t)); err != nil {
				sf.t.Fatalf("Delete: %v", err)
			}
		}, errs.Unauthenticated, RuleNotLoggedIn, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sf := newSession(t, epoch)
			sf.clk.Set(epoch.Add(11 * time.Minute))
			var after string
			res := sf.stepUp(sf.key, 0, func() {
				tt.during(sf)
				if tt.file != nil {
					after = sf.fileBytes()
				}
			})
			wantFailure(t, res.err, tt.kind, tt.rule, sf.secrets("someone-else")...)
			if tt.file != nil {
				if got := sf.fileBytes(); got != after {
					t.Error("the step-up changed what another command had stored")
				}
				return
			}
			if _, err := sf.store.Load(boundedContext(t), sf.key); errs.KindOf(err) != errs.Unauthenticated {
				t.Errorf("Load after the step-up of a removed login = %v, want not logged in: the step-up must not create the login", err)
			}
		})
	}
}

func TestStepUpIsNotLoggedInWithoutAStoredLoginForTheKeyAndContactsNothing(t *testing.T) {
	t.Parallel()
	sf := newSession(t, epoch)
	for name, key := range map[string]Key{
		"another server":    {ServerURL: "https://other.example", Issuer: sf.key.Issuer, ClientID: sf.key.ClientID},
		"another issuer":    {ServerURL: sf.key.ServerURL, Issuer: "https://other-issuer.example", ClientID: sf.key.ClientID},
		"another client ID": {ServerURL: sf.key.ServerURL, Issuer: sf.key.Issuer, ClientID: "other-client"},
		"no server":         {},
	} {
		t.Run(name, func(t *testing.T) {
			before := sf.fileBytes()
			res := sf.stepUp(key, 0, nil)
			wantFailure(t, res.err, errs.Unauthenticated, RuleNotLoggedIn, sf.secrets()...)
			if reqs := res.rec.requests(); len(reqs) != 0 {
				t.Errorf("the step-up sent %v, want nothing", reqs)
			}
			if sf.fileBytes() != before {
				t.Error("a refused step-up changed the stored login")
			}
		})
	}
}

func TestStepUpRefusesAnAuthorizationEndpointThatNamesPromptOrMaxAge(t *testing.T) {
	t.Parallel()
	for _, param := range []string{"prompt=none", "max_age=300"} {
		t.Run(param, func(t *testing.T) {
			t.Parallel()
			sf := newSession(t, epoch)
			sf.clk.Set(epoch.Add(11 * time.Minute))
			sf.iss.SetDiscovery(func(doc map[string]any) {
				u, err := url.Parse(doc["authorization_endpoint"].(string))
				if err != nil {
					t.Errorf("authorization_endpoint: %v", err)
					return
				}
				u.RawQuery = param
				doc["authorization_endpoint"] = u.String()
			})
			before := sf.fileBytes()

			res := sf.stepUp(sf.key, 0, nil)

			wantFailure(t, res.err, errs.Invalid, RuleEndpointInvalid, sf.secrets()...)
			if sf.fileBytes() != before {
				t.Error("a refused step-up changed the stored login")
			}
			if n := sf.iss.AuthorizeHits(); n != 1 {
				t.Errorf("authorization hits = %d, want only the login's", n)
			}
			// A plain login keeps accepting the endpoint: prompt and max_age are the
			// step-up's parameters, not step 3's. The fixture's prompt has been used.
			sf.fixture.prompt = newPrompt()
			sf.fixture.deps.Prompt = sf.fixture.prompt
			if o := sf.complete(); o.err != nil {
				t.Errorf("a login at an endpoint that names %s: %v", param, o.err)
			}
		})
	}
}

func TestStepUpUsesTheGivenPortAndRefusesOneOutOfRange(t *testing.T) {
	t.Parallel()
	sf := newSession(t, epoch)
	res := sf.stepUp(sf.key, 80, nil)
	wantFailure(t, res.err, errs.Invalid, "out_of_range", sf.secrets()...)
	if e, ok := errors.AsType[*errs.Error](res.err); !ok || e.Detail["variable"] != "COHIVELA_LOGIN_PORT" {
		t.Errorf("error = %v, want variable COHIVELA_LOGIN_PORT", res.err)
	}
	if reqs := res.rec.requests(); len(reqs) != 0 {
		t.Errorf("the step-up sent %v before it checked its settings", reqs)
	}
}

func TestStepUpNeedsAStoreAClockAndAPrompt(t *testing.T) {
	t.Parallel()
	sf := newSession(t, epoch)
	ctx := boundedContext(t)
	good := StepUpDeps{Clock: sf.clk, Prompt: newPrompt()}
	for name, call := range map[string]func() (string, error){
		"no store": func() (string, error) { return StepUp(ctx, nil, sf.key, sf.login.IDToken, 0, good) },
		"no clock": func() (string, error) {
			return StepUp(ctx, sf.store, sf.key, sf.login.IDToken, 0, StepUpDeps{Prompt: good.Prompt})
		},
		"no prompt": func() (string, error) {
			return StepUp(ctx, sf.store, sf.key, sf.login.IDToken, 0, StepUpDeps{Clock: sf.clk})
		},
	} {
		if _, err := call(); err == nil || errs.KindOf(err) != "" {
			t.Errorf("%s: error = %v, want a programmer's error with no kind", name, err)
		}
	}
}

func TestStepUpIsAnotherAccountWhenTheFileHoldsAnotherSubjectThanTheRequestCarried(t *testing.T) {
	t.Parallel()
	sf := newSession(t, epoch)
	sf.clk.Set(epoch.Add(11 * time.Minute))
	// Another command stored another person's login after this command sent its request.
	other := sf.login
	other.IDToken, other.RefreshToken = sf.iss.Mint(sf.iss.Claims(sf.clk.Now(), map[string]any{"sub": "someone-else"})), ""
	if err := sf.store.Save(boundedContext(t), other); err != nil {
		t.Fatalf("Save: %v", err)
	}
	before := sf.fileBytes()

	res := sf.stepUp(sf.key, 0, nil) // the request carried the first person's token

	wantFailure(t, res.err, errs.Unauthenticated, RuleAnotherAccount, sf.secrets("someone-else")...)
	if reqs := res.rec.requests(); len(reqs) != 0 {
		t.Errorf("the step-up sent %v, want nothing: the login to approve was not this person's", reqs)
	}
	if sf.fileBytes() != before {
		t.Error("a refused step-up changed the stored login")
	}
}
