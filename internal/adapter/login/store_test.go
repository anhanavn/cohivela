package login

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// Unique canary markers (TEST-GEN-13, TEST-NEG-10): they stand for a token and
// appear in no error, no verb of fmt, no log line and no JSON.
const (
	canaryID      = "canary-id-token-7f3a9c2e"
	canaryRefresh = "canary-refresh-token-4d1e8b60"
)

func testLogin() Login {
	return Login{
		ServerURL:    "https://cohivela.example",
		Issuer:       "https://issuer.example",
		ClientID:     "cohivela-cli",
		IDToken:      canaryID,
		RefreshToken: canaryRefresh,
	}
}

func testKey() Key { return testLogin().Key() }

func TestLoginAndTokensHideEveryMemberFromEveryFormat(t *testing.T) {
	t.Parallel()
	l := testLogin()
	tk := Tokens{IDToken: canaryID, RefreshToken: canaryRefresh}
	values := map[string]any{
		"login":             l,
		"pointer to login":  &l,
		"list of logins":    []Login{l},
		"map of logins":     map[string]Login{"k": l},
		"struct with login": struct{ L Login }{l},
		"tokens":            tk,
		"pointer to tokens": &tk,
		"list of tokens":    []Tokens{tk},
	}
	// %p of a value is left out: fmt does not give that verb to a Formatter and
	// prints the raw value in its bad-verb form, but go vet (printf) rejects it
	// and make check runs vet.
	verbs := []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%t", "%T"}
	for name, v := range values {
		for _, verb := range verbs {
			out := fmt.Sprintf(verb, v)
			requireNoMember(t, name+" "+verb, out)
		}
		out := fmt.Sprint(v) + fmt.Sprintln(v)
		requireNoMember(t, name+" Print", out)
	}
}

func TestLoginAndTokensHideEveryMemberFromSlogAndJSON(t *testing.T) {
	t.Parallel()
	l := testLogin()
	tk := Tokens{IDToken: canaryID, RefreshToken: canaryRefresh}
	for name, h := range map[string]func(*bytes.Buffer) slog.Handler{
		"json": func(b *bytes.Buffer) slog.Handler { return slog.NewJSONHandler(b, nil) },
		"text": func(b *bytes.Buffer) slog.Handler { return slog.NewTextHandler(b, nil) },
	} {
		var buf bytes.Buffer
		slog.New(h(&buf)).Info("renewal", "login", l, "tokens", tk, slog.Any("pointer", &l), slog.Group("g", "login", l))
		requireNoMember(t, "slog "+name, buf.String())
	}
	for name, v := range map[string]any{"login": l, "tokens": tk, "pointer": &l, "nested": map[string]any{"l": l, "t": []Tokens{tk}}} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("json.Marshal(%s): %v", name, err)
		}
		requireNoMember(t, "json "+name, string(b))
	}
}

// requireNoMember fails when out holds a member of testLogin: the tokens, but
// also the rest, since the whole value is redacted.
func requireNoMember(t testing.TB, what, out string) {
	t.Helper()
	l := testLogin()
	for _, secret := range []string{l.IDToken, l.RefreshToken, l.ServerURL, l.Issuer, l.ClientID} {
		if strings.Contains(out, secret) {
			t.Errorf("%s printed a member of the login: %q", what, out)
			return
		}
	}
}

func TestLoginAcceptsOnlyWhatTheDocumentCanHold(t *testing.T) {
	t.Parallel()
	with := func(edit func(*Login)) Login {
		l := testLogin()
		edit(&l)
		return l
	}
	tests := []struct {
		name  string
		login Login
		want  bool
	}{
		{"a complete login", testLogin(), true},
		{"no refresh token", with(func(l *Login) { l.RefreshToken = "" }), true},
		{"refresh token with a space and non-ASCII text", with(func(l *Login) { l.RefreshToken = "r é" }), true},
		{"no server URL", with(func(l *Login) { l.ServerURL = "" }), false},
		{"server URL with a space", with(func(l *Login) { l.ServerURL = "https://a b" }), false},
		{"server URL of 2,048 characters", with(func(l *Login) { l.ServerURL = "https://" + strings.Repeat("s", 2048-len("https://")) }), true},
		{"server URL of 2,049 characters", with(func(l *Login) { l.ServerURL = "https://" + strings.Repeat("s", 2049-len("https://")) }), false},
		{"no issuer", with(func(l *Login) { l.Issuer = "" }), false},
		{"issuer of 2,048 characters", with(func(l *Login) { l.Issuer = "https://" + strings.Repeat("i", 2048-len("https://")) }), true},
		{"issuer of 2,049 characters", with(func(l *Login) { l.Issuer = "https://" + strings.Repeat("i", 2049-len("https://")) }), false},
		{"no client ID", with(func(l *Login) { l.ClientID = "" }), false},
		{"client ID of 255 characters", with(func(l *Login) { l.ClientID = strings.Repeat("é", 255) }), true},
		{"client ID of 256 characters", with(func(l *Login) { l.ClientID = strings.Repeat("é", 256) }), false},
		{"client ID with whitespace", with(func(l *Login) { l.ClientID = "a b" }), false},
		{"client ID with a control character", with(func(l *Login) { l.ClientID = "a\x01b" }), false},
		{"no ID token", with(func(l *Login) { l.IDToken = "" }), false},
		{"ID token with a space", with(func(l *Login) { l.IDToken = "a b" }), false},
		{"ID token with a newline", with(func(l *Login) { l.IDToken = "a\nb" }), false},
		{"ID token with non-ASCII text", with(func(l *Login) { l.IDToken = "aé" }), false},
		{"refresh token with a newline", with(func(l *Login) { l.RefreshToken = "a\nb" }), false},
		{"refresh token with NUL", with(func(l *Login) { l.RefreshToken = "a\x00b" }), false},
		{"refresh token that is not UTF-8", with(func(l *Login) { l.RefreshToken = "a\xffb" }), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.login.valid(); got != tt.want {
				t.Errorf("valid() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDecodeAcceptsOneDocumentOfTheSchemaOnly(t *testing.T) {
	t.Parallel()
	const head = `{"schema":"cohivela.login-file.v1","server_url":"https://cohivela.example","issuer":"https://issuer.example","client_id":"cohivela-cli","id_token":"` + canaryID + `"`
	tests := []struct {
		name string
		doc  string
		want bool
	}{
		{"complete document", head + `,"refresh_token":"` + canaryRefresh + `"}`, true},
		{"complete document without refresh token, then newline", head + "}\n", true},
		{"empty file", ``, false},
		{"only a newline", "\n", false},
		{"truncated inside a string", head[:len(head)-8], false},
		{"truncated after a member", head, false},
		{"another schema", strings.Replace(head, "login-file.v1", "login-file.v2", 1) + `}`, false},
		{"no schema", strings.Replace(head, `"schema":"cohivela.login-file.v1",`, "", 1) + `}`, false},
		{"unknown member", head + `,"subject":"s"}`, false},
		{"member of the wrong type", strings.Replace(head, `"`+canaryID+`"`, `["`+canaryID+`"]`, 1) + `}`, false},
		{"null member", strings.Replace(head, `"`+canaryID+`"`, `null`, 1) + `}`, false},
		{"missing member", strings.Replace(head, `"issuer":"https://issuer.example",`, "", 1) + `}`, false},
		{"empty refresh token", head + `,"refresh_token":""}`, true},
		{"two documents", head + "}\n" + head + "}", false},
		{"text after the document", head + "} x", false},
		{"not an object", `["` + canaryID + `"]`, false},
		{"not JSON", "x" + canaryID, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := decode("login.Load", []byte(tt.doc))
			if tt.want {
				if err != nil {
					t.Fatalf("decode: %v", err)
				}
				return
			}
			if errs.KindOf(err) != errs.Invalid || ruleOf(err) != RuleLoginFileMalformed {
				t.Fatalf("decode = %v, want invalid with rule %s", err, RuleLoginFileMalformed)
			}
			requireNoLeak(t, err)
		})
	}
}

func TestEncodeWritesTheDocumentOfThePage(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		login Login
		want  string
	}{
		{"with a refresh token", testLogin(),
			`{"schema":"cohivela.login-file.v1","server_url":"https://cohivela.example","issuer":"https://issuer.example","client_id":"cohivela-cli","id_token":"` + canaryID + `","refresh_token":"` + canaryRefresh + `"}` + "\n"},
		{"without a refresh token", Login{ServerURL: "https://cohivela.example", Issuer: "https://issuer.example", ClientID: "cohivela-cli", IDToken: canaryID},
			`{"schema":"cohivela.login-file.v1","server_url":"https://cohivela.example","issuer":"https://issuer.example","client_id":"cohivela-cli","id_token":"` + canaryID + `"}` + "\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := encode("login.Save", tt.login)
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			if string(got) != tt.want {
				t.Errorf("document = %s, want %s", got, tt.want)
			}
			back, err := decode("login.Load", got)
			if err != nil || back != tt.login {
				t.Errorf("decode(encode(l)) differs or failed: %v", err)
			}
		})
	}
}

func TestKeyMatchesTheServerAndTheOIDCSettingsThatAreSet(t *testing.T) {
	t.Parallel()
	l := testLogin()
	tests := []struct {
		name string
		key  Key
		want bool
	}{
		{"all three equal", Key{l.ServerURL, l.Issuer, l.ClientID}, true},
		{"issuer and client ID not set", Key{ServerURL: l.ServerURL}, true},
		{"only the issuer set and equal", Key{ServerURL: l.ServerURL, Issuer: l.Issuer}, true},
		{"only the client ID set and equal", Key{ServerURL: l.ServerURL, ClientID: l.ClientID}, true},
		{"no server URL", Key{Issuer: l.Issuer, ClientID: l.ClientID}, false},
		{"another server", Key{"https://other.example", l.Issuer, l.ClientID}, false},
		{"the server with a different case or a slash", Key{"https://Cohivela.example/", l.Issuer, l.ClientID}, false},
		{"another issuer", Key{l.ServerURL, "https://other-issuer.example", l.ClientID}, false},
		{"another client ID", Key{l.ServerURL, l.Issuer, "other-client"}, false},
		{"another issuer only, client ID not set", Key{ServerURL: l.ServerURL, Issuer: "https://other-issuer.example"}, false},
		{"another client ID only, issuer not set", Key{ServerURL: l.ServerURL, ClientID: "other-client"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.key.matches(l); got != tt.want {
				t.Errorf("matches = %v, want %v", got, tt.want)
			}
		})
	}
}

// ruleOf returns the "rule" detail of the first *errs.Error of err's chain.
func ruleOf(err error) string {
	var e *errs.Error
	if errors.As(err, &e) {
		return e.Detail["rule"]
	}
	return ""
}

// requireNoLeak fails when err, any error in its chain or a verb of fmt on it
// shows a token, a member of the login or one of extra (paths): GO-SEC-01,
// GO-ERR-06.
func requireNoLeak(t testing.TB, err error, extra ...string) {
	t.Helper()
	l := testLogin()
	secrets := append([]string{l.IDToken, l.RefreshToken, l.ServerURL, l.Issuer, l.ClientID}, extra...)
	var shown []string
	for e := err; e != nil; e = errors.Unwrap(e) {
		shown = append(shown, e.Error())
	}
	shown = append(shown, fmt.Sprintf("%v|%+v|%#v|%q", err, err, err, err))
	for _, text := range shown {
		for _, secret := range secrets {
			if secret != "" && strings.Contains(text, secret) {
				t.Errorf("an error shows %q: %s", secret, text)
			}
		}
	}
}
