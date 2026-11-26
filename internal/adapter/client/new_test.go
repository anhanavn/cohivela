package client_test

import (
	"testing"

	"github.com/anhanavn/cohivela/internal/adapter/client"
)

func TestNormalizeServerURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string // "" when the URL is refused
	}{
		{"https with a host", "https://cohivela.example", "https://cohivela.example"},
		{"https with a port", "https://cohivela.example:8443", "https://cohivela.example:8443"},
		{"one final slash is dropped", "https://cohivela.example/", "https://cohivela.example"},
		{"the scheme is lower-cased", "HTTPS://cohivela.example", "https://cohivela.example"},
		{"https on a loopback address", "https://127.0.0.1:8443", "https://127.0.0.1:8443"},
		{"http on 127.0.0.1", "http://127.0.0.1:8080", "http://127.0.0.1:8080"},
		{"http on another address of 127.0.0.0/8", "http://127.1.2.3", "http://127.1.2.3"},
		{"http on ::1", "http://[::1]:8080", "http://[::1]:8080"},
		{"https on an IPv6 address", "https://[2001:db8::1]:8443", "https://[2001:db8::1]:8443"},

		{"empty", "", ""},
		{"no scheme", "cohivela.example", ""},
		{"another scheme", "ftp://cohivela.example", ""},
		{"a scheme of capitals that is not allowed", "HTTP://cohivela.example", ""},
		{"http on a name", "http://cohivela.example", ""},
		{"http on localhost, which is a name", "http://localhost:8080", ""},
		{"http on 0.0.0.0", "http://0.0.0.0:8080", ""},
		{"http on an address outside the loopback range", "http://192.168.1.10", ""},
		{"http on a name that starts like a loopback address", "http://127.0.0.1.example.com", ""},
		{"http on a short form of 127.0.0.1", "http://127.1", ""},
		{"http on an IPv4-mapped loopback address", "http://[::ffff:127.0.0.1]", ""},
		{"http on ::1 with a zone", "http://[::1%25lo0]", ""},
		{"no host", "https://", ""},
		{"a port and no host", "https://:8443", ""},
		{"a colon and no port", "https://cohivela.example:", ""},
		{"user information", "https://user@cohivela.example", ""},
		{"a password", "https://user:pw@cohivela.example", ""},
		{"a path", "https://cohivela.example/api", ""},
		{"two slashes", "https://cohivela.example//", ""},
		{"an encoded slash", "https://cohivela.example/%2F", ""},
		{"a query", "https://cohivela.example?a=b", ""},
		{"an empty query", "https://cohivela.example?", ""},
		{"a query after a slash", "https://cohivela.example/?a=b", ""},
		{"a fragment", "https://cohivela.example#x", ""},
		{"an empty fragment", "https://cohivela.example#", ""},
		{"a space", "https://cohivela .example", ""},
		{"a leading space", " https://cohivela.example", ""},
		{"a control character", "https://cohivela.example\n", ""},
		{"an opaque URL", "https:cohivela.example", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := client.NormalizeServerURL(tt.in)
			if tt.want == "" {
				requireError(t, err, "invalid", invalid("server_url", "malformed"))
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("NormalizeServerURL(%q) = %q, %v; want %q", tt.in, got, err, tt.want)
			}
		})
	}
}

func TestNewRefusesWhatItCannotUse(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		cfg  client.Config
		want map[string]string
	}{
		{"a server URL that is not allowed", client.Config{ServerURL: "http://cohivela.example", Workspace: slug, Credential: canary}, invalid("server_url", "malformed")},
		{"no server URL", client.Config{Workspace: slug, Credential: canary}, invalid("server_url", "malformed")},
		{"no workspace", client.Config{ServerURL: "https://cohivela.example", Credential: canary}, invalid("workspace", "required")},
		{"no credential", client.Config{ServerURL: "https://cohivela.example", Workspace: slug}, invalid("credential", "required")},
		{"a credential with a space", client.Config{ServerURL: "https://cohivela.example", Workspace: slug, Credential: "a b"}, invalid("credential", "malformed")},
		{"a credential with a newline", client.Config{ServerURL: "https://cohivela.example", Workspace: slug, Credential: "a\nb"}, invalid("credential", "malformed")},
		{"a credential with a non-ASCII character", client.Config{ServerURL: "https://cohivela.example", Workspace: slug, Credential: "café"}, invalid("credential", "malformed")},
		{"a credential with DEL", client.Config{ServerURL: "https://cohivela.example", Workspace: slug, Credential: "a\x7f"}, invalid("credential", "malformed")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c, err := client.New(tt.cfg)
			requireError(t, err, "invalid", tt.want)
			if c != nil {
				t.Errorf("client = %v, want nil with an error", c)
			}
		})
	}
	t.Run("a credential of the visible ASCII range is accepted", func(t *testing.T) {
		t.Parallel()
		const visible = "!\"#$%&'()*+,-./0123456789:;<=>?@ABCDEFGHIJKLMNOPQRSTUVWXYZ[\\]^_`abcdefghijklmnopqrstuvwxyz{|}~"
		if _, err := client.New(client.Config{ServerURL: "https://cohivela.example", Workspace: slug, Credential: visible}); err != nil {
			t.Errorf("New: %v", err)
		}
	})
}
