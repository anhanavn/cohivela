package login

// Step-up in the CLI (09 §9.6, Step-up in the CLI): the login of a person whose
// stored login the server found too old for an operation. It is steps 1 to 6 of
// the login with prompt=login and max_age=0, for the issuer and the client ID of
// the stored login, and it stores the new login under the lock after it has read
// the file again. It prints only the authorization URL, on the prompt, and never
// calls the server: the CLI sends the request again.

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"golang.org/x/oauth2"

	"github.com/anhanavn/cohivela/internal/platform/clock"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// RuleNoAuthTime is the rule (unauthenticated) of a step-up whose ID token has
// no auth_time, and so cannot show how recently the person logged in. Another
// issuer or subject than the stored login's is RuleAnotherAccount.
const RuleNoAuthTime = "no_auth_time"

const opStepUp = "login.StepUp"

var errMissingStepUpDeps = errors.New("login.StepUp: the store, the clock and the prompt are required")

// StepUpDeps is what a step-up takes from outside, as Deps does for a login
// without the store: the stored login is the Store given to StepUp.
type StepUpDeps struct {
	// Clock is the CLI's clock (required).
	Clock clock.Clock
	// Random is the source of the state, the nonce and the PKCE verifier; nil is
	// crypto/rand.
	Random io.Reader
	// Transport sends the requests to the issuer; nil is the production
	// transport.
	Transport http.RoundTripper
	// Prompt receives the authorization URL (the standard error stream;
	// required).
	Prompt io.Writer
	// WaitLimit and RequestTimeout are the 5 minutes of the wait and the 10
	// seconds of a request to the issuer when zero.
	WaitLimit      time.Duration
	RequestTimeout time.Duration
}

// StepUp logs the person of the stored login for key in again and returns the
// ID token of the new login, which is stored. key is the full key of the login
// the command sent, as Credential returns it, not the key of the settings: the
// flow runs with its issuer and client ID, so a login another command stored
// since, for another client ID, is never the one that is used. sent is the ID
// token the command sent with the request the server refused as too old: it
// names the account the command acts for, whatever the file holds by now. port
// is COHIVELA_LOGIN_PORT, 0 for a port the operating system picks.
//
// The stored login must be for key (RuleNotLoggedIn otherwise, and nothing is
// contacted), and for the subject of sent, else RuleAnotherAccount. The new ID
// token must have the issuer and subject of sent, else RuleAnotherAccount, and
// an auth_time, else RuleNoAuthTime; it is then dropped and the stored login
// stays. Under the lock the file is read again: a login that is gone, or is for
// another server, issuer or client ID than key, ends as RuleNotLoggedIn with
// nothing stored, and one of another subject as RuleAnotherAccount. Otherwise
// the new login, its refresh token included (none, when the provider gave
// none), replaces the old one, whose refresh token is not revoked. The errors of
// the flow are those of Run, and of the store those of Store.Update.
func StepUp(ctx context.Context, s *Store, key Key, sent string, port int, d StepUpDeps) (string, error) {
	if s == nil || d.Clock == nil || d.Prompt == nil {
		return "", errMissingStepUpDeps
	}
	was, ok := readStored(sent)
	if !ok {
		return "", malformed(opStepUp)
	}
	started, err := s.Load(ctx, key)
	if err != nil {
		return "", err
	}
	if now, ok := readStored(started.IDToken); !ok {
		return "", malformed(opStepUp)
	} else if now.sub != was.sub || now.iss != was.iss {
		return "", ruleError(errs.Unauthenticated, opStepUp, RuleAnotherAccount, nil)
	}
	cfg := Config{Issuer: key.Issuer, ClientID: key.ClientID, ServerURL: key.ServerURL, Port: port}
	if err := cfg.validate(); err != nil {
		return "", err
	}
	flow := Deps{
		Clock: d.Clock, Random: d.Random, Transport: d.Transport, Prompt: d.Prompt,
		WaitLimit: d.WaitLimit, RequestTimeout: d.RequestTimeout,
	}
	a, err := authenticate(ctx, cfg, flow, flowOptions{
		invitation: inviteStepUp,
		params:     []oauth2.AuthCodeOption{oauth2.SetAuthURLParam("prompt", "login"), oauth2.SetAuthURLParam("max_age", "0")},
		reserved:   []string{"prompt", "max_age"},
	})
	if err != nil {
		return "", err
	}
	switch {
	case a.claims.iss != was.iss || a.claims.sub != was.sub:
		return "", ruleError(errs.Unauthenticated, opStepUp, RuleAnotherAccount, nil)
	case a.claims.authTime.IsZero():
		return "", ruleError(errs.Unauthenticated, opStepUp, RuleNoAuthTime, nil)
	}
	updated, err := s.Update(ctx, key, func(_ context.Context, cur Login) (*Tokens, error) {
		now, ok := readStored(cur.IDToken)
		switch {
		case !ok:
			return nil, malformed(opStepUp)
		case now.sub != was.sub:
			return nil, ruleError(errs.Unauthenticated, opStepUp, RuleAnotherAccount, nil)
		}
		return &Tokens{IDToken: a.idToken, RefreshToken: a.refreshToken}, nil
	})
	if err != nil {
		return "", err
	}
	return updated.IDToken, nil
}
