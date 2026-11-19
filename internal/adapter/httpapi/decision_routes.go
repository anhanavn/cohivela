package httpapi

import (
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/decision"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// The routes of decision records (09 §9.4). They read their request in the order
// of §9.4 like the others: the revision {n} of the path first, then the query, the
// Idempotency-Key header and the body, then the handle, then the one service call.
// A subject key is one percent-encoded path segment, so the mux hands the handlers
// the key decoded; its format is the service's check. Only deciding is a step-up
// route (03 §3.7); who may propose or read is the service's check.

// pathRevisionNo returns the {n} of the path as a revision number.
func pathRevisionNo(r *http.Request) (int, error) { return parseRevisionNo(r.PathValue("n")) }

// parseRevisionNo reads a revision number, an integer from 1 up to the largest
// the database holds (04 §4.1), as the path {n} and the query revision_no give
// it: errs.Invalid with field revision_no and rule integer, min_1 or max_int32,
// and never the value. Only the canonical decimal form is a number here, as only
// the canonical form of a UUID is an ID: a sign or a leading zero would give one
// revision several paths.
func parseRevisionNo(s string) (int, error) {
	const op = "httpapi.parseRevisionNo"
	canonical := s != "" && strings.Trim(s, "0123456789") == "" && (s == "0" || s[0] != '0')
	if !canonical {
		return 0, errs.InvalidField(op, "revision_no", "integer")
	}
	n, err := strconv.Atoi(s)
	switch {
	case err != nil || n > math.MaxInt32: // too many digits for an int, or for the column
		return 0, errs.InvalidField(op, "revision_no", "max_int32")
	case n < 1:
		return 0, errs.InvalidField(op, "revision_no", "min_1")
	}
	return n, nil
}

// proposeRequired reports the first of the fields of a proposal that the CLI
// takes for a flag that was not given: the text fields, the chosen option and the
// expected revision, which is a pointer so that a 0 is not a missing one. The
// rest, the lengths and the format of every field, is the service's check.
func proposeRequired(op string, doc *wire.ProposeRevisionRequest) error {
	if err := requireText(op, textField{"title", doc.Title}, textField{"context", doc.Context}); err != nil {
		return err
	}
	if doc.Chosen == nil {
		return errs.InvalidField(op, "chosen", "required")
	}
	c := doc.Chosen
	if err := requireText(op, textField{"chosen.key", c.Key}, textField{"chosen.summary", c.Summary}, textField{"chosen.rationale", c.Rationale}); err != nil {
		return err
	}
	if doc.ExpectedLatestRevision == nil {
		return errs.InvalidField(op, "expected_latest_revision", "required")
	}
	return nil
}

// proposeInput builds the service's input from a proposal that proposeRequired
// has passed.
func proposeInput(subject, key string, doc *wire.ProposeRevisionRequest) decision.ProposeInput {
	in := decision.ProposeInput{
		SubjectKey: subject, ExpectedLatestRevision: *doc.ExpectedLatestRevision, Title: doc.Title, Context: doc.Context,
		Chosen:      decision.Option{Key: decision.OptionKey(doc.Chosen.Key), Summary: doc.Chosen.Summary, Rationale: doc.Chosen.Rationale},
		Reconsiders: doc.Reconsiders, WhatChanged: doc.WhatChanged, IdempotencyKey: key,
	}
	for _, a := range doc.Alternatives {
		in.Alternatives = append(in.Alternatives, decision.Alternative{Key: decision.OptionKey(a.Key), Summary: a.Summary, RejectionReason: a.RejectionReason})
	}
	for _, ref := range doc.References {
		in.References = append(in.References, decision.Reference{Label: ref.Label, URL: ref.URL})
	}
	return in
}

// proposeRevisionError names, in an error of decision.Propose, the field of the
// request document: the service speaks of the owner's ID, which the client gave as
// the handle in owner (ADR-0018). The other fields it names, such as
// chosen.summary or expected_latest_revision, are the request's own.
func proposeRevisionError(err error) error {
	return renameFields(err, map[string]string{"owner_id": "owner"})
}

func (a *api) proposeRevision(w http.ResponseWriter, r *http.Request, actor tenancy.Actor) {
	const op = "httpapi.proposeRevision"
	var doc wire.ProposeRevisionRequest
	key, err := readKeyed(r, &doc)
	if err == nil {
		err = proposeRequired(op, &doc)
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	in := proposeInput(r.PathValue("subject"), key, &doc)
	// An owner that is empty is none, as the CLI takes an empty --owner; the
	// service says whether the proposal needs one.
	if doc.Owner != "" {
		owner, err := a.principalByHandle(r, actor, "owner", doc.Owner)
		if err != nil {
			fail(w, r, err)
			return
		}
		in.OwnerID = &owner.ID
	}
	res, err := a.svc.Decisions.Propose(r.Context(), actor, in)
	if err != nil {
		fail(w, r, proposeRevisionError(err))
		return
	}
	writeJSON(w, http.StatusOK, wire.NewProposed(res, key))
}

func (a *api) showDecision(w http.ResponseWriter, r *http.Request, actor tenancy.Actor) {
	const op = "httpapi.showDecision"
	only := 0
	q, err := queryParams(r, "revision_no")
	if err == nil && q.Has("revision_no") {
		only, err = parseRevisionNo(q.Get("revision_no"))
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	v, err := a.svc.Decisions.Show(r.Context(), actor, r.PathValue("subject"))
	if err != nil {
		fail(w, r, err)
		return
	}
	doc := wire.NewDecision(v) // built from the whole history, so earlier reasons resolve
	if only != 0 {
		if doc, err = wire.OnlyRevision(op, doc, only); err != nil {
			fail(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, doc)
}

// decideRevision serves accept and reject alike, told apart by outcome. The
// person's recent login has been checked in authed, before any of this runs.
func (a *api) decideRevision(w http.ResponseWriter, r *http.Request, actor tenancy.Actor) {
	const op = "httpapi.decideRevision"
	var doc wire.DecideRevisionRequest
	n, err := pathRevisionNo(r)
	var key string
	if err == nil {
		key, err = readKeyed(r, &doc)
	}
	if err == nil {
		err = requireText(op, textField{"outcome", doc.Outcome}, textField{"content_hash", doc.ContentHash})
	}
	var hash [32]byte
	if err == nil {
		hash, err = wire.ParseHash(op, "content_hash", doc.ContentHash)
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	// Whether the outcome is accept or reject, and whether a reject has its reason,
	// is the service's check, as in the CLI.
	res, err := a.svc.Decisions.Decide(r.Context(), actor, decision.DecideInput{
		SubjectKey: r.PathValue("subject"), RevisionNo: n, ContentHash: hash, Outcome: decision.Outcome(doc.Outcome),
		Reason: doc.Reason, IdempotencyKey: key,
	})
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, wire.NewDecided(res, key))
}
