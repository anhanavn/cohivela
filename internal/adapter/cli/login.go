package cli

// login and logout, and what the other commands need of a stored login: where it
// is kept, which clock and transport the issuer is reached with, and whether a
// person is at the terminal (09 §9.6). Only adapter/cli imports adapter/login
// (GO-LAYOUT-13), and only here is os.UserConfigDir asked for (GO-CLI-05).

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/client"
	"github.com/anhanavn/cohivela/internal/adapter/login"
	"github.com/anhanavn/cohivela/internal/platform/clock"
	"github.com/anhanavn/cohivela/internal/platform/config"
)

// loginEnv is what a command that uses the stored login takes from outside: the
// replaceable parts of Deps, the standard error stream the login talks to, and
// the command line the step-up names. It opens the store once, when a command
// first needs it, and never otherwise: a command with COHIVELA_TOKEN reads no
// login file.
type loginEnv struct {
	deps   Deps
	stderr io.Writer
	argv   []string // the command line without the global flags
	store  *login.Store
}

// clock is the CLI's clock.
func (e *loginEnv) clock() clock.Clock {
	if e.deps.Clock != nil {
		return e.deps.Clock
	}
	return clock.System{}
}

// open returns the stored login's store, in the user's configuration directory. A
// directory that is not known is login.RuleNoConfigDirectory, and a system
// without flock login.RuleUnsupportedPlatform.
func (e *loginEnv) open() (*login.Store, error) {
	if e.store != nil {
		return e.store, nil
	}
	configDir := os.UserConfigDir
	if e.deps.ConfigDir != nil {
		configDir = e.deps.ConfigDir
	}
	dir, err := configDir()
	if err != nil {
		dir = "" // login.Open says why that cannot be used; the error of os names a variable, not our business
	}
	s, err := login.Open(dir)
	if err != nil {
		return nil, err
	}
	e.store = s
	return s, nil
}

// session is what a renewal and a revocation use.
func (e *loginEnv) session() login.SessionDeps {
	return login.SessionDeps{Clock: e.clock(), Transport: e.deps.IssuerTransport}
}

// interactive reports whether a person is at the terminal, which is where a
// step-up may start a login: the standard error stream is a character device that
// is not the null device (09 §9.6, Step-up in the CLI).
func (e *loginEnv) interactive() bool {
	if e.deps.Terminal != nil {
		return e.deps.Terminal()
	}
	return isTerminal(e.stderr)
}

// isTerminal reports whether w is a terminal: a character device that is not the
// null device. A writer that is not a file, a stream that cannot be examined and a
// null device that cannot be identified are not.
func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	null, err := os.Stat(os.DevNull)
	return err == nil && !os.SameFile(info, null)
}

// The bounds of COHIVELA_LOGIN_PORT.
const (
	minLoginPort = 1024
	maxLoginPort = 65535
)

// parseLoginPort reads COHIVELA_LOGIN_PORT: a decimal number without sign or leading
// zero from 1024 to 65535, or nothing, which is 0, a port the operating system
// picks (09 §9.6, Mode and settings). Anything that is not a decimal number is
// malformed, and a number outside the range is out of range, however long.
func parseLoginPort(s string) (int, error) {
	if s == "" {
		return 0, nil
	}
	if strings.Trim(s, "0123456789") != "" || (len(s) > 1 && s[0] == '0') {
		return 0, settingError(config.EnvLoginPort, "malformed")
	}
	if len(s) > len(strconv.Itoa(maxLoginPort)) {
		return 0, settingError(config.EnvLoginPort, "out_of_range")
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < minLoginPort || n > maxLoginPort {
		return 0, settingError(config.EnvLoginPort, "out_of_range")
	}
	return n, nil
}

// loginDoc is `cohivela.login.v1` (09 §9.6, Documents of the new commands). It
// holds no token.
type loginDoc struct {
	Schema      string    `json:"schema"`
	ServerURL   string    `json:"server_url"`
	Issuer      string    `json:"issuer"`
	Subject     string    `json:"subject"`
	ExpiresAt   time.Time `json:"expires_at"`
	Refreshable bool      `json:"refreshable"`
}

// logoutDoc is `cohivela.logout.v1`. It holds no token.
type logoutDoc struct {
	Schema     string `json:"schema"`
	Removed    bool   `json:"removed"`
	Revocation string `json:"revocation"`
}

// loginSettings checks the settings of `login` in the order of 09 §9.6: the server
// URL, COHIVELA_TOKEN, then the credential step: the port, the issuer and the client
// ID. The workspace is not one of them. It checks everything before anything is
// sent, opened or listened on, and no error shows a value.
func loginSettings(cfg config.Config) (login.Config, error) {
	if err := cfg.RequireServerURL(); err != nil {
		return login.Config{}, err
	}
	base, err := client.NormalizeServerURL(cfg.ServerURL)
	if err != nil { // its own error names a field, not our variable, and is dropped
		return login.Config{}, settingError(config.EnvServerURL, "malformed")
	}
	if cfg.Token != "" {
		return login.Config{}, usageError("login is for a person: %s is set, and an agent or service starts no login (unset it to log in)", config.EnvToken)
	}
	port, err := parseLoginPort(cfg.LoginPort)
	if err != nil {
		return login.Config{}, err
	}
	switch {
	case cfg.OIDCIssuer == "":
		return login.Config{}, settingError(config.EnvOIDCIssuer, "required")
	case !login.ValidIssuer(cfg.OIDCIssuer):
		return login.Config{}, settingError(config.EnvOIDCIssuer, "malformed")
	case cfg.OIDCClientID == "":
		return login.Config{}, settingError(config.EnvOIDCClientID, "required")
	case !login.ValidClientID(cfg.OIDCClientID):
		return login.Config{}, settingError(config.EnvOIDCClientID, "malformed")
	}
	return login.Config{Issuer: cfg.OIDCIssuer, ClientID: cfg.OIDCClientID, ServerURL: base, Port: port}, nil
}

// loginCommand is `cohivela login`: the authorization code flow with PKCE, the new
// login stored, and the server URL, the issuer and the subject printed. It never
// contacts the Cohivela server, so it works before the workspace exists, and the
// authorization URL goes to stderr in both output modes.
func loginCommand(c *cmd, args []string) error {
	if _, err := newFlags("login").parse(args, 0); err != nil {
		return err
	}
	cfg, err := loginSettings(c.cfg)
	if err != nil {
		return err
	}
	e := c.env()
	store, err := e.open()
	if err != nil {
		return err
	}
	res, err := login.Run(c.ctx, cfg, login.Deps{Clock: e.clock(), Transport: e.deps.IssuerTransport, Store: store, Prompt: c.stderr})
	if err != nil {
		return err
	}
	doc := loginDoc{Schema: "cohivela.login.v1", ServerURL: res.ServerURL, Issuer: res.Issuer, Subject: res.Subject,
		ExpiresAt: res.ExpiresAt.UTC(), Refreshable: res.Refreshable}
	return emit(c, document[loginDoc]{Doc: doc}, loginText)
}

// loginText prints what the login did. The subject is the provider's text, so
// every string goes through short, as in every renderer.
func loginText(w io.Writer, d loginDoc) {
	fmt.Fprintf(w, "logged in to %s\n", short(d.ServerURL))
	writeShort(w, 2, "issuer", d.Issuer)
	writeShort(w, 2, "subject", d.Subject)
}

// logoutCommand is `cohivela logout`. It needs no setting and ignores
// COHIVELA_TOKEN, and it removes the login before it asks the provider to revoke
// the refresh token: a revocation that fails is told, and the exit code is 0.
func logoutCommand(c *cmd, args []string) error {
	if _, err := newFlags("logout").parse(args, 0); err != nil {
		return err
	}
	e := c.env()
	store, err := e.open()
	if err != nil {
		return err
	}
	res, err := login.Logout(c.ctx, store, e.session())
	if err != nil {
		return err
	}
	doc := logoutDoc{Schema: "cohivela.logout.v1", Removed: res.Removed, Revocation: string(res.Revocation)}
	return emit(c, document[logoutDoc]{Doc: doc}, logoutText)
}

// logoutText says whether a login was removed and, when the refresh token is not
// known to be revoked, that the provider may still accept it.
func logoutText(w io.Writer, d logoutDoc) {
	if d.Removed {
		fmt.Fprintln(w, "logged out")
	} else {
		fmt.Fprintln(w, "no stored login")
	}
	switch login.Revocation(d.Revocation) {
	case login.RevocationFailed:
		fmt.Fprintln(w, "the refresh token was not confirmed revoked: the provider may still accept it")
	case login.RevocationNotSupported:
		fmt.Fprintln(w, "the refresh token was not revoked: the provider names no revocation endpoint")
	}
}

// stepUpNotice names on stderr what the person is about to approve: the command
// and its arguments, escaped, which for a decision or a validation include the
// revision (09 §9.6, Step-up in the CLI).
func (e *loginEnv) stepUpNotice() {
	parts := make([]string, len(e.argv))
	for i, a := range e.argv {
		parts[i] = short(a)
	}
	fmt.Fprintf(e.stderr, "recent login required for: %s\n", strings.Join(parts, " "))
}
