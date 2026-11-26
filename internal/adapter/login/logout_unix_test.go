//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package login

// Logout (09 §9.6, Stored login: logout): the file is removed first, then the
// refresh token is revoked at the provider (RFC 7009), and a failed revocation
// is said in the result and never undoes the removal.

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// logout runs Logout with the store of the fixture and a clock-less deps: the
// command needs none.
func (sf *sessionFixture) logout(d SessionDeps) (LogoutResult, error) {
	return Logout(boundedContext(sf.t), sf.store, d)
}

func (sf *sessionFixture) loginFile() string { return filepath.Join(sf.base, "cohivela", fileName) }

func (sf *sessionFixture) requireLoginGone() {
	sf.t.Helper()
	if _, err := os.Lstat(sf.loginFile()); !os.IsNotExist(err) {
		sf.t.Errorf("Lstat of login.json = %v, want it removed", err)
	}
	if _, err := sf.store.Load(boundedContext(sf.t), sf.key); ruleOf(err) != RuleNotLoggedIn {
		sf.t.Errorf("Load after the logout = %v, want not_logged_in", err)
	}
}

func TestLogoutRemovesTheLoginThenRevokesTheRefreshToken(t *testing.T) {
	t.Parallel()
	sf := newSession(t, epoch)
	d, rec := sf.deps()
	var goneAtRevocation, revocations atomic.Int32
	d.Transport = hookTransport{rt: rec, before: func(req *http.Request) {
		if isRevokePost(req) {
			revocations.Add(1)
			if _, err := os.Lstat(sf.loginFile()); os.IsNotExist(err) {
				goneAtRevocation.Add(1)
			}
		}
	}}
	res, err := sf.logout(d)
	if err != nil {
		t.Fatalf("Logout = %v", err)
	}
	if want := (LogoutResult{Removed: true, Revocation: RevocationRevoked}); res != want {
		t.Errorf("Logout = %+v, want %+v", res, want)
	}
	if revocations.Load() != 1 || goneAtRevocation.Load() != 1 {
		t.Errorf("revocations = %d, of which %d after the removal; want 1 and 1: deleting comes first", revocations.Load(), goneAtRevocation.Load())
	}
	sf.requireLoginGone()
	revokes := sf.iss.RevokeRequests()
	if len(revokes) != 1 {
		t.Fatalf("revocation requests = %d, want 1", len(revokes))
	}
	if want := []string{"client_id", "token", "token_type_hint"}; !slices.Equal(revokes[0].Params, want) {
		t.Errorf("parameters = %v, want %v (RFC 7009, a public client)", revokes[0].Params, want)
	}
	if revokes[0].Hint != "refresh_token" || revokes[0].ClientID != sf.iss.ClientID || revokes[0].Outcome != "ok" {
		t.Errorf("the request = %+v", revokes[0])
	}
	if state := sf.iss.RefreshTokenState(sf.login.RefreshToken); state != httpapitest.TokenRevoked {
		t.Errorf("the refresh token is %s at the provider, want %s", state, httpapitest.TokenRevoked)
	}
	want := []string{"GET " + sf.host() + httpapitest.DiscoveryPath, "POST " + sf.host() + httpapitest.RevokePath}
	if reqs := rec.requests(); !slices.Equal(reqs, want) {
		t.Errorf("requests = %v, want %v: the discovery document and the revocation only", reqs, want)
	}
	if sf.iss.JWKSHits() != 1 || sf.iss.TokenHits() != 1 {
		t.Errorf("key set hits %d and token hits %d, want the login's one each", sf.iss.JWKSHits(), sf.iss.TokenHits())
	}
	requireNoSecret(t, nil, []string{fmt.Sprintf("%v %+v %#v %s", res, res, res, res.Revocation)}, sf.secrets()...)
	// The directory and the lock stay; nothing else is left.
	entries, err := os.ReadDir(filepath.Join(sf.base, "cohivela"))
	if err != nil || len(entries) != 1 || entries[0].Name() != lockName {
		t.Errorf("the directory holds %v (%v), want only the lock file", entries, err)
	}
	// A second logout finds nothing, and sends nothing.
	d2, rec2 := sf.deps()
	if res, err := sf.logout(d2); err != nil || res != (LogoutResult{Revocation: RevocationNone}) || len(rec2.requests()) != 0 {
		t.Errorf("second Logout = %+v, %v with requests %v, want nothing removed and nothing sent", res, err, rec2.requests())
	}
}

func TestLogoutWithoutALoginSucceedsAndSendsNothing(t *testing.T) {
	t.Parallel()
	t.Run("no directory", func(t *testing.T) {
		t.Parallel()
		iss := httpapitest.NewIssuer(t)
		base := t.TempDir()
		rec := &recordingTransport{rt: iss.Transport()}
		res, err := Logout(boundedContext(t), newStoreIn(t, base), SessionDeps{Transport: rec})
		if err != nil || res != (LogoutResult{Removed: false, Revocation: RevocationNone}) {
			t.Errorf("Logout = %+v, %v, want nothing removed and no revocation", res, err)
		}
		if reqs := rec.requests(); len(reqs) != 0 {
			t.Errorf("requests = %v, want none", reqs)
		}
		if entries, err := os.ReadDir(base); err != nil || len(entries) != 0 {
			t.Errorf("the configuration directory holds %v (%v), want nothing created", entries, err)
		}
	})
	t.Run("a directory without a login file", func(t *testing.T) {
		t.Parallel()
		sf := newSession(t, epoch)
		must(t, os.Remove(sf.loginFile()))
		d, rec := sf.deps()
		before := snapshot(t, sf.base)
		res, err := sf.logout(d)
		if err != nil || res != (LogoutResult{Removed: false, Revocation: RevocationNone}) || len(rec.requests()) != 0 {
			t.Errorf("Logout = %+v, %v with requests %v, want nothing removed and nothing sent", res, err, rec.requests())
		}
		requireUnchanged(t, sf.base, before)
	})
}

func TestLogoutOfALoginWithoutARefreshTokenRevokesNothingAndSendsNothing(t *testing.T) {
	t.Parallel()
	sf := newSession(t, epoch, func(f *fixture) {
		f.iss.Configure(func(b *httpapitest.Behavior) { b.NoRefreshToken = true })
	})
	d, rec := sf.deps()
	res, err := sf.logout(d)
	if err != nil || res != (LogoutResult{Removed: true, Revocation: RevocationNone}) {
		t.Errorf("Logout = %+v, %v, want the login removed with revocation none", res, err)
	}
	if reqs := rec.requests(); len(reqs) != 0 {
		t.Errorf("requests = %v, want none: there is no refresh token to revoke", reqs)
	}
	sf.requireLoginGone()
}

func TestLogoutAtAProviderWithoutARevocationEndpointSaysNotSupported(t *testing.T) {
	t.Parallel()
	sf := newSession(t, epoch)
	sf.iss.SetDiscovery(func(doc map[string]any) { delete(doc, "revocation_endpoint") })
	d, rec := sf.deps()
	res, err := sf.logout(d)
	if err != nil || res != (LogoutResult{Removed: true, Revocation: RevocationNotSupported}) {
		t.Errorf("Logout = %+v, %v, want the login removed with revocation not_supported", res, err)
	}
	if want := []string{"GET " + sf.host() + httpapitest.DiscoveryPath}; !slices.Equal(rec.requests(), want) {
		t.Errorf("requests = %v, want %v", rec.requests(), want)
	}
	sf.requireLoginGone()
}

func TestLogoutRemovesTheLoginWhateverBecomesOfTheRevocation(t *testing.T) {
	t.Parallel()
	html := func(status int) http.Handler {
		return bytesAnswer(status, "text/html", []byte("<html>"+canaryDescription+"</html>"))
	}
	tests := []struct {
		name      string
		path      string
		handler   func(sf *sessionFixture) http.Handler
		discovery func(doc map[string]any)
		transport func(rt http.RoundTripper) http.RoundTripper
	}{
		{name: "a revocation endpoint that answers unsupported_token_type", path: httpapitest.RevokePath, handler: func(*sessionFixture) http.Handler {
			return httpapitest.OAuthError(400, "unsupported_token_type", canaryDescription)
		}},
		{name: "a revocation endpoint that answers invalid_client", path: httpapitest.RevokePath, handler: func(*sessionFixture) http.Handler {
			return httpapitest.OAuthError(401, "invalid_client", canaryDescription)
		}},
		{name: "a revocation endpoint that answers 500 with a page", path: httpapitest.RevokePath, handler: func(*sessionFixture) http.Handler { return html(500) }},
		{name: "a revocation endpoint that answers 204", path: httpapitest.RevokePath, handler: func(*sessionFixture) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
		}},
		{name: "a revocation endpoint that redirects", path: httpapitest.RevokePath, handler: func(sf *sessionFixture) http.Handler {
			return http.RedirectHandler(sf.iss.URL()+httpapitest.TokenPath, http.StatusFound)
		}},
		{name: "a revocation endpoint that never answers", path: httpapitest.RevokePath, handler: func(sf *sessionFixture) http.Handler { return sf.iss.Stall() }},
		{name: "a revocation answer over a mebibyte", path: httpapitest.RevokePath, handler: func(*sessionFixture) http.Handler { return httpapitest.OversizeBody(maxAnswerBytes + 1) }},
		{name: "a network that fails at the revocation only", transport: func(rt http.RoundTripper) http.RoundTripper {
			return failTransport{rt: rt, match: isRevokePost}
		}},
		{name: "a network that answers nothing at all", transport: func(rt http.RoundTripper) http.RoundTripper {
			return failTransport{rt: rt, match: func(*http.Request) bool { return true }}
		}},
		{name: "a discovery document answered 500", path: httpapitest.DiscoveryPath, handler: func(*sessionFixture) http.Handler { return html(500) }},
		{name: "a discovery document that never answers", path: httpapitest.DiscoveryPath, handler: func(sf *sessionFixture) http.Handler { return sf.iss.Stall() }},
		{name: "a discovery document of another issuer", discovery: func(d map[string]any) { d["issuer"] = "https://another.example" }},
		{name: "a discovery document with an http revocation endpoint", discovery: httpapitest.HTTPEndpoint("revocation_endpoint")},
		{name: "a discovery document that is not usable", discovery: func(d map[string]any) { d["jwks_uri"] = 7 }},
	}
	for _, tt := range tests {
		t.Run(tt.name+" is failed", func(t *testing.T) {
			t.Parallel()
			sf := newSession(t, epoch)
			if tt.handler != nil {
				sf.iss.Override(tt.path, tt.handler(sf))
			}
			if tt.discovery != nil {
				sf.iss.SetDiscovery(tt.discovery)
			}
			d, _ := sf.deps()
			d.RequestTimeout = 150 * time.Millisecond
			if tt.transport != nil {
				d.Transport = tt.transport(d.Transport)
			}
			res, err := sf.logout(d)
			if err != nil || res != (LogoutResult{Removed: true, Revocation: RevocationFailed}) {
				t.Errorf("Logout = %+v, %v, want the login removed with revocation failed and no error", res, err)
			}
			sf.requireLoginGone()
			requireNoSecret(t, err, []string{fmt.Sprintf("%v %+v", res, res)}, sf.secrets()...)
			if state := sf.iss.RefreshTokenState(sf.login.RefreshToken); state != httpapitest.TokenCurrent {
				t.Errorf("the refresh token is %s at the provider, want %s: nothing revoked it", state, httpapitest.TokenCurrent)
			}
		})
	}
}

func TestLogoutRemovesAFileItCannotReadAndSaysTheRevocationFailed(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		make func(t testing.TB, sf *sessionFixture)
	}{
		{"a file that is not the document", func(t testing.TB, sf *sessionFixture) { writeFile(t, sf.loginFile(), "{", 0o600) }},
		{"a file that is not private", func(t testing.TB, sf *sessionFixture) { must(t, os.Chmod(sf.loginFile(), 0o644)) }},
		{"a symbolic link", func(t testing.TB, sf *sessionFixture) {
			target := filepath.Join(t.TempDir(), "elsewhere.json")
			writeFile(t, target, "kept", 0o600)
			must(t, os.Remove(sf.loginFile()))
			must(t, os.Symlink(target, sf.loginFile()))
		}},
		{"a login for an issuer that is not https", func(t testing.TB, sf *sessionFixture) {
			l := sf.login
			l.Issuer = "http://" + sf.host()
			sf.replace(l)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sf := newSession(t, epoch)
			tt.make(t, sf)
			d, rec := sf.deps()
			res, err := sf.logout(d)
			if err != nil || res != (LogoutResult{Removed: true, Revocation: RevocationFailed}) {
				t.Errorf("Logout = %+v, %v, want the file removed with revocation failed", res, err)
			}
			if _, err := os.Lstat(sf.loginFile()); !os.IsNotExist(err) {
				t.Errorf("Lstat of login.json = %v, want it removed", err)
			}
			if reqs := rec.requests(); len(reqs) != 0 {
				t.Errorf("requests = %v, want none: an unreadable file's token is never read or sent", reqs)
			}
			if sf.iss.RevokeHits() != 0 {
				t.Error("the revocation endpoint was contacted")
			}
		})
	}
}

func TestLogoutEndsWithTheErrorOfTheStoreAndRevokesNothing(t *testing.T) {
	t.Parallel()
	t.Run("a directory that is not private", func(t *testing.T) {
		t.Parallel()
		sf := newSession(t, epoch)
		must(t, os.Chmod(filepath.Join(sf.base, "cohivela"), 0o755))
		d, rec := sf.deps()
		before := snapshot(t, sf.base)
		res, err := sf.logout(d)
		wantFailure(t, err, errs.Invalid, RuleLoginFileUnsafe, sf.secrets()...)
		if res != (LogoutResult{}) || len(rec.requests()) != 0 {
			t.Errorf("Logout = %+v with requests %v, want the zero result and nothing sent", res, rec.requests())
		}
		requireUnchanged(t, sf.base, before)
	})
	t.Run("a context that has ended", func(t *testing.T) {
		t.Parallel()
		sf := newSession(t, epoch)
		d, rec := sf.deps()
		ctx, cancel := context.WithCancel(boundedContext(t))
		cancel()
		before := snapshot(t, sf.base)
		res, err := Logout(ctx, sf.store, d)
		wantFailure(t, err, errs.Unavailable, RuleCanceled, sf.secrets()...)
		if res != (LogoutResult{}) || len(rec.requests()) != 0 {
			t.Errorf("Logout = %+v with requests %v, want the zero result and nothing sent", res, rec.requests())
		}
		requireUnchanged(t, sf.base, before)
	})
	t.Run("a missing store", func(t *testing.T) {
		t.Parallel()
		if _, err := Logout(boundedContext(t), nil, SessionDeps{}); err == nil {
			t.Error("Logout without a store succeeded")
		}
	})
}

func TestLogoutThatIsInterruptedAtTheProviderStillRemovedTheLogin(t *testing.T) {
	t.Parallel()
	sf := newSession(t, epoch)
	d, rec := sf.deps()
	gate := newGate(rec)
	gate.match = isRevokePost
	d.Transport = gate
	ctx, cancel := context.WithCancel(boundedContext(t))
	defer cancel()
	var (
		res LogoutResult
		err error
		wg  sync.WaitGroup
	)
	wg.Go(func() { res, err = Logout(ctx, sf.store, d) })
	waitFor(t, gate.arrived, "the revocation request")
	cancel() // Ctrl-C while the provider is asked
	wg.Wait()
	if err != nil || res != (LogoutResult{Removed: true, Revocation: RevocationFailed}) {
		t.Errorf("Logout = %+v, %v, want the login removed and the revocation failed: the removal is not undone", res, err)
	}
	sf.requireLoginGone()
}

// TestOnlyALogoutContactsTheRevocationHost puts the revocation endpoint on a
// host of its own: a login and a renewal never contact it, and a logout does.
func TestOnlyALogoutContactsTheRevocationHost(t *testing.T) {
	t.Parallel()
	// Each subtest has a server of its own for the revocation endpoint, so another
	// host:port, and counts only its own requests.
	withRevocationHost := func(t *testing.T) (revocation *httpapitest.Issuer, redirect func(doc map[string]any)) {
		revocation = httpapitest.NewIssuer(t)
		return revocation, func(doc map[string]any) { doc["revocation_endpoint"] = revocation.URL() + httpapitest.RevokePath }
	}

	t.Run("a login and a renewal contact the issuer's hosts only", func(t *testing.T) {
		t.Parallel()
		revocation, redirectRevocation := withRevocationHost(t)
		sf := newSession(t, epoch, func(f *fixture) { f.iss.SetDiscovery(redirectRevocation) })
		if hosts := sf.rec.hosts(); !slices.Equal(hosts, []string{sf.host()}) {
			t.Errorf("hosts of the login = %v, want the issuer's only", hosts)
		}
		sf.at(10 * time.Second)
		d, rec := sf.deps()
		if _, err := sf.credential(d); err != nil {
			t.Fatalf("Credential = %v", err)
		}
		if hosts := rec.hosts(); !slices.Equal(hosts, []string{sf.host()}) {
			t.Errorf("hosts of the renewal = %v, want the issuer's only", hosts)
		}
		if revocation.RevokeHits() != 0 || revocation.DiscoveryHits() != 0 {
			t.Errorf("the revocation host got %d revocation and %d discovery requests, want none", revocation.RevokeHits(), revocation.DiscoveryHits())
		}
	})
	t.Run("a logout contacts the revocation host as well", func(t *testing.T) {
		t.Parallel()
		revocation, redirectRevocation := withRevocationHost(t)
		revHost := strings.TrimPrefix(revocation.URL(), "https://")
		sf := newSession(t, epoch, func(f *fixture) { f.iss.SetDiscovery(redirectRevocation) })
		d, rec := sf.deps()
		res, err := sf.logout(d)
		if err != nil || res != (LogoutResult{Removed: true, Revocation: RevocationRevoked}) {
			t.Fatalf("Logout = %+v, %v, want the token revoked", res, err)
		}
		want := []string{"GET " + sf.host() + httpapitest.DiscoveryPath, "POST " + revHost + httpapitest.RevokePath}
		if reqs := rec.requests(); !slices.Equal(reqs, want) {
			t.Errorf("requests = %v, want %v", reqs, want)
		}
		if revocation.RevokeHits() != 1 || sf.iss.RevokeHits() != 0 {
			t.Errorf("revocation hits: the endpoint's host %d, the issuer %d; want 1 and 0", revocation.RevokeHits(), sf.iss.RevokeHits())
		}
	})
	t.Run("the discovery of a login leaves the revocation host out of the egress", func(t *testing.T) {
		t.Parallel()
		_, redirectRevocation := withRevocationHost(t)
		sf := newSession(t, epoch, func(f *fixture) { f.iss.SetDiscovery(redirectRevocation) })
		eg := newEgress(sf.iss.Transport(), sf.iss.URL())
		p, err := discover(boundedContext(t), newClient(eg, 2*time.Second), eg, sf.iss.URL())
		if err != nil {
			t.Fatalf("discover = %v", err)
		}
		req, err := http.NewRequest(http.MethodPost, p.revocationEndpoint, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := eg.admit(req); err != errEgressHost {
			t.Errorf("admit of the revocation endpoint after discovery = %v, want %v", err, errEgressHost)
		}
		eg.allow(p.revocationEndpoint)
		if err := eg.admit(req); err != nil {
			t.Errorf("admit after allow = %v, want none", err)
		}
	})
}
