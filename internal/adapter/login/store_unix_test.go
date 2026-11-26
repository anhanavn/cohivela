//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package login

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

func testCtx(t testing.TB) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// newStoreIn opens a store in base, the test's own directory (t.TempDir).
func newStoreIn(t testing.TB, base string) *Store {
	t.Helper()
	s, err := Open(base)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s
}

// seeded returns a store whose directory holds testLogin and the lock file.
func seeded(t testing.TB) *Store {
	t.Helper()
	s := newStoreIn(t, t.TempDir())
	if err := s.Save(testCtx(t), testLogin()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	return s
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func writeFile(t testing.TB, path, content string, mode fs.FileMode) {
	t.Helper()
	must(t, os.WriteFile(path, []byte(content), mode))
	must(t, os.Chmod(path, mode)) // the umask may have taken bits away
}

// foreign makes the files of those names look owned by another user, which is
// the injected UID check: the tests need no root and no chown.
func foreign(names ...string) func(fs.FileInfo) (uint32, bool) {
	return func(info fs.FileInfo) (uint32, bool) {
		uid, ok := statOwner(info)
		for _, n := range names {
			if info.Name() == n {
				uid++
			}
		}
		return uid, ok
	}
}

// snapshot describes everything under root without following a link and
// without reading a FIFO: type and mode, content or link target.
func snapshot(t testing.TB, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	must(t, filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			out[rel] = "link to " + target
		case info.Mode().IsRegular():
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			out[rel] = info.Mode().String() + " " + string(b)
		default:
			out[rel] = info.Mode().String()
		}
		return nil
	}))
	return out
}

func requireUnchanged(t testing.TB, root string, before map[string]string) {
	t.Helper()
	if after := snapshot(t, root); !maps.Equal(before, after) {
		t.Errorf("the files changed:\n before %v\n after  %v", before, after)
	}
}

// requireRefusal checks the kind and the rule of err and that it shows nothing
// of the login or of where it is kept.
func requireRefusal(t testing.TB, s *Store, err error, kind errs.Kind, rule string) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want %s with rule %s", kind, rule)
	}
	if got := errs.KindOf(err); got != kind {
		t.Errorf("kind = %q, want %q (%v)", got, kind, err)
	}
	if got := ruleOf(err); got != rule {
		t.Errorf("rule = %q, want %q (%v)", got, rule, err)
	}
	if errors.Is(err, ErrNotLoggedIn) != (rule == RuleNotLoggedIn) {
		t.Errorf("errors.Is(err, ErrNotLoggedIn) = %v for rule %s", !(rule == RuleNotLoggedIn), rule)
	}
	requireNoLeak(t, err, s.dir, filepath.Dir(s.dir))
}

// padded returns a login whose document is exactly size bytes long, by the
// length of its refresh token.
func padded(t testing.TB, size int) Login {
	t.Helper()
	docLen := func(l Login) int {
		b, err := json.Marshal(fileDoc{Schema: SchemaV1, ServerURL: l.ServerURL, Issuer: l.Issuer, ClientID: l.ClientID, IDToken: l.IDToken, RefreshToken: l.RefreshToken})
		must(t, err)
		return len(b) + 1 // the newline
	}
	l := testLogin()
	l.RefreshToken = "x"
	l.RefreshToken = strings.Repeat("r", 1+size-docLen(l))
	if got := docLen(l); got != size {
		t.Fatalf("padded document is %d bytes, want %d", got, size)
	}
	return l
}

func renewTo(tk Tokens, calls *atomic.Int32) func(context.Context, Login) (*Tokens, error) {
	return func(context.Context, Login) (*Tokens, error) {
		calls.Add(1)
		return &tk, nil
	}
}

func TestSaveThenLoadRoundTrips(t *testing.T) {
	t.Parallel()
	noRefresh := testLogin()
	noRefresh.RefreshToken = ""
	for name, l := range map[string]Login{"with a refresh token": testLogin(), "without a refresh token": noRefresh} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newStoreIn(t, t.TempDir())
			must(t, s.Save(testCtx(t), l))
			got, err := s.Load(testCtx(t), l.Key())
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got != l {
				t.Error("the login read differs from the login saved")
			}
		})
	}
}

func TestSaveWritesTheDocumentOfThePage(t *testing.T) {
	t.Parallel()
	s := seeded(t)
	got, err := os.ReadFile(s.path(fileName))
	must(t, err)
	want := `{"schema":"cohivela.login-file.v1","server_url":"https://cohivela.example","issuer":"https://issuer.example","client_id":"cohivela-cli","id_token":"` + canaryID + `","refresh_token":"` + canaryRefresh + `"}` + "\n"
	if string(got) != want {
		t.Errorf("login.json = %s, want %s", got, want)
	}
}

func TestSaveCreatesTheDirectoryAndTheFilesPrivately(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	s := newStoreIn(t, filepath.Join(base, "a", "b")) // two missing parents
	must(t, s.Save(testCtx(t), testLogin()))
	for path, want := range map[string]fs.FileMode{
		filepath.Join(base, "a"):      0o700,
		filepath.Join(base, "a", "b"): 0o700,
		s.dir:                         0o700,
		s.path(fileName):              0o600,
		s.path(lockName):              0o600,
	} {
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatalf("Lstat: %v", err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("mode of %s = %o, want %o", strings.TrimPrefix(path, base), got, want)
		}
	}
	entries, err := os.ReadDir(s.dir)
	must(t, err)
	var names []string
	for _, e := range entries { // in order of name
		names = append(names, e.Name())
	}
	if strings.Join(names, " ") != fileName+" "+lockName {
		t.Errorf("the directory holds %v, want only the login and its lock", names)
	}
}

func TestSaveReplacesTheLoginOfAnotherServerIssuerAndClient(t *testing.T) {
	t.Parallel()
	s := seeded(t)
	other := Login{ServerURL: "https://other.example", Issuer: "https://other-issuer.example", ClientID: "other-client", IDToken: "other-id-token"}
	must(t, s.Save(testCtx(t), other))
	_, err := s.Load(testCtx(t), testKey())
	requireRefusal(t, s, err, errs.Unauthenticated, RuleNotLoggedIn)
	got, err := s.Load(testCtx(t), other.Key())
	if err != nil || got != other {
		t.Errorf("Load of the new login = %v, %v; want the login saved", got == other, err)
	}
}

func TestSaveRewritesTheFileInOneRenameNotInPlace(t *testing.T) {
	t.Parallel()
	s := seeded(t)
	old, err := os.Open(s.path(fileName)) // a reader that is in the middle of the old file
	must(t, err)
	defer old.Close()
	next := testLogin()
	next.IDToken = "next-id-token"
	must(t, s.Save(testCtx(t), next))
	oldDoc := make([]byte, 4096)
	n, err := old.Read(oldDoc)
	must(t, err)
	if !strings.Contains(string(oldDoc[:n]), canaryID) || strings.Contains(string(oldDoc[:n]), "next-id-token") {
		t.Errorf("the open old file changed under its reader: %q", oldDoc[:n])
	}
	got, err := s.Load(testCtx(t), testKey())
	must(t, err)
	if got.IDToken != "next-id-token" {
		t.Error("Load does not return the new login")
	}
}

func TestSaveRefusesALoginThatIsNotTheDocumentAndWritesNothing(t *testing.T) {
	t.Parallel()
	s := seeded(t)
	before := snapshot(t, filepath.Dir(s.dir))
	bad := testLogin()
	bad.IDToken = "has a space"
	requireRefusal(t, s, s.Save(testCtx(t), bad), errs.Invalid, RuleLoginFileMalformed)
	requireUnchanged(t, filepath.Dir(s.dir), before)
}

func TestTheDocumentIsAtMostSixtyFourKiBytesWhenWritten(t *testing.T) {
	t.Parallel()
	s := newStoreIn(t, t.TempDir())
	must(t, s.Save(testCtx(t), padded(t, maxFileBytes)))
	info, err := os.Stat(s.path(fileName))
	must(t, err)
	if info.Size() != maxFileBytes {
		t.Errorf("size = %d, want %d", info.Size(), maxFileBytes)
	}
	before := snapshot(t, filepath.Dir(s.dir))
	requireRefusal(t, s, s.Save(testCtx(t), padded(t, maxFileBytes+1)), errs.Invalid, RuleLoginFileMalformed)
	requireUnchanged(t, filepath.Dir(s.dir), before)
}

func TestLoadReadsAFileOfExactlySixtyFourKiBytes(t *testing.T) {
	t.Parallel()
	s := newStoreIn(t, t.TempDir())
	l := padded(t, maxFileBytes)
	must(t, s.Save(testCtx(t), l))
	if got, err := s.Load(testCtx(t), l.Key()); err != nil || got != l {
		t.Fatalf("Load at the limit = %v, %v", got == l, err)
	}
}

func TestLoadAcceptsEveryOwnerOnlyMode(t *testing.T) {
	t.Parallel()
	for _, mode := range []fs.FileMode{0o400, 0o600, 0o700} {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			s := seeded(t)
			must(t, os.Chmod(s.path(fileName), mode))
			if _, err := s.Load(testCtx(t), testKey()); err != nil {
				t.Fatalf("Load: %v", err)
			}
		})
	}
}

func TestOpenKeepsTheLoginInACohivelaDirectoryOfTheConfigurationDirectory(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	s := newStoreIn(t, base)
	if want := filepath.Join(base, "cohivela"); s.dir != want {
		t.Errorf("directory = %s, want %s", s.dir, want)
	}
	if s.lockTimeout != 30*time.Second {
		t.Errorf("lock timeout = %v, want the 30 seconds of 09 §9.6", s.lockTimeout)
	}
	if uid, ok := statOwnerOf(t, base); !ok || uid != s.uid {
		t.Error("the expected owner is not the user of the process")
	}
	if _, err := os.Lstat(s.dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open created the directory: %v", err)
	}
}

func statOwnerOf(t testing.TB, path string) (uint32, bool) {
	t.Helper()
	info, err := os.Lstat(path)
	must(t, err)
	return statOwner(info)
}

func TestOpenRefusesAConfigurationDirectoryItCannotUse(t *testing.T) {
	t.Parallel()
	for name, dir := range map[string]string{"empty (os.UserConfigDir failed)": "", "relative": "config/here"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, err := Open(dir)
			if s != nil || errs.KindOf(err) != errs.Invalid || ruleOf(err) != RuleNoConfigDirectory {
				t.Fatalf("Open = %v, %v; want invalid with rule %s", s, err, RuleNoConfigDirectory)
			}
		})
	}
}

// stateCase builds a state the store must refuse, from a seeded store.
type stateCase struct {
	name  string
	setup func(t testing.TB, s *Store)
}

func parent(s *Store) string { return filepath.Dir(s.dir) }

func dirCases() []stateCase {
	return []stateCase{
		{"the directory is a symbolic link to a directory with a valid login", func(t testing.TB, s *Store) {
			real := filepath.Join(parent(s), "real")
			must(t, os.Rename(s.dir, real))
			must(t, os.Symlink(real, s.dir))
		}},
		{"the directory is a dangling symbolic link", func(t testing.TB, s *Store) {
			must(t, os.RemoveAll(s.dir))
			must(t, os.Symlink(filepath.Join(parent(s), "missing"), s.dir))
		}},
		{"the directory is a regular file", func(t testing.TB, s *Store) {
			must(t, os.RemoveAll(s.dir))
			writeFile(t, s.dir, "x", 0o600)
		}},
		{"the directory has group permissions", func(t testing.TB, s *Store) { must(t, os.Chmod(s.dir, 0o750)) }},
		{"the directory has other permissions", func(t testing.TB, s *Store) { must(t, os.Chmod(s.dir, 0o705)) }},
		{"the directory belongs to another user", func(_ testing.TB, s *Store) { s.ownerOf = foreign(dirName) }},
	}
}

func fileCases() []stateCase {
	return []stateCase{
		{"the file is a symbolic link to a valid login", func(t testing.TB, s *Store) {
			elsewhere := filepath.Join(parent(s), "elsewhere.json")
			doc, err := os.ReadFile(s.path(fileName))
			must(t, err)
			writeFile(t, elsewhere, string(doc), 0o600)
			must(t, os.Remove(s.path(fileName)))
			must(t, os.Symlink(elsewhere, s.path(fileName)))
		}},
		{"the file is a dangling symbolic link", func(t testing.TB, s *Store) {
			must(t, os.Remove(s.path(fileName)))
			must(t, os.Symlink(filepath.Join(parent(s), "missing"), s.path(fileName)))
		}},
		{"the file is readable by the group", func(t testing.TB, s *Store) { must(t, os.Chmod(s.path(fileName), 0o640)) }},
		{"the file is writable by the group", func(t testing.TB, s *Store) { must(t, os.Chmod(s.path(fileName), 0o620)) }},
		{"the file is readable by others", func(t testing.TB, s *Store) { must(t, os.Chmod(s.path(fileName), 0o604)) }},
		{"the file is readable by everyone", func(t testing.TB, s *Store) { must(t, os.Chmod(s.path(fileName), 0o644)) }},
		{"the file belongs to another user", func(_ testing.TB, s *Store) { s.ownerOf = foreign(fileName) }},
		{"the file is a FIFO", func(t testing.TB, s *Store) {
			must(t, os.Remove(s.path(fileName)))
			must(t, syscall.Mkfifo(s.path(fileName), 0o600))
		}},
		{"the file is a directory", func(t testing.TB, s *Store) {
			must(t, os.Remove(s.path(fileName)))
			must(t, os.Mkdir(s.path(fileName), 0o700))
		}},
		{"the file is one byte over 64 KiB", func(t testing.TB, s *Store) {
			doc, err := encode("login.Save", padded(t, maxFileBytes))
			must(t, err)
			writeFile(t, s.path(fileName), string(doc)+" ", 0o600) // a valid document, then one space
		}},
	}
}

func lockCases() []stateCase {
	return []stateCase{
		{"the lock is a symbolic link to a private file", func(t testing.TB, s *Store) {
			elsewhere := filepath.Join(parent(s), "elsewhere.lock")
			writeFile(t, elsewhere, "", 0o600)
			must(t, os.Remove(s.path(lockName)))
			must(t, os.Symlink(elsewhere, s.path(lockName)))
		}},
		{"the lock is a dangling symbolic link", func(t testing.TB, s *Store) {
			must(t, os.Remove(s.path(lockName)))
			must(t, os.Symlink(filepath.Join(parent(s), "missing.lock"), s.path(lockName)))
		}},
		{"the lock is readable by the group", func(t testing.TB, s *Store) { must(t, os.Chmod(s.path(lockName), 0o640)) }},
		{"the lock is readable by others", func(t testing.TB, s *Store) { must(t, os.Chmod(s.path(lockName), 0o604)) }},
		{"the lock belongs to another user", func(_ testing.TB, s *Store) { s.ownerOf = foreign(lockName) }},
		{"the lock is a FIFO", func(t testing.TB, s *Store) {
			must(t, os.Remove(s.path(lockName)))
			must(t, syscall.Mkfifo(s.path(lockName), 0o600))
		}},
	}
}

// operations are what a command does with the store; each reports whether the
// function of a renewal ran, which stands for "a request was sent".
type operation struct {
	name string
	run  func(ctx context.Context, s *Store, renewed *atomic.Int32) error
}

var (
	loadOp = operation{"Load", func(ctx context.Context, s *Store, _ *atomic.Int32) error {
		_, err := s.Load(ctx, testKey())
		return err
	}}
	updateOp = operation{"Update", func(ctx context.Context, s *Store, renewed *atomic.Int32) error {
		_, err := s.Update(ctx, testKey(), renewTo(Tokens{IDToken: "next-id-token"}, renewed))
		return err
	}}
	saveOp = operation{"Save", func(ctx context.Context, s *Store, _ *atomic.Int32) error {
		return s.Save(ctx, testLogin())
	}}
	deleteOp = operation{"Delete", func(ctx context.Context, s *Store, _ *atomic.Int32) error {
		_, err := s.Delete(ctx)
		return err
	}}
)

func TestUnsafeStateIsRefusedAndNothingIsChanged(t *testing.T) {
	t.Parallel()
	groups := []struct {
		name  string
		cases []stateCase
		ops   []operation
	}{
		{"directory", dirCases(), []operation{loadOp, updateOp, saveOp, deleteOp}},
		{"file", fileCases(), []operation{loadOp, updateOp, saveOp}},
		{"lock", lockCases(), []operation{updateOp, saveOp, deleteOp}},
	}
	for _, g := range groups {
		for _, c := range g.cases {
			for _, op := range g.ops {
				t.Run(g.name+"/"+c.name+"/"+op.name, func(t *testing.T) {
					t.Parallel()
					s := seeded(t)
					c.setup(t, s)
					before := snapshot(t, parent(s))
					var renewed atomic.Int32
					err := op.run(testCtx(t), s, &renewed)
					requireRefusal(t, s, err, errs.Invalid, RuleLoginFileUnsafe)
					if renewed.Load() != 0 {
						t.Error("the renewal ran: a request would have been sent")
					}
					requireUnchanged(t, parent(s), before)
				})
			}
		}
	}
}

func TestMalformedFileIsRefusedAndNothingIsChanged(t *testing.T) {
	t.Parallel()
	const head = `{"schema":"cohivela.login-file.v1","server_url":"https://cohivela.example","issuer":"https://issuer.example","client_id":"cohivela-cli","id_token":"` + canaryID + `"`
	tests := []struct {
		name string
		doc  string
	}{
		{"truncated in the middle of a token", head[:len(head)-10]},
		{"truncated after the last member", head},
		{"empty", ""},
		{"another schema", strings.Replace(head, "login-file.v1", "login-file.v9", 1) + `,"refresh_token":"` + canaryRefresh + `"}`},
		{"a token of the wrong type", strings.Replace(head, `"`+canaryID+`"`, `[`+canaryID+`]`, 1) + `}`},
		{"not JSON", canaryID + canaryRefresh},
	}
	for _, tt := range tests {
		for _, op := range []operation{loadOp, updateOp} {
			t.Run(tt.name+"/"+op.name, func(t *testing.T) {
				t.Parallel()
				s := seeded(t)
				writeFile(t, s.path(fileName), tt.doc, 0o600)
				before := snapshot(t, parent(s))
				var renewed atomic.Int32
				err := op.run(testCtx(t), s, &renewed)
				requireRefusal(t, s, err, errs.Invalid, RuleLoginFileMalformed)
				if renewed.Load() != 0 {
					t.Error("the renewal ran: a request would have been sent")
				}
				requireUnchanged(t, parent(s), before)
			})
		}
	}
}

func TestSaveReplacesASafeFileThatIsNotTheDocument(t *testing.T) {
	t.Parallel()
	s := seeded(t)
	writeFile(t, s.path(fileName), "garbage "+canaryID, 0o600)
	must(t, s.Save(testCtx(t), testLogin()))
	if _, err := s.Load(testCtx(t), testKey()); err != nil {
		t.Fatalf("Load after Save: %v", err)
	}
}

func TestLoadIsNotLoggedInWithoutAFileOrForAnotherServerIssuerOrClient(t *testing.T) {
	t.Parallel()
	l := testLogin()
	tests := []struct {
		name  string
		setup func(t testing.TB, s *Store)
		key   Key
	}{
		{"no directory", func(t testing.TB, s *Store) { must(t, os.RemoveAll(s.dir)) }, testKey()},
		{"no file", func(t testing.TB, s *Store) { must(t, os.Remove(s.path(fileName))) }, testKey()},
		{"another server", func(testing.TB, *Store) {}, Key{"https://other.example", l.Issuer, l.ClientID}},
		{"another issuer", func(testing.TB, *Store) {}, Key{l.ServerURL, "https://other-issuer.example", l.ClientID}},
		{"another client ID", func(testing.TB, *Store) {}, Key{l.ServerURL, l.Issuer, "other-client"}},
		{"another issuer, client ID not set", func(testing.TB, *Store) {}, Key{ServerURL: l.ServerURL, Issuer: "https://other-issuer.example"}},
		{"no server URL", func(testing.TB, *Store) {}, Key{Issuer: l.Issuer, ClientID: l.ClientID}},
	}
	for _, tt := range tests {
		for _, op := range []string{"Load", "Update"} {
			t.Run(tt.name+"/"+op, func(t *testing.T) {
				t.Parallel()
				s := seeded(t)
				tt.setup(t, s)
				before := snapshot(t, parent(s))
				var renewed atomic.Int32
				var err error
				if op == "Load" {
					_, err = s.Load(testCtx(t), tt.key)
				} else {
					_, err = s.Update(testCtx(t), tt.key, renewTo(Tokens{IDToken: "next-id-token"}, &renewed))
				}
				requireRefusal(t, s, err, errs.Unauthenticated, RuleNotLoggedIn)
				if renewed.Load() != 0 {
					t.Error("the renewal ran: a request would have been sent")
				}
				requireUnchanged(t, parent(s), before)
			})
		}
	}
}

func TestLoadAcceptsAKeyWithTheOIDCSettingsNotSet(t *testing.T) {
	t.Parallel()
	s := seeded(t)
	if _, err := s.Load(testCtx(t), Key{ServerURL: testLogin().ServerURL}); err != nil {
		t.Fatalf("Load: %v", err)
	}
}

func TestUpdateReplacesTheTokensAndKeepsTheRest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		to   Tokens
	}{
		{"a rotated refresh token", Tokens{IDToken: "next-id-token", RefreshToken: "rotated-refresh-token"}},
		{"no refresh token", Tokens{IDToken: "next-id-token"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := seeded(t)
			var calls atomic.Int32
			var seen Login
			got, err := s.Update(testCtx(t), testKey(), func(_ context.Context, cur Login) (*Tokens, error) {
				seen = cur
				calls.Add(1)
				return &tt.to, nil
			})
			must(t, err)
			want := testLogin()
			want.IDToken, want.RefreshToken = tt.to.IDToken, tt.to.RefreshToken
			if seen != testLogin() {
				t.Error("renew was not given the stored login")
			}
			stored, err := s.Load(testCtx(t), testKey())
			must(t, err)
			if got != want || stored != want || calls.Load() != 1 {
				t.Errorf("returned = %v, stored = %v, calls = %d; want the new tokens in the same login once", got == want, stored == want, calls.Load())
			}
			info, err := os.Stat(s.path(fileName))
			must(t, err)
			if info.Mode().Perm() != 0o600 {
				t.Errorf("mode = %o, want 600", info.Mode().Perm())
			}
		})
	}
}

func TestUpdateWithNoTokensLeavesTheFileAsItIs(t *testing.T) {
	t.Parallel()
	s := seeded(t)
	before := snapshot(t, parent(s))
	was, err := os.Stat(s.path(fileName))
	must(t, err)
	got, err := s.Update(testCtx(t), testKey(), func(context.Context, Login) (*Tokens, error) { return nil, nil })
	must(t, err)
	if got != testLogin() {
		t.Error("Update did not return the stored login")
	}
	now, err := os.Stat(s.path(fileName))
	must(t, err)
	if !os.SameFile(was, now) {
		t.Error("the file was replaced although renew returned no tokens")
	}
	requireUnchanged(t, parent(s), before)
}

func TestUpdateReturnsTheErrorOfRenewAndLeavesTheFileAndTheLockFree(t *testing.T) {
	t.Parallel()
	s := seeded(t)
	before := snapshot(t, parent(s))
	boom := errors.New("provider unreachable")
	_, err := s.Update(testCtx(t), testKey(), func(context.Context, Login) (*Tokens, error) { return nil, boom })
	if !errors.Is(err, boom) {
		t.Fatalf("Update = %v, want the error of renew", err)
	}
	requireUnchanged(t, parent(s), before)
	var calls atomic.Int32
	if _, err := s.Update(testCtx(t), testKey(), renewTo(Tokens{IDToken: "next-id-token"}, &calls)); err != nil || calls.Load() != 1 {
		t.Fatalf("Update after a failed one = %v (calls %d): the lock was not released", err, calls.Load())
	}
}

func TestUpdateRefusesTokensThatCannotBeStored(t *testing.T) {
	t.Parallel()
	s := seeded(t)
	before := snapshot(t, parent(s))
	var calls atomic.Int32
	_, err := s.Update(testCtx(t), testKey(), renewTo(Tokens{IDToken: ""}, &calls))
	requireRefusal(t, s, err, errs.Invalid, RuleLoginFileMalformed)
	requireUnchanged(t, parent(s), before)
}

func TestFailureBeforeTheRenameKeepsTheOldLogin(t *testing.T) {
	t.Parallel()
	s := seeded(t)
	crash := errors.New("simulated crash")
	s.hooks.beforeRename = func() error { return crash }
	before := snapshot(t, parent(s))
	next := testLogin()
	next.IDToken = "next-id-token"
	err := s.Save(testCtx(t), next)
	requireRefusal(t, s, err, errs.Unavailable, RuleLoginFileUnwritable)
	if !errors.Is(err, crash) {
		t.Error("the cause of the failure is not in the chain")
	}
	requireUnchanged(t, parent(s), before) // the old login.json, and no temp file
	_, err = s.Update(testCtx(t), testKey(), renewTo(Tokens{IDToken: "next-id-token"}, new(atomic.Int32)))
	requireRefusal(t, s, err, errs.Unavailable, RuleLoginFileUnwritable)
	requireUnchanged(t, parent(s), before)
	s.hooks.beforeRename = nil
	got, err := s.Load(testCtx(t), testKey())
	if err != nil || got != testLogin() {
		t.Errorf("Load after the failures = %v, %v; want the old login", got == testLogin(), err)
	}
}

func TestATempFileLeftByACrashIsIgnoredByLoadAndReplacedBySave(t *testing.T) {
	t.Parallel()
	s := seeded(t)
	// What a process that died after writing and before the rename leaves; it
	// may even have the wrong mode.
	writeFile(t, s.path(tempName), "half a login "+canaryRefresh, 0o644)
	got, err := s.Load(testCtx(t), testKey())
	if err != nil || got != testLogin() {
		t.Fatalf("Load with a leftover temp file = %v, %v", got == testLogin(), err)
	}
	next := testLogin()
	next.IDToken = "next-id-token"
	must(t, s.Save(testCtx(t), next))
	if _, err := os.Lstat(s.path(tempName)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the temp file is still there: %v", err)
	}
	got, err = s.Load(testCtx(t), testKey())
	if err != nil || got != next {
		t.Fatalf("Load after Save = %v, %v", got == next, err)
	}
	info, err := os.Stat(s.path(fileName))
	must(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %o, want 600", info.Mode().Perm())
	}
}

func TestATempFileThatIsASymbolicLinkIsNotFollowed(t *testing.T) {
	t.Parallel()
	s := seeded(t)
	victim := filepath.Join(parent(s), "victim")
	writeFile(t, victim, "untouched", 0o600)
	must(t, os.Symlink(victim, s.path(tempName)))
	next := testLogin()
	next.IDToken = "next-id-token"
	must(t, s.Save(testCtx(t), next))
	if got, err := os.ReadFile(victim); err != nil || string(got) != "untouched" {
		t.Errorf("the target of the planted link changed: %q, %v", got, err)
	}
}

// holdLock runs Update on s with a renewal that reports that it holds the lock
// and then waits until the returned release is called or the test ends.
func holdLock(t *testing.T, s *Store) (release func()) {
	t.Helper()
	holding, released := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		_, err := s.Update(testCtx(t), testKey(), func(ctx context.Context, _ Login) (*Tokens, error) {
			close(holding)
			select {
			case <-released:
			case <-ctx.Done():
			}
			return nil, nil
		})
		if err != nil {
			t.Errorf("the Update that holds the lock: %v", err)
		}
	})
	<-holding
	var once sync.Once
	release = func() { once.Do(func() { close(released); wg.Wait() }) }
	t.Cleanup(release)
	return release
}

func TestWaitingForTheLockEndsAtTheTimeoutAsLoginLocked(t *testing.T) {
	t.Parallel()
	holder := seeded(t)
	release := holdLock(t, holder)
	waiter := newStoreIn(t, parent(holder)) // its own descriptors
	waiter.lockTimeout = 50 * time.Millisecond
	var renewed atomic.Int32
	for _, op := range []operation{updateOp, saveOp, deleteOp} {
		err := op.run(testCtx(t), waiter, &renewed)
		requireRefusal(t, waiter, err, errs.Unavailable, RuleLoginLocked)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: a timeout of the lock is not a cancellation of the command", op.name)
		}
	}
	if renewed.Load() != 0 {
		t.Error("the renewal ran without the lock")
	}
	release()
	if err := updateOp.run(testCtx(t), waiter, &renewed); err != nil || renewed.Load() != 1 {
		t.Errorf("Update once the lock is free = %v (renewals %d)", err, renewed.Load())
	}
}

func TestWaitingForTheLockEndsWithTheContext(t *testing.T) {
	t.Parallel()
	holder := seeded(t)
	holdLock(t, holder)
	waiter := newStoreIn(t, parent(holder))
	ctx, cancel := context.WithCancel(testCtx(t))
	defer cancel()
	waiter.hooks.contended = cancel // the first time it finds the lock held, Ctrl-C
	var renewed atomic.Int32
	err := updateOp.run(ctx, waiter, &renewed)
	requireRefusal(t, waiter, err, errs.Unavailable, RuleCanceled)
	if !errors.Is(err, context.Canceled) {
		t.Error("the cancellation is not in the chain")
	}
	if renewed.Load() != 0 {
		t.Error("the renewal ran without the lock")
	}
}

func TestADeadlineOfTheCallerEndsTheWaitAsCanceledNotLocked(t *testing.T) {
	t.Parallel()
	holder := seeded(t)
	holdLock(t, holder)
	waiter := newStoreIn(t, parent(holder))
	ctx, cancel := context.WithTimeout(testCtx(t), 30*time.Millisecond)
	defer cancel()
	err := saveOp.run(ctx, waiter, new(atomic.Int32))
	requireRefusal(t, waiter, err, errs.Unavailable, RuleCanceled)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Error("the deadline is not in the chain")
	}
}

func TestAContextThatHasEndedTouchesNothing(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	s := newStoreIn(t, base)
	ctx, cancel := context.WithCancel(testCtx(t))
	cancel()
	for _, op := range []operation{loadOp, updateOp, saveOp, deleteOp} {
		requireRefusal(t, s, op.run(ctx, s, new(atomic.Int32)), errs.Unavailable, RuleCanceled)
	}
	if entries, err := os.ReadDir(base); err != nil || len(entries) != 0 {
		t.Errorf("the directory holds %d entries (%v), want none", len(entries), err)
	}
}

func TestLoadDoesNotWaitForTheLock(t *testing.T) {
	t.Parallel()
	holder := seeded(t)
	holdLock(t, holder)
	reader := newStoreIn(t, parent(holder))
	reader.lockTimeout = time.Nanosecond // a Load that wanted the lock would fail
	if got, err := reader.Load(testCtx(t), testKey()); err != nil || got != testLogin() {
		t.Fatalf("Load while the lock is held = %v, %v", got == testLogin(), err)
	}
}

func TestTwoRenewalsThroughSeparateOpenLocksMakeOneProviderCall(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	first, second := newStoreIn(t, base), newStoreIn(t, base)
	old := testLogin()
	old.IDToken = "old-id-token"
	must(t, first.Save(testCtx(t), old))
	renewed := Tokens{IDToken: "new-id-token", RefreshToken: "rotated-refresh-token"}
	var providerCalls atomic.Int32
	renew := func(_ context.Context, cur Login) (*Tokens, error) {
		if cur.IDToken == renewed.IDToken {
			return nil, nil // another process has renewed it: use it
		}
		providerCalls.Add(1)
		return &renewed, nil
	}
	holding, contended := make(chan struct{}), make(chan struct{})
	var once sync.Once
	second.hooks.contended = func() { once.Do(func() { close(contended) }) }

	var wg sync.WaitGroup
	var got [2]Login
	var errs2 [2]error
	wg.Go(func() {
		got[0], errs2[0] = first.Update(testCtx(t), old.Key(), func(ctx context.Context, cur Login) (*Tokens, error) {
			close(holding)
			select { // keep the lock until the second command has found it held
			case <-contended:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return renew(ctx, cur)
		})
	})
	<-holding
	wg.Go(func() { got[1], errs2[1] = second.Update(testCtx(t), old.Key(), renew) })
	wg.Wait()

	for i := range got {
		if errs2[i] != nil {
			t.Fatalf("Update %d: %v", i, errs2[i])
		}
		if got[i].IDToken != renewed.IDToken || got[i].RefreshToken != renewed.RefreshToken {
			t.Errorf("Update %d did not end with the renewed login", i)
		}
	}
	if n := providerCalls.Load(); n != 1 {
		t.Errorf("provider calls = %d, want 1: the rotated refresh token would have been used twice", n)
	}
}

func TestManyConcurrentRenewalsMakeOneProviderCall(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	const stores, callers = 4, 8
	var all [stores]*Store
	for i := range all {
		all[i] = newStoreIn(t, base)
	}
	old := testLogin()
	old.IDToken = "old-id-token"
	must(t, all[0].Save(testCtx(t), old))
	var providerCalls atomic.Int32
	renew := func(_ context.Context, cur Login) (*Tokens, error) {
		if cur.IDToken != "old-id-token" {
			return nil, nil
		}
		providerCalls.Add(1)
		return &Tokens{IDToken: "new-id-token", RefreshToken: "rotated-refresh-token"}, nil
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range callers {
		wg.Go(func() {
			<-start
			got, err := all[i%stores].Update(testCtx(t), old.Key(), renew)
			if err != nil || got.IDToken != "new-id-token" {
				t.Errorf("caller %d: Update = %q, %v", i, got.IDToken, err)
			}
		})
	}
	close(start)
	wg.Wait()
	if n := providerCalls.Load(); n != 1 {
		t.Errorf("provider calls = %d, want 1", n)
	}
	if got, err := all[0].Load(testCtx(t), old.Key()); err != nil || got.IDToken != "new-id-token" {
		t.Errorf("Load = %q, %v", got.IDToken, err)
	}
}

func TestSavesFromManyGoroutinesLeaveOneCompleteLogin(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	var wg sync.WaitGroup
	for i := range 8 {
		s := newStoreIn(t, base) // made here: a failure ends the test from its own goroutine only
		wg.Go(func() {
			l := testLogin()
			l.IDToken = fmt.Sprintf("id-token-%d", i)
			if err := s.Save(testCtx(t), l); err != nil {
				t.Errorf("Save %d: %v", i, err)
			}
		})
	}
	wg.Wait()
	s := newStoreIn(t, base)
	got, err := s.Load(testCtx(t), testKey())
	if err != nil || !strings.HasPrefix(got.IDToken, "id-token-") {
		t.Fatalf("Load = %q, %v", got.IDToken, err)
	}
	if _, err := os.Lstat(s.path(tempName)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a temp file is left: %v", err)
	}
}

func TestDeleteRemovesTheLoginAndReturnsWhatItHeld(t *testing.T) {
	t.Parallel()
	s := seeded(t)
	got, err := s.Delete(testCtx(t))
	must(t, err)
	if !got.Removed || got.Login == nil || *got.Login != testLogin() {
		t.Fatalf("Delete = removed %v, login present %v; want the login that was stored", got.Removed, got.Login != nil)
	}
	if _, err := os.Lstat(s.path(fileName)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("login.json is still there: %v", err)
	}
	for _, name := range []string{lockName} { // the lock stays, so every process locks the same file
		if _, err := os.Lstat(s.path(name)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	_, err = s.Load(testCtx(t), testKey())
	requireRefusal(t, s, err, errs.Unauthenticated, RuleNotLoggedIn)
	again, err := s.Delete(testCtx(t))
	if err != nil || again.Removed || again.Login != nil {
		t.Errorf("a second Delete = %+v, %v; want nothing removed", again.Removed, err)
	}
}

func TestDeleteWithNoLoginSucceedsAndCreatesNothing(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	s := newStoreIn(t, base)
	got, err := s.Delete(testCtx(t))
	if err != nil || got.Removed || got.Login != nil {
		t.Fatalf("Delete without a directory = removed %v, %v", got.Removed, err)
	}
	if entries, err := os.ReadDir(base); err != nil || len(entries) != 0 {
		t.Errorf("Delete created %d entries (%v)", len(entries), err)
	}
}

func TestDeleteRemovesAFileThatLoadRefusesWithoutFollowingOrReadingIt(t *testing.T) {
	t.Parallel()
	cases := append(fileCases(), stateCase{"the file holds garbage", func(t testing.TB, s *Store) {
		writeFile(t, s.path(fileName), "garbage "+canaryID, 0o600)
	}}, stateCase{"nobody can read the file", func(t testing.TB, s *Store) {
		must(t, os.Chmod(s.path(fileName), 0o000))
	}})
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := seeded(t)
			c.setup(t, s)
			elsewhere := filepath.Join(parent(s), "elsewhere.json")
			beforeTarget, targetErr := os.ReadFile(elsewhere)
			got, err := s.Delete(testCtx(t))
			must(t, err)
			if !got.Removed || got.Login != nil {
				t.Errorf("Delete = removed %v, login present %v; want removed and not read", got.Removed, got.Login != nil)
			}
			if _, err := os.Lstat(s.path(fileName)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("login.json is still there: %v", err)
			}
			if afterTarget, err := os.ReadFile(elsewhere); string(afterTarget) != string(beforeTarget) || (err == nil) != (targetErr == nil) {
				t.Error("what the symbolic link pointed to changed")
			}
		})
	}
}

func TestDeleteRemovesALeftoverTempFileToo(t *testing.T) {
	t.Parallel()
	s := seeded(t)
	writeFile(t, s.path(tempName), "half a login "+canaryRefresh, 0o600)
	got, err := s.Delete(testCtx(t))
	must(t, err)
	if !got.Removed {
		t.Error("login.json was not removed")
	}
	if _, err := os.Lstat(s.path(tempName)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the temp file, which holds a token, is still there: %v", err)
	}
}

func TestAFileSystemFailureKeepsTheErrnoAndNotThePath(t *testing.T) {
	t.Parallel()
	s := seeded(t)
	// A temp file that cannot be removed: a directory that is not empty.
	must(t, os.Mkdir(s.path(tempName), 0o700))
	writeFile(t, filepath.Join(s.path(tempName), "x"), "x", 0o600)
	before := snapshot(t, parent(s))
	err := s.Save(testCtx(t), testLogin())
	requireRefusal(t, s, err, errs.Unavailable, RuleLoginFileUnwritable)
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		t.Errorf("the errno of the failure is not in the chain: %v", err)
	}
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		t.Error("a *fs.PathError, which holds the path, is in the chain")
	}
	requireUnchanged(t, parent(s), before)
}

func TestFailuresOfAFileWithTokensInItShowNoTokens(t *testing.T) {
	t.Parallel()
	// The file holds both canaries, so a leak of its bytes or of what a JSON
	// decoder reports about them would show in one of the errors below.
	broken := `{"schema":"cohivela.login-file.v1","server_url":["` + canaryID + `"],"id_token":"` + canaryRefresh + `"`
	for name, doc := range map[string]string{
		"truncated":        broken,
		"wrong type":       broken + `}`,
		"invalid UTF-8":    broken + "\xff}",
		"unexpected token": broken + `}}` + canaryID,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := seeded(t)
			writeFile(t, s.path(fileName), doc, 0o600)
			for _, op := range []operation{loadOp, updateOp} {
				requireRefusal(t, s, op.run(testCtx(t), s, new(atomic.Int32)), errs.Invalid, RuleLoginFileMalformed)
			}
		})
	}
}
