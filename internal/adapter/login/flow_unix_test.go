//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package login

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
)

func TestRunStoresTheLoginInTheFileOfTheStore(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	base := t.TempDir()
	store := newStoreIn(t, base)
	f.deps.Store = store
	o := f.complete()
	if o.err != nil {
		t.Fatalf("Run = %v, want a login", o.err)
	}
	got, err := store.Load(boundedContext(t), Key{ServerURL: f.cfg.ServerURL, Issuer: f.cfg.Issuer, ClientID: f.cfg.ClientID})
	if err != nil {
		t.Fatalf("Load = %v, want the login that was stored", err)
	}
	if got.ServerURL != f.cfg.ServerURL || got.Issuer != f.iss.URL() || got.ClientID != f.iss.ClientID {
		t.Error("the stored login does not carry the settings of the login")
	}
	if sub := claimOf(t, got.IDToken, "sub"); sub != o.res.Subject {
		t.Errorf("the stored token's sub = %v, want the result's %q", sub, o.res.Subject)
	}
	if got.RefreshToken == "" || f.iss.RefreshTokenState(got.RefreshToken) != httpapitest.TokenCurrent {
		t.Error("the stored login has no current refresh token")
	}
	info, err := os.Stat(filepath.Join(base, "cohivela", "login.json"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("login.json = %v, %v, want a file of mode 0600", info, err)
	}
}

func TestRunStoresNothingForARefusedLogin(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	base := t.TempDir()
	f.deps.Store = newStoreIn(t, base)
	f.iss.SetIDTokenFault(httpapitest.GrantCode, &httpapitest.IDTokenFault{Claims: map[string]any{"aud": "another-client"}})
	o, _ := f.attempt()
	wantError(t, o.err, "unauthenticated", wordIDTokenRejected)
	if _, err := os.Stat(filepath.Join(base, "cohivela")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat of the store's directory = %v, want it to be absent: a refused login writes no file", err)
	}
}

func TestRunReplacesTheLoginThatWasStored(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	store := newStoreIn(t, base)
	var subjects []string
	for _, sub := range []string{"first-person", "second-person"} {
		f := newFixture(t)
		f.deps.Store = store
		f.cfg.ServerURL = "https://cohivela.example"
		f.iss.Configure(func(b *httpapitest.Behavior) { b.Subject = sub })
		o := f.complete()
		if o.err != nil {
			t.Fatalf("Run = %v, want a login", o.err)
		}
		got, err := store.Load(boundedContext(t), Key{ServerURL: f.cfg.ServerURL})
		if err != nil {
			t.Fatalf("Load = %v", err)
		}
		subjects = append(subjects, claimOf(t, got.IDToken, "sub").(string))
	}
	if subjects[0] != "first-person" || subjects[1] != "second-person" {
		t.Errorf("stored subjects = %v, want each login to replace the one before", subjects)
	}
}
