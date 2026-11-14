package wire

import (
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/validity"
)

// Declared is cohivela.dependency.declared.v1.
type Declared struct {
	Schema         string    `json:"schema"`
	IdempotencyKey string    `json:"idempotency_key,omitempty"`
	DecisionID     uuid.UUID `json:"decision_id"`
	DependencyKey  string    `json:"dependency_key"`
	DeclaredBy     uuid.UUID `json:"declared_by"`
	DeclaredAt     time.Time `json:"declared_at"`
}

// NewDeclared renders a declaration.
func NewDeclared(d validity.Declaration, key string) Declared {
	return Declared{Schema: "cohivela.dependency.declared.v1", IdempotencyKey: key, DecisionID: d.DecisionID, DependencyKey: d.DependencyKey,
		DeclaredBy: d.DeclaredBy, DeclaredAt: d.DeclaredAt}
}

// Version is cohivela.dependency.version.v1.
type Version struct {
	Schema         string    `json:"schema"`
	IdempotencyKey string    `json:"idempotency_key,omitempty"`
	DependencyKey  string    `json:"dependency_key"`
	Seq            int       `json:"seq"`
	Label          string    `json:"label"`
	ContentHash    string    `json:"content_hash"`
	ObservedAt     time.Time `json:"observed_at"`
	Source         string    `json:"source"`
	RecordedBy     uuid.UUID `json:"recorded_by"`
	RecordedAt     time.Time `json:"recorded_at"`
}

// NewVersion renders a recorded version.
func NewVersion(v validity.Version, key string) Version {
	return Version{Schema: "cohivela.dependency.version.v1", IdempotencyKey: key, DependencyKey: v.DependencyKey, Seq: v.Seq, Label: v.Label,
		ContentHash: Hex(v.ContentHash), ObservedAt: v.ObservedAt, Source: string(v.Source), RecordedBy: v.RecordedBy, RecordedAt: v.RecordedAt}
}

// Check is the exact version a validation checked.
type Check struct {
	DependencyKey string `json:"dependency_key"`
	Seq           int    `json:"seq"`
	ContentHash   string `json:"content_hash"`
}

// Validation is a validation inside a document.
type Validation struct {
	ID          uuid.UUID `json:"id"`
	DecisionID  uuid.UUID `json:"decision_id"`
	RevisionNo  int       `json:"revision_no"`
	ContentHash string    `json:"content_hash"`
	Result      string    `json:"result"`
	Rationale   string    `json:"rationale"`
	ValidatedBy uuid.UUID `json:"validated_by"`
	ValidatedAt time.Time `json:"validated_at"`
	Checks      []Check   `json:"checks"`
}

func validation(v validity.Validation) Validation {
	out := Validation{ID: v.ID, DecisionID: v.DecisionID, RevisionNo: v.RevisionNo, ContentHash: Hex(v.ContentHash), Result: string(v.Result),
		Rationale: v.Rationale, ValidatedBy: v.ValidatedBy, ValidatedAt: v.ValidatedAt, Checks: []Check{}}
	for _, c := range v.Checks {
		out.Checks = append(out.Checks, Check{DependencyKey: c.DependencyKey, Seq: c.Seq, ContentHash: Hex(c.ContentHash)})
	}
	return out
}

// ValidationDoc is cohivela.validation.v1.
type ValidationDoc struct {
	Schema         string `json:"schema"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	Validation
}

// NewValidation renders a recorded validation.
func NewValidation(v validity.Validation, key string) ValidationDoc {
	return ValidationDoc{Schema: "cohivela.validation.v1", IdempotencyKey: key, Validation: validation(v)}
}

// Scan is cohivela.revalidation.scan.v1.
type Scan struct {
	Schema   string `json:"schema"`
	Records  int    `json:"records"`
	Created  int    `json:"created"`
	Resolved int    `json:"resolved"`
	Obsolete int    `json:"obsolete"`
}

// NewScan renders scan counts.
func NewScan(r validity.ScanResult) Scan {
	return Scan{Schema: "cohivela.revalidation.scan.v1", Records: r.Records, Created: r.Created, Resolved: r.Resolved, Obsolete: r.Obsolete}
}

// Item is a revalidation item.
type Item struct {
	ID                 uuid.UUID  `json:"id"`
	DecisionID         uuid.UUID  `json:"decision_id"`
	DependencyKey      string     `json:"dependency_key"`
	AcceptedRevisionNo int        `json:"accepted_revision_no"`
	Fingerprint        string     `json:"fingerprint"`
	ValidatedSeq       *int       `json:"validated_seq"`
	LatestSeq          *int       `json:"latest_seq"`
	OwnerID            uuid.UUID  `json:"owner_id"`
	State              string     `json:"state"`
	OpenedAt           time.Time  `json:"opened_at"`
	ClosedAt           *time.Time `json:"closed_at"`
	CloseRule          string     `json:"close_rule"`
}

func item(it validity.Item) Item {
	return Item{ID: it.ID, DecisionID: it.DecisionID, DependencyKey: it.DependencyKey, AcceptedRevisionNo: it.AcceptedRevisionNo,
		Fingerprint: Hex(it.Fingerprint), ValidatedSeq: it.ValidatedSeq, LatestSeq: it.LatestSeq, OwnerID: it.OwnerID, State: string(it.State),
		OpenedAt: it.OpenedAt, ClosedAt: it.ClosedAt, CloseRule: string(it.CloseRule)}
}

func items(its []validity.Item) []Item {
	out := []Item{}
	for _, it := range its {
		out = append(out, item(it))
	}
	return out
}

// Items is cohivela.revalidation.items.v1.
type Items struct {
	Schema string `json:"schema"`
	Items  []Item `json:"items"`
}

// NewItems renders an item list.
func NewItems(its []validity.Item) Items {
	return Items{Schema: "cohivela.revalidation.items.v1", Items: items(its)}
}

// LatestVersion is a declared dependency with its latest recorded version
// (seq 0 and an empty hash when none).
type LatestVersion struct {
	DependencyKey string `json:"dependency_key"`
	Seq           int    `json:"seq"`
	ContentHash   string `json:"content_hash"`
}

// Assessment is derived validity with what it was derived from.
type Assessment struct {
	State          string          `json:"state"`
	LastValidation *Validation     `json:"last_validation"`
	Latest         []LatestVersion `json:"latest_versions"`
}

func assessment(a validity.Assessment) Assessment {
	out := Assessment{State: string(a.State), Latest: []LatestVersion{}}
	if a.LastValidation != nil {
		v := validation(*a.LastValidation)
		out.LastValidation = &v
	}
	for _, l := range a.Latest {
		h := ""
		if l.Seq > 0 {
			h = Hex(l.ContentHash)
		}
		out.Latest = append(out.Latest, LatestVersion{DependencyKey: l.DependencyKey, Seq: l.Seq, ContentHash: h})
	}
	return out
}
