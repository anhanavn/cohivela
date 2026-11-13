package validity

import (
	"context"
	"encoding/hex"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/anhanavn/cohivela/internal/decision"
	"github.com/anhanavn/cohivela/internal/platform/clock"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/hashing"
	"github.com/anhanavn/cohivela/internal/platform/idempotency"
	"github.com/anhanavn/cohivela/internal/platform/ids"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// Service declares dependencies, records their versions and records human
// validations.
type Service struct {
	pool  *pgxpool.Pool
	clock clock.Clock
	ids   ids.Generator
}

// NewService returns a Service over pool, taking times from clk and IDs from gen.
func NewService(pool *pgxpool.Pool, clk clock.Clock, gen ids.Generator) *Service {
	return &Service{pool: pool, clock: clk, ids: gen}
}

// DeclareInput declares that the record of SubjectKey depends on DependencyKey.
type DeclareInput struct {
	SubjectKey     string
	DependencyKey  string
	IdempotencyKey string
}

// RecordInput records a version of a dependency. ObservedAt is when the
// version was true in the world; nil means now. Source defaults to manual.
type RecordInput struct {
	DependencyKey  string
	Label          string
	ContentHash    [32]byte
	ObservedAt     *time.Time
	Source         Source
	IdempotencyKey string
}

// CheckedVersion names the sequence a validator checked for one dependency.
type CheckedVersion struct {
	DependencyKey string
	Seq           int
}

// ValidateInput records a validation of the accepted revision RevisionNo,
// whose content hash the validator reviewed. Checked must name exactly the
// record's declared dependencies, each at its latest sequence.
type ValidateInput struct {
	SubjectKey     string
	RevisionNo     int
	ContentHash    [32]byte
	Result         Result
	Rationale      string
	Checked        []CheckedVersion
	IdempotencyKey string
}

// Idempotent operations of this module and their request-hash tags (§7.4).
const (
	opDeclare   = "dependency.declare"
	tagDeclare  = "cohivela.request.dependency.declare.v1"
	opRecord    = "dependency.record"
	tagRecord   = "cohivela.request.dependency.record.v1"
	opValidate  = "validation.record"
	tagValidate = "cohivela.request.validation.record.v1"
)

type declareRequest struct {
	SubjectKey    string `json:"subject_key"`
	DependencyKey string `json:"dependency_key"`
}

// recordRequest hashes ObservedAt as given: a default taken from the clock
// would differ on every retry, so an omitted time is hashed as null.
type recordRequest struct {
	DependencyKey string     `json:"dependency_key"`
	Label         string     `json:"label"`
	ContentHash   string     `json:"content_hash"` // lowercase hex
	ObservedAt    *time.Time `json:"observed_at"`  // UTC, microseconds; null when omitted
	Source        Source     `json:"source"`
}

type checkedRequest struct {
	DependencyKey string `json:"dependency_key"`
	Seq           int    `json:"seq"`
}

type validateRequest struct {
	SubjectKey  string           `json:"subject_key"`
	RevisionNo  int              `json:"revision_no"`
	ContentHash string           `json:"content_hash"` // lowercase hex
	Result      Result           `json:"result"`
	Rationale   string           `json:"rationale"`
	Checked     []checkedRequest `json:"checked"` // sorted by dependency key
}

// Declare links a record to a dependency key, creating the key in the
// workspace's catalog if needed. Declarations are permanent in M1. Only
// humans declare (§3.7).
//
// Errors: Invalid (input, actor not a human principal of the workspace),
// Forbidden (actor not human), NotFound (no record for the subject),
// Conflict (already declared), IdempotencyConflict, Unavailable.
func (s *Service) Declare(ctx context.Context, actor tenancy.Actor, in DeclareInput) (Declaration, error) {
	const op = "validity.Declare"
	if err := checkDeclare(op, in); err != nil {
		return Declaration{}, err
	}
	if err := tenancy.RequireKind(op, actor, tenancy.KindHuman); err != nil {
		return Declaration{}, err
	}
	now := s.clock.Now()
	scope := idempotency.Scope{WorkspaceID: actor.WorkspaceID, PrincipalID: actor.PrincipalID, Operation: opDeclare, Key: in.IdempotencyKey}
	hash := hashing.Sum(tagDeclare, declareRequest{SubjectKey: in.SubjectKey, DependencyKey: in.DependencyKey})

	var res Declaration
	err := postgres.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		res = Declaration{} // reset on every attempt (SQL-TX-04)
		id, replayed, err := idempotency.DoID(ctx, tx, scope, hash, now, func() (uuid.UUID, error) {
			d, err := s.declare(ctx, tx, op, actor, in, now)
			res = d
			return d.DecisionID, err
		})
		if err != nil || !replayed {
			return err
		}
		if res, err = declarationOf(ctx, tx, actor.WorkspaceID, id, in.DependencyKey); err != nil {
			return postgres.Classify(op, err)
		}
		return nil
	})
	if err != nil {
		return Declaration{}, err
	}
	return res, nil
}

func (s *Service) declare(ctx context.Context, tx pgx.Tx, op string, actor tenancy.Actor, in DeclareInput, now time.Time) (Declaration, error) {
	ws := actor.WorkspaceID
	rec, err := decision.RecordBySubject(ctx, tx, ws, in.SubjectKey)
	if err != nil {
		return Declaration{}, err
	}
	if err := ensureDependency(ctx, tx, ws, in.DependencyKey, now); err != nil {
		return Declaration{}, mapWriteError(op, err)
	}
	d := Declaration{DecisionID: rec.ID, DependencyKey: in.DependencyKey, DeclaredBy: actor.PrincipalID, DeclaredAt: now}
	if err := insertDeclaration(ctx, tx, ws, d); err != nil {
		return Declaration{}, mapWriteError(op, err)
	}
	return d, nil
}

// RecordVersion appends a version of a dependency, creating the key in the
// catalog if needed, with the next sequence number. Recording is a fact: it
// opens no revalidation item (the scan does). Humans and services record (§3.7).
//
// Errors: Invalid (input, actor not a principal of the workspace), Forbidden
// (agent or unknown kind), IdempotencyConflict, Unavailable.
func (s *Service) RecordVersion(ctx context.Context, actor tenancy.Actor, in RecordInput) (Version, error) {
	const op = "validity.RecordVersion"
	in, err := normalizeRecord(op, in)
	if err != nil {
		return Version{}, err
	}
	if err := tenancy.RequireKind(op, actor, tenancy.KindHuman, tenancy.KindService); err != nil {
		return Version{}, err
	}
	now := s.clock.Now()
	scope := idempotency.Scope{WorkspaceID: actor.WorkspaceID, PrincipalID: actor.PrincipalID, Operation: opRecord, Key: in.IdempotencyKey}
	hash := hashing.Sum(tagRecord, recordRequest{DependencyKey: in.DependencyKey, Label: in.Label,
		ContentHash: hex.EncodeToString(in.ContentHash[:]), ObservedAt: in.ObservedAt, Source: in.Source})
	v := Version{DependencyKey: in.DependencyKey, Label: in.Label, ContentHash: in.ContentHash, ObservedAt: now,
		Source: in.Source, RecordedBy: actor.PrincipalID, RecordedAt: now}
	if in.ObservedAt != nil {
		v.ObservedAt = *in.ObservedAt
	}

	var res Version
	err = postgres.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		res = Version{} // reset on every attempt (SQL-TX-04)
		ref, replayed, err := idempotency.Do(ctx, tx, scope, hash, now, func() (string, error) {
			seq, err := nextSeq(ctx, tx, actor.WorkspaceID, in.DependencyKey, now)
			if err != nil {
				return "", mapWriteError(op, err)
			}
			res, res.Seq = v, seq
			if err := insertVersion(ctx, tx, actor.WorkspaceID, res); err != nil {
				return "", mapWriteError(op, err)
			}
			return strconv.Itoa(seq), nil
		})
		if err != nil || !replayed {
			return err
		}
		// The same request names the same key, so the stored sequence is enough.
		seq, convErr := strconv.Atoi(ref)
		if convErr != nil {
			return errs.E(errs.Unavailable, op, map[string]string{"rule": "corrupt_idempotency_result"}, convErr)
		}
		if res, err = versionAt(ctx, tx, actor.WorkspaceID, in.DependencyKey, seq); err != nil {
			return postgres.Classify(op, err)
		}
		return nil
	})
	if err != nil {
		return Version{}, err
	}
	return res, nil
}

// Validate records a human validation of a record's accepted revision against
// the latest version of each declared dependency. It locks the record and the
// declared dependencies FOR SHARE, so no decision on the record and no new
// version of those dependencies can commit before it does (§5.5).
//
// Errors: Invalid (input; checked versions that are not exactly the declared
// dependencies; a declared dependency without a recorded version; actor not
// a human principal of the workspace), Forbidden (actor not human), NotFound
// (no record for the subject), RevisionConflict (the revision is not the
// accepted one, its content hash differs, or a checked sequence is not the
// latest), IdempotencyConflict, Unavailable.
func (s *Service) Validate(ctx context.Context, actor tenancy.Actor, in ValidateInput) (Validation, error) {
	const op = "validity.Validate"
	in, err := normalizeValidate(op, in)
	if err != nil {
		return Validation{}, err
	}
	if err := tenancy.RequireKind(op, actor, tenancy.KindHuman); err != nil {
		return Validation{}, err
	}
	now := s.clock.Now()
	scope := idempotency.Scope{WorkspaceID: actor.WorkspaceID, PrincipalID: actor.PrincipalID, Operation: opValidate, Key: in.IdempotencyKey}
	req := validateRequest{SubjectKey: in.SubjectKey, RevisionNo: in.RevisionNo, ContentHash: hex.EncodeToString(in.ContentHash[:]),
		Result: in.Result, Rationale: in.Rationale, Checked: make([]checkedRequest, 0, len(in.Checked))}
	for _, c := range in.Checked {
		req.Checked = append(req.Checked, checkedRequest(c))
	}
	hash := hashing.Sum(tagValidate, req)

	var res Validation
	err = postgres.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		res = Validation{} // reset on every attempt (SQL-TX-04)
		id, replayed, err := idempotency.DoID(ctx, tx, scope, hash, now, func() (uuid.UUID, error) {
			v, err := s.validate(ctx, tx, op, actor, in, now)
			res = v
			return v.ID, err
		})
		if err != nil || !replayed {
			return err
		}
		if res, err = validationByID(ctx, tx, actor.WorkspaceID, id); err != nil {
			return postgres.Classify(op, err)
		}
		return nil
	})
	if err != nil {
		return Validation{}, err
	}
	return res, nil
}

func (s *Service) validate(ctx context.Context, tx pgx.Tx, op string, actor tenancy.Actor, in ValidateInput, now time.Time) (Validation, error) {
	ws := actor.WorkspaceID
	rec, err := decision.RecordBySubject(ctx, tx, ws, in.SubjectKey)
	if err != nil {
		return Validation{}, err
	}
	// Lock first, then read what the write depends on (SQL-LOCK-03).
	if rec, err = decision.RecordForShare(ctx, tx, ws, rec.ID); err != nil {
		return Validation{}, err
	}
	if rec.AcceptedRevisionNo == nil || *rec.AcceptedRevisionNo != in.RevisionNo {
		accepted := "none"
		if rec.AcceptedRevisionNo != nil {
			accepted = strconv.Itoa(*rec.AcceptedRevisionNo)
		}
		return Validation{}, errs.E(errs.RevisionConflict, op, map[string]string{
			"rule": "not_accepted_revision", "revision_no": strconv.Itoa(in.RevisionNo), "accepted_revision": accepted}, nil)
	}
	decl, err := lockDeclared(ctx, tx, ws, rec.ID)
	if err != nil {
		return Validation{}, postgres.Classify(op, err)
	}
	if err := matchDeclared(op, in.Checked, decl); err != nil {
		return Validation{}, err
	}

	v := Validation{ID: s.ids.New(), DecisionID: rec.ID, RevisionNo: in.RevisionNo, ContentHash: in.ContentHash, Result: in.Result,
		Rationale: in.Rationale, ValidatedBy: actor.PrincipalID, ValidatedAt: now, Checks: make([]Check, 0, len(in.Checked))}
	if err := insertObservation(ctx, tx, ws, v); err != nil {
		return Validation{}, mapWriteError(op, err)
	}
	for _, c := range in.Checked {
		hash, err := insertCheck(ctx, tx, ws, v.ID, c)
		if err != nil {
			return Validation{}, mapWriteError(op, err)
		}
		v.Checks = append(v.Checks, Check{DependencyKey: c.DependencyKey, Seq: c.Seq, ContentHash: hash})
	}
	return v, nil
}
