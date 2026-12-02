// Package login is the CLI's OIDC login (architecture/09-server-mode.md §9.6).
// Run is the authorization code flow with PKCE as a public client on a loopback
// redirect: it reads the issuer's discovery document, prints an authorization
// URL for the person's browser, waits for the answer on 127.0.0.1, exchanges the
// code once, checks the ID token with its own verifier (the steps of §9.3, not
// the server's code: this package never imports adapter/httpapi) and stores the
// login. The stored login is here too: the file login.json and its lock in the
// user's configuration directory, and the rules that make it safe to read, to
// replace and to renew from several processes at once. Credential is the
// stored login in use: the ID token a request sends, renewed first under the
// lock when it is about to expire. Logout removes the login and then revokes
// its refresh token at the provider.
//
// Only adapter/cli imports this package (GO-LAYOUT-13), so cohivela mcp can
// never read a stored login. No error, log value or fmt verb of this package
// carries a token, a code, a path, a URL or a word of the provider (GO-SEC-01).
package login
