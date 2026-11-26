// Package login keeps a person's OIDC login for the CLI (architecture/09-server-mode.md
// §9.6). What is here is the stored login: the file login.json and its lock in
// the user's configuration directory, and the rules that make it safe to read,
// to replace and to renew from several processes at once. The authorization
// code flow and the renewal against the provider are not here yet.
//
// Only adapter/cli imports this package (GO-LAYOUT-13), so cohivela mcp can
// never read a stored login. No error, log value or fmt verb of this package
// carries a token, a path or a byte of the file (GO-SEC-01).
package login
