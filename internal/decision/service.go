package decision

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/anhanavn/cohivela/internal/platform/clock"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/hashing"
	"github.com/anhanavn/cohivela/internal/platform/idempotency"
	"github.com/anhanavn/cohivela/internal/platform/ids"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// Service proposes revisions and shows decision records.
type Service struct {
	pool  *pgxpool.Pool
	clock clock.Clock
	ids   ids.Generator
}

// NewService returns a Service over pool, taking times from clk and IDs from gen.
func NewService(pool *pgxpool.Pool, clk clock.Clock, gen ids.Generator) *Service {
	return &Service{pool: pool, clock: clk, ids: gen}
}

// ProposeInput proposes a revision for a subject. ExpectedLatestRevision is
// the latest revision the proposer read, 0 when it believes the subject has no
// record yet; OwnerID is required then and only then. Option keys may be
// given raw: they are normalized (NormalizeOptionKey).
type ProposeInput struct {
	SubjectKey             string
	ExpectedLatestRevision int
	OwnerID                *uuid.UUID
	Title                  string
	Context                string
	Chosen                 Option
	Alternatives           []Alternative
	References             []Reference
	Reconsiders            bool
	WhatChanged            string
	IdempotencyKey         string
}

// ProposeResult identifies the new revision. Reproposal is set when the chosen
// option had been rejected before.
type ProposeResult struct {
	DecisionID  uuid.UUID
	RevisionNo  int
	ContentHash [32]byte
	Reproposal  *ReproposalMatch
}

// Idempotent operation of this module and its request-hash tag (§7.4).
const (
	opPropose  = "decision.propose"
	tagPropose = "cohivela.request.decision.propose.v1"
)

// proposeRequest is what a retry must repeat exactly: the normalized input.
type proposeRequest struct {
	SubjectKey             string          `json:"subject_key"`
	ExpectedLatestRevision int             `json:"expected_latest_revision"`
	OwnerID                *uuid.UUID      `json:"owner_id"`
	Content                revisionContent `json:"content"`
}

// Propose writes a new revision in one transaction: it claims the key, creates
// the record (ExpectedLatestRevision 0) or advances it conditionally, checks
// the chosen option against earlier rejections and stores the revision.
// Any principal kind may propose; agents and services cannot decide (§3.7).
//
// Errors: Invalid (input, non-human owner, reconsidering an option never
// rejected), Forbidden (unknown actor kind), NotFound (no record for the
// subject), RevisionConflict (someone proposed first; carries the current
// latest revision), IdempotencyConflict, Unavailable.
func (s *Service) Propose(ctx context.Context, actor tenancy.Actor, in ProposeInput) (ProposeResult, error) {
	const op = "decision.Propose"
	in, err := normalizePropose(op, in)
	if err != nil {
		return ProposeResult{}, err
	}
	if err := tenancy.RequireKind(op, actor, tenancy.KindHuman, tenancy.KindAgent, tenancy.KindService); err != nil {
		return ProposeResult{}, err
	}

	now := s.clock.Now()
	rev := Revision{Title: in.Title, Context: in.Context, Chosen: in.Chosen, Alternatives: in.Alternatives,
		References: in.References, Reconsiders: in.Reconsiders, WhatChanged: in.WhatChanged,
		ProposedVia: proposedVia(actor.Kind), AuthorID: actor.PrincipalID, CreatedAt: now}
	rev.ContentHash = ContentHash(in.SubjectKey, rev)
	scope := idempotency.Scope{WorkspaceID: actor.WorkspaceID, PrincipalID: actor.PrincipalID, Operation: opPropose, Key: in.IdempotencyKey}
	hash := hashing.Sum(tagPropose, proposeRequest{SubjectKey: in.SubjectKey, ExpectedLatestRevision: in.ExpectedLatestRevision,
		OwnerID: in.OwnerID, Content: contentOf(in.SubjectKey, rev)})

	var res ProposeResult
	err = postgres.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		res = ProposeResult{} // reset on every attempt (SQL-TX-04)
		ref, replayed, err := idempotency.Do(ctx, tx, scope, hash, now, func() (string, error) {
			r, err := s.propose(ctx, tx, op, actor, in, rev)
			res = r
			return r.DecisionID.String() + ":" + strconv.Itoa(r.RevisionNo), err
		})
		if err != nil || !replayed {
			return err
		}
		res, err = replayedResult(ctx, tx, actor.WorkspaceID, ref)
		return err
	})
	if err != nil {
		return ProposeResult{}, err
	}
	return res, nil
}

// propose is the effect inside the claimed transaction.
func (s *Service) propose(ctx context.Context, tx pgx.Tx, op string, actor tenancy.Actor, in ProposeInput, rev Revision) (ProposeResult, error) {
	ws := actor.WorkspaceID
	var decisionID uuid.UUID
	if in.ExpectedLatestRevision == 0 {
		decisionID, rev.RevisionNo = s.ids.New(), 1
		err := insertRecord(ctx, tx, ws, Record{ID: decisionID, SubjectKey: in.SubjectKey, OwnerID: *in.OwnerID,
			LatestRevisionNo: 1, CreatedBy: actor.PrincipalID, CreatedAt: rev.CreatedAt})
		if err != nil {
			return ProposeResult{}, mapWriteError(op, err)
		}
	} else {
		var err error
		decisionID, rev.RevisionNo, err = advanceLatest(ctx, tx, ws, in.SubjectKey, in.ExpectedLatestRevision)
		if errors.Is(err, pgx.ErrNoRows) {
			return ProposeResult{}, classifyLostUpdate(ctx, tx, op, ws, in)
		}
		if err != nil {
			return ProposeResult{}, mapWriteError(op, err)
		}
	}

	// Read after the row lock, so no rejection is decided between this check
	// and the insert (SQL-LOCK-03).
	decided, err := decidedRevisions(ctx, tx, ws, decisionID)
	if err != nil {
		return ProposeResult{}, postgres.Classify(op, err)
	}
	match, err := MatchReproposal(op, rev.Chosen.Key, rev.Reconsiders, RejectedOptions(decided))
	if err != nil {
		return ProposeResult{}, err
	}
	if err := insertRevision(ctx, tx, ws, decisionID, rev); err != nil {
		return ProposeResult{}, mapWriteError(op, err)
	}
	if match != nil {
		if err := insertMatch(ctx, tx, ws, decisionID, rev.RevisionNo, *match); err != nil {
			return ProposeResult{}, mapWriteError(op, err)
		}
	}
	return ProposeResult{DecisionID: decisionID, RevisionNo: rev.RevisionNo, ContentHash: rev.ContentHash, Reproposal: match}, nil
}

// classifyLostUpdate re-reads a record whose conditional update matched no
// row (SQL-LOCK-02).
func classifyLostUpdate(ctx context.Context, tx pgx.Tx, op string, ws uuid.UUID, in ProposeInput) error {
	rec, err := recordBySubject(ctx, tx, ws, in.SubjectKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return errs.E(errs.NotFound, op, map[string]string{"rule": "no_record_for_subject"}, err)
	}
	if err != nil {
		return postgres.Classify(op, err)
	}
	return errs.E(errs.RevisionConflict, op, map[string]string{
		"expected_latest_revision": strconv.Itoa(in.ExpectedLatestRevision),
		"latest_revision":          strconv.Itoa(rec.LatestRevisionNo),
	}, nil)
}

// replayedResult rebuilds the result of an earlier proposal from its stored
// reference "decision_id:revision_no" (§4.7).
func replayedResult(ctx context.Context, tx pgx.Tx, ws uuid.UUID, ref string) (ProposeResult, error) {
	idText, noText, ok := strings.Cut(ref, ":")
	id, idErr := uuid.Parse(idText)
	no, noErr := strconv.Atoi(noText)
	if !ok || idErr != nil || noErr != nil {
		// Unreachable unless the stored row was corrupted; the reference is an ID, not content.
		return ProposeResult{}, errs.E(errs.Unavailable, "decision.Propose", map[string]string{"rule": "corrupt_idempotency_result"},
			fmt.Errorf("stored result %q is not decision_id:revision_no", ref))
	}
	hash, match, err := proposedAt(ctx, tx, ws, id, no)
	if err != nil {
		return ProposeResult{}, postgres.Classify("decision.Propose", err)
	}
	return ProposeResult{DecisionID: id, RevisionNo: no, ContentHash: hash, Reproposal: match}, nil
}

// Show returns a record of the actor's workspace with its whole history, read
// from one snapshot. Every principal kind may read.
//
// Errors: Invalid (malformed subject key), NotFound, Unavailable.
func (s *Service) Show(ctx context.Context, actor tenancy.Actor, subjectKey string) (View, error) {
	const op = "decision.Show"
	if !subjectKeyFormat.MatchString(subjectKey) {
		return View{}, errs.InvalidField(op, "subject_key", "format")
	}
	var v View
	err := postgres.InReadTx(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		v, err = ViewBySubject(ctx, tx, actor.WorkspaceID, subjectKey)
		return err
	})
	if err != nil {
		return View{}, err
	}
	return v, nil
}

// proposedVia records how a revision came in, from the author's kind.
func proposedVia(k tenancy.Kind) ProposedVia {
	switch k {
	case tenancy.KindHuman:
		return ProposedViaHuman
	case tenancy.KindAgent:
		return ProposedViaAgent
	default:
		return ProposedViaImport
	}
}
