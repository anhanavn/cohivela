package wire

// The request documents of the HTTP API (09 §9.4, ADR-0018): one struct per
// route that takes a body, with the field names of the response documents. A
// request document has no schema field; the version is the /v1 of the path. The
// HTTP adapter decodes them strictly (09 §9.4): an unknown field, a member name
// that repeats, one in another letter case than the field's and text that is not
// UTF-8 are invalid, so the field names below are exactly what a client may send.
// It takes a required text field that is empty to be missing. A field whose
// absence must differ from its zero value is a pointer. The client of 09 §9.6
// encodes the same structs.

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

// CreateTaskRequest is the body of POST /tasks. Owner and Assignee are handles,
// resolved by the adapter. Kind is optional: nil is engineering, and a value that
// is given but empty is refused as a kind that does not exist, so it is a
// pointer. Assignee is optional, and an empty one is none, as the CLI takes an
// empty --assignee.
type CreateTaskRequest struct {
	Title     string  `json:"title"`
	Objective string  `json:"objective"`
	Owner     string  `json:"owner"`
	Kind      *string `json:"kind"`
	Assignee  string  `json:"assignee"`
}

// TransitionTaskRequest is the body of POST /tasks/{id}/transitions. State is
// the state to move to. ExpectedRevision is the revision of the task as the
// caller last read it; it is a pointer so that a missing one differs from a 0.
// Reason is optional here and required by some moves (03 §3.5).
type TransitionTaskRequest struct {
	State            string `json:"state"`
	ExpectedRevision *int64 `json:"expected_revision"`
	Reason           string `json:"reason"`
}

// AddTaskSubjectRequest is the body of POST /tasks/{id}/subjects.
type AddTaskSubjectRequest struct {
	SubjectKey string `json:"subject_key"`
}

// ProposeRevisionRequest is the body of POST /decisions/{subject}/revisions.
// Chosen is a pointer so that a missing option differs from an empty one, and
// ExpectedLatestRevision so that a missing revision differs from a 0, which is
// the first proposal of a subject. Owner is the handle of the person who owns
// the record, for the first proposal only. Alternatives and References are
// optional, and a missing list is an empty one. Reconsiders and WhatChanged are
// optional, and a reconsideration needs what_changed (03 §3.3). An alternative's
// summary may contain ':', which the CLI's packed --alt value cannot.
type ProposeRevisionRequest struct {
	Title                  string        `json:"title"`
	Context                string        `json:"context"`
	Chosen                 *Option       `json:"chosen"`
	Alternatives           []Alternative `json:"alternatives"`
	References             []Reference   `json:"references"`
	ExpectedLatestRevision *int          `json:"expected_latest_revision"`
	Owner                  string        `json:"owner"`
	Reconsiders            bool          `json:"reconsiders"`
	WhatChanged            string        `json:"what_changed"`
}

// DecideRevisionRequest is the body of POST /decisions/{subject}/revisions/{n}/decision.
// Outcome is accept or reject, and ContentHash the hash of the content the person
// reviewed, as decision show prints it. Reason is optional for an accept and
// required for a reject.
type DecideRevisionRequest struct {
	Outcome     string `json:"outcome"`
	ContentHash string `json:"content_hash"`
	Reason      string `json:"reason"`
}

// DeclareDependencyRequest is the body of POST /decisions/{subject}/dependencies.
type DeclareDependencyRequest struct {
	DependencyKey string `json:"dependency_key"`
}

// RecordVersionRequest is the body of POST /dependencies/{key}/versions. The
// dependency is the key of the path. ContentHash is the hash of the artifact, which
// the client computes: a file is never uploaded. ObservedAt is optional, RFC 3339:
// nil is now, and a value that is given but empty is refused, so it is a pointer.
// Source is optional: manual when empty.
type RecordVersionRequest struct {
	Label       string  `json:"label"`
	ContentHash string  `json:"content_hash"`
	ObservedAt  *string `json:"observed_at"`
	Source      string  `json:"source"`
}

// CheckRequest names the version of one declared dependency that a validation
// checked. Seq is a pointer so that a missing sequence differs from a 0.
type CheckRequest struct {
	DependencyKey string `json:"dependency_key"`
	Seq           *int   `json:"seq"`
}

// ValidateRequest is the body of POST /decisions/{subject}/validations.
// RevisionNo is the accepted revision the person checked, a pointer so that a
// missing one differs from a 0. ContentHash is the hash of that revision's content
// as decision show prints it, Result is supported, uncertain or unsupported, and
// Checks names exactly the declared dependencies, each at its latest sequence. A
// missing list is an empty one, which is right for a record that declares nothing.
type ValidateRequest struct {
	RevisionNo  *int           `json:"revision_no"`
	ContentHash string         `json:"content_hash"`
	Result      string         `json:"result"`
	Checks      []CheckRequest `json:"checks"`
	Rationale   string         `json:"rationale"`
}
