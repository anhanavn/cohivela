package login

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"path/filepath"
	"time"
	"unicode"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/text"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// The rules of the errors of this package, as the "rule" detail of an
// errs.Error (09 §9.6, Login errors). The operation is "login.<Method>".
const (
	// RuleNotLoggedIn (unauthenticated): no stored login for this server,
	// issuer and client ID, or it was removed or replaced by another while the
	// command ran.
	RuleNotLoggedIn = "not_logged_in"
	// RuleLoginFileUnsafe (invalid): the directory, login.json or login.lock
	// is a symbolic link, is not what it must be, has the wrong owner, has
	// group or other permissions, or login.json is over 64 KiB. Nothing is
	// repaired.
	RuleLoginFileUnsafe = "login_file_unsafe"
	// RuleLoginFileMalformed (invalid): a safe file that is not the document
	// of the stored login, or a login that cannot be written as one.
	RuleLoginFileMalformed = "login_file_malformed"
	// RuleNoConfigDirectory (invalid): the user's configuration directory is
	// not known.
	RuleNoConfigDirectory = "no_config_directory"
	// RuleUnsupportedPlatform (invalid): the system has no flock, Windows
	// included, and so no stored login.
	RuleUnsupportedPlatform = "unsupported_platform"
	// RuleLoginLocked (unavailable): login.lock was not free in time.
	RuleLoginLocked = "login_locked"
	// RuleLoginFileUnwritable (unavailable): the file system refused.
	RuleLoginFileUnwritable = "login_file_unwritable"
	// RuleCanceled (unavailable): the context ended while a command waited.
	RuleCanceled = "canceled"
)

// ErrNotLoggedIn is in the chain of every RuleNotLoggedIn error, so a caller
// that must tell "no login" from a failure uses errors.Is (GO-ERR-03).
var ErrNotLoggedIn = errors.New("no stored login for this server, issuer and client id")

// Names, sizes and times of 09 §9.6, Stored login.
const (
	// SchemaV1 is the "schema" member of login.json.
	SchemaV1 = "cohivela.login-file.v1"

	dirName  = "cohivela"
	fileName = "login.json"
	lockName = "login.lock"
	// tempName is the file a write is made in before it is renamed. Writes
	// hold the lock, so one name is enough, and a leftover of a crash is stale.
	tempName = "login.json.tmp"

	dirMode  = 0o700
	fileMode = 0o600

	// maxFileBytes is the largest login.json that is read or written.
	maxFileBytes = 64 << 10
	// lockWait is how long a command waits for login.lock (09 §9.6, Lock).
	lockWait = 30 * time.Second
	// lockPollInterval separates the attempts to take a lock that is held; the
	// wait ends with the context or with lockWait (GO-CTX-06).
	lockPollInterval = 20 * time.Millisecond

	// maxServerURLChars bounds the recorded server URL; the CLI has already
	// validated it, so this only keeps the file from growing without limit.
	maxServerURLChars = 2048
	// maxClientIDChars is the longest COHIVELA_OIDC_CLIENT_ID (07 §7.9).
	maxClientIDChars = 255
)

// Key names the login a command may use: the server it talks to and, when the
// person set them, the issuer and client ID of the settings.
type Key struct {
	// ServerURL is COHIVELA_SERVER_URL as the CLI normalized it. An empty one
	// matches no login, so nothing is ever sent for it.
	ServerURL string
	// Issuer and ClientID are COHIVELA_OIDC_ISSUER and COHIVELA_OIDC_CLIENT_ID
	// when set and empty when not: an unset variable is not compared (09 §9.6,
	// Use). A command that has loaded a login passes Login.Key, with all three
	// set, to Update, so a login replaced meanwhile by another is detected.
	Issuer   string
	ClientID string
}

func (k Key) matches(l Login) bool {
	return k.ServerURL != "" && k.ServerURL == l.ServerURL &&
		(k.Issuer == "" || k.Issuer == l.Issuer) &&
		(k.ClientID == "" || k.ClientID == l.ClientID)
}

// Login is the content of login.json. The tokens are secrets: every fmt verb,
// slog value and JSON encoding of a Login is redacted, and no error holds one.
type Login struct {
	ServerURL string // the only server the ID token is sent to
	Issuer    string
	ClientID  string
	IDToken   string
	// RefreshToken is empty when the provider gave none.
	RefreshToken string
}

// Key returns the key of l, with every member set.
func (l Login) Key() Key {
	return Key{ServerURL: l.ServerURL, Issuer: l.Issuer, ClientID: l.ClientID}
}

// Tokens are what a renewal changes in a login: the server URL, issuer and
// client ID stay those of the login it replaces.
type Tokens struct {
	IDToken string
	// RefreshToken is the one to keep: empty means the login has none.
	RefreshToken string
}

// Deleted is what Delete reports.
type Deleted struct {
	// Removed is true when a login.json was there and is gone.
	Removed bool
	// Login is what the removed file held, so that logout can revoke its
	// refresh token. It is nil when nothing was removed, and when the file was
	// unsafe (removed without being read) or malformed.
	Login *Login
}

const (
	redactedLogin  = "login.Login{redacted}"
	redactedTokens = "login.Tokens{redacted}"
)

// Format hides every member from every verb of fmt, the bad-verb forms
// included (`%d` of a struct prints its strings).
func (Login) Format(f fmt.State, _ rune) { writeRedacted(f, redactedLogin) }

// String hides every member.
func (Login) String() string { return redactedLogin }

// GoString hides every member from %#v.
func (Login) GoString() string { return redactedLogin }

// LogValue hides every member from slog.
func (Login) LogValue() slog.Value { return slog.StringValue(redactedLogin) }

// MarshalJSON hides every member: the file has its own encoder.
func (Login) MarshalJSON() ([]byte, error) { return json.Marshal(redactedLogin) }

// Format hides every member from every verb of fmt.
func (Tokens) Format(f fmt.State, _ rune) { writeRedacted(f, redactedTokens) }

// String hides every member.
func (Tokens) String() string { return redactedTokens }

// GoString hides every member from %#v.
func (Tokens) GoString() string { return redactedTokens }

// LogValue hides every member from slog.
func (Tokens) LogValue() slog.Value { return slog.StringValue(redactedTokens) }

// MarshalJSON hides every member.
func (Tokens) MarshalJSON() ([]byte, error) { return json.Marshal(redactedTokens) }

// writeRedacted writes to a fmt.State, whose Write failure no caller can act on.
func writeRedacted(f fmt.State, s string) { _, _ = io.WriteString(f, s) }

// Store is the stored login of one operating-system user, in one directory.
// It holds no state that changes, so it is safe for concurrent use: every
// operation takes the file lock through a descriptor of its own, which is also
// what serializes two goroutines of one process.
type Store struct {
	dir string // <configuration directory>/cohivela

	// The members below are set by newStore and replaced only by tests.
	uid         uint32                           // the owner everything must have
	ownerOf     func(fs.FileInfo) (uint32, bool) // reads the owner of a stat result
	lockTimeout time.Duration
	hooks       hooks
}

// hooks are the points where the tests of this package interrupt an operation.
type hooks struct {
	contended    func()       // a try for the lock found it held
	beforeRename func() error // the new file is written and synced; an error stands for a crash
}

// Open returns the store in configDir/cohivela, where configDir is what
// os.UserConfigDir returned (adapter/cli calls it, GO-CLI-05); empty when it
// failed. It does no I/O. An empty or relative configDir is
// RuleNoConfigDirectory, and a system without flock is RuleUnsupportedPlatform.
func Open(configDir string) (*Store, error) {
	const op = "login.Open"
	if !supported {
		return nil, ruleError(errs.Invalid, op, RuleUnsupportedPlatform, nil)
	}
	if configDir == "" || !filepath.IsAbs(configDir) {
		return nil, ruleError(errs.Invalid, op, RuleNoConfigDirectory, nil)
	}
	return newStore(filepath.Join(configDir, dirName)), nil
}

func ruleError(kind errs.Kind, op, rule string, cause error) error {
	return errs.E(kind, op, map[string]string{"rule": rule}, cause)
}

func notLoggedIn(op string) error {
	return ruleError(errs.Unauthenticated, op, RuleNotLoggedIn, ErrNotLoggedIn)
}

func unsafeFile(op string) error { return ruleError(errs.Invalid, op, RuleLoginFileUnsafe, nil) }

func malformed(op string) error { return ruleError(errs.Invalid, op, RuleLoginFileMalformed, nil) }

func unwritable(op string, cause error) error {
	return ruleError(errs.Unavailable, op, RuleLoginFileUnwritable, cause)
}

// ctxError is the error of a context that has ended; the cause stays in the
// chain, so errors.Is(err, context.Canceled) holds.
func ctxError(ctx context.Context, op string) error {
	if err := ctx.Err(); err != nil {
		return ruleError(errs.Unavailable, op, RuleCanceled, err)
	}
	return nil
}

// fileDoc is login.json. It is private to this version of the CLI and not a
// public contract (09 §9.6).
type fileDoc struct {
	Schema       string `json:"schema"`
	ServerURL    string `json:"server_url"`
	Issuer       string `json:"issuer"`
	ClientID     string `json:"client_id"`
	IDToken      string `json:"id_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
}

// valid reports whether l can be stored and read back. One rule serves both
// directions, so a login that was written is never refused as malformed, and
// a renewal does not fail on the write after the provider has accepted the
// refresh token (09 §9.10).
func (l Login) valid() bool {
	return visible(l.ServerURL, maxServerURLChars) &&
		visible(l.Issuer, tenancy.MaxIssuerChars) &&
		validClientID(l.ClientID) &&
		visible(l.IDToken, maxFileBytes) &&
		(l.RefreshToken == "" || validRefreshToken(l.RefreshToken))
}

// visible reports whether s is 1 to max bytes of printable ASCII without space.
func visible(s string, max int) bool {
	if s == "" || len(s) > max {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] > '~' {
			return false
		}
	}
	return true
}

func validClientID(s string) bool {
	if text.Chars(s, maxClientIDChars) != "" {
		return false
	}
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func validRefreshToken(s string) bool {
	if text.Bytes(s, maxFileBytes) != "" {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// encode returns the bytes of login.json for l.
func encode(op string, l Login) ([]byte, error) {
	if !l.valid() {
		return nil, malformed(op)
	}
	data, err := json.Marshal(fileDoc{
		Schema: SchemaV1, ServerURL: l.ServerURL, Issuer: l.Issuer, ClientID: l.ClientID,
		IDToken: l.IDToken, RefreshToken: l.RefreshToken,
	})
	if err != nil {
		// Cannot happen for a struct of strings; the cause is dropped because
		// the encoder's errors are not worth the risk of echoing a token.
		return nil, malformed(op)
	}
	data = append(data, '\n')
	if len(data) > maxFileBytes {
		return nil, malformed(op)
	}
	return data, nil
}

// decode returns the login in data, which must be exactly one document of the
// schema with every member valid. The decoder's errors are dropped: a
// *json.SyntaxError names a byte of the file, which may belong to a token
// (GO-ERR-01, GO-SEC-01).
func decode(op string, data []byte) (Login, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var d fileDoc
	if err := dec.Decode(&d); err != nil {
		return Login{}, malformed(op)
	}
	if _, err := dec.Token(); err != io.EOF {
		return Login{}, malformed(op)
	}
	l := Login{
		ServerURL: d.ServerURL, Issuer: d.Issuer, ClientID: d.ClientID,
		IDToken: d.IDToken, RefreshToken: d.RefreshToken,
	}
	if d.Schema != SchemaV1 || !l.valid() {
		return Login{}, malformed(op)
	}
	return l, nil
}
