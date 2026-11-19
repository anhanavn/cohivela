package wire

// The request documents of the HTTP API (09 §9.4, ADR-0018): one struct per
// route that takes a body, with the field names of the response documents. A
// request document has no schema field; the version is the /v1 of the path. The
// HTTP adapter decodes them strictly, so an unknown field is invalid, and takes
// a required text field that is empty to be missing. A field whose absence must
// differ from its zero value is a pointer. The client of 09 §9.6 encodes the
// same structs.

// AddPrincipalRequest is the body of POST /principals. DisplayName is optional:
// the handle when it is empty.
type AddPrincipalRequest struct {
	Handle      string `json:"handle"`
	Kind        string `json:"kind"`
	DisplayName string `json:"display_name"`
}

// DisablePrincipalRequest is the body of POST /principals/{handle}/disable.
type DisablePrincipalRequest struct {
	Reason string `json:"reason"`
}

// LinkIdentityRequest is the body of POST /principals/{handle}/identities.
type LinkIdentityRequest struct {
	Issuer  string `json:"issuer"`
	Subject string `json:"subject"`
}

// IssueTokenRequest is the body of POST /tokens. Holder is the handle of the
// agent or service the token is issued to. ExpiresIn is optional ("90d" or a Go
// duration, parsed by ParseLifetime): nil is the default lifetime, and a value
// that is given but empty is refused, so it is a pointer.
type IssueTokenRequest struct {
	Holder    string  `json:"holder"`
	Label     string  `json:"label"`
	ExpiresIn *string `json:"expires_in"`
}
