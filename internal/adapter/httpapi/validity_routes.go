package httpapi

import (
	"net/http"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/tenancy"
	"github.com/anhanavn/cohivela/internal/validity"
)

// The routes of dependencies, validations and the revalidation scan (09 §9.4). They
// read their request in the order of §9.4 like the others: the query, the
// Idempotency-Key header and the body, then the one service call. A subject key and
// a dependency key are each one percent-encoded segment of the path, so the mux hands
// the handlers the key decoded; its format is the service's check. Only declaring and
// validating are step-up routes (03 §3.7), which authed has checked before any of
// this runs; recording a version and scanning are for a person or a service, and who
// may do that is the service's check.

// ruleItemState is the rule validity.ListItems reports for a state that is none of
// the three, which the route reports too for a state parameter that is empty.
const ruleItemState = "open_resolved_or_obsolete"

func (a *api) declareDependency(w http.ResponseWriter, r *http.Request, actor tenancy.Actor) {
	const op = "httpapi.declareDependency"
	var doc wire.DeclareDependencyRequest
	key, err := readKeyed(r, &doc)
	if err == nil {
		err = requireText(op, textField{"dependency_key", doc.DependencyKey})
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	d, err := a.svc.Validity.Declare(r.Context(), actor, validity.DeclareInput{
		SubjectKey: r.PathValue("subject"), DependencyKey: doc.DependencyKey, IdempotencyKey: key,
	})
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, wire.NewDeclared(d, key))
}

// parseObservedAt reads the observed_at of a version, an RFC 3339 time as the CLI's
// --observed-at takes it: errs.Invalid with field observed_at and rule rfc3339, and
// never the value. That it is not the zero time, and its truncation to
// microseconds, are the service's.
func parseObservedAt(op, s string) (*time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return nil, errs.InvalidField(op, "observed_at", "rfc3339")
	}
	return &t, nil
}

func (a *api) recordVersion(w http.ResponseWriter, r *http.Request, actor tenancy.Actor) {
	const op = "httpapi.recordVersion"
	var doc wire.RecordVersionRequest
	key, err := readKeyed(r, &doc)
	if err == nil {
		err = requireText(op, textField{"label", doc.Label}, textField{"content_hash", doc.ContentHash})
	}
	in := validity.RecordInput{DependencyKey: r.PathValue("key"), Label: doc.Label, Source: validity.Source(doc.Source), IdempotencyKey: key}
	if err == nil {
		in.ContentHash, err = wire.ParseHash(op, "content_hash", doc.ContentHash)
	}
	// A time that is absent stays nil, and the service takes it from its clock: it
	// hashes the request without it, so that a replay is the same request however
	// much time has passed. A time that is given but empty is refused.
	if err == nil && doc.ObservedAt != nil {
		in.ObservedAt, err = parseObservedAt(op, *doc.ObservedAt)
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	v, err := a.svc.Validity.RecordVersion(r.Context(), actor, in)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, wire.NewVersion(v, key))
}

// validateRequired reports the first of the fields of a validation that the CLI takes
// for a flag that was not given, in the order of the document: the revision, which is
// a pointer so that a 0 is not a missing one, the hash and the result, each entry of
// the checks and the rationale. A missing list of checks is an empty one. The rest,
// the format of every field and whether the checks are the declared dependencies at
// their latest sequences, is the service's check.
func validateRequired(op string, doc *wire.ValidateRequest) error {
	if doc.RevisionNo == nil {
		return errs.InvalidField(op, "revision_no", "required")
	}
	if err := requireText(op, textField{"content_hash", doc.ContentHash}, textField{"result", doc.Result}); err != nil {
		return err
	}
	for _, c := range doc.Checks {
		if err := requireText(op, textField{"checks.dependency_key", c.DependencyKey}); err != nil {
			return err
		}
		if c.Seq == nil {
			return errs.InvalidField(op, "checks.seq", "required")
		}
	}
	return requireText(op, textField{"rationale", doc.Rationale})
}

// validateError names, in an error of validity.Validate, the fields of the request
// document: the service speaks of the versions that were "checked", which the client
// sent as checks. The other fields it names, such as revision_no or content_hash, are
// the request's own. The checked_seq and latest_seq of the details of a stale version
// are values, and stay.
func validateError(err error) error {
	return renameFields(err, map[string]string{
		"checked": "checks", "checked.dependency_key": "checks.dependency_key", "checked.seq": "checks.seq",
	})
}

func (a *api) recordValidation(w http.ResponseWriter, r *http.Request, actor tenancy.Actor) {
	const op = "httpapi.recordValidation"
	var doc wire.ValidateRequest
	key, err := readKeyed(r, &doc)
	if err == nil {
		err = validateRequired(op, &doc)
	}
	var hash [32]byte
	if err == nil {
		hash, err = wire.ParseHash(op, "content_hash", doc.ContentHash)
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	in := validity.ValidateInput{
		SubjectKey: r.PathValue("subject"), RevisionNo: *doc.RevisionNo, ContentHash: hash,
		Result: validity.Result(doc.Result), Rationale: doc.Rationale, IdempotencyKey: key,
	}
	for _, c := range doc.Checks {
		in.Checked = append(in.Checked, validity.CheckedVersion{DependencyKey: c.DependencyKey, Seq: *c.Seq})
	}
	v, err := a.svc.Validity.Validate(r.Context(), actor, in)
	if err != nil {
		fail(w, r, validateError(err))
		return
	}
	writeJSON(w, http.StatusOK, wire.NewValidation(v, key))
}

// scanRevalidation takes no key, since a scan is naturally idempotent, and no body
// (09 §9.4): the Idempotency-Key header is ignored.
func (a *api) scanRevalidation(w http.ResponseWriter, r *http.Request, actor tenancy.Actor) {
	_, err := queryParams(r)
	if err == nil {
		err = requireNoBody(r)
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	res, err := a.svc.Validity.Scan(r.Context(), actor)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, wire.NewScan(res))
}

// listRevalidationItems lists every item, or those of one state. An empty state is
// refused, not taken for every state as the CLI's --state "" is: in a URL it is a
// mistake more often than a request, and the default is no parameter at all.
func (a *api) listRevalidationItems(w http.ResponseWriter, r *http.Request, actor tenancy.Actor) {
	const op = "httpapi.listRevalidationItems"
	var filter validity.ItemFilter
	q, err := queryParams(r, "state")
	if err == nil && q.Has("state") {
		if filter.State = validity.ItemState(q.Get("state")); filter.State == "" {
			err = errs.InvalidField(op, "state", ruleItemState)
		}
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	items, err := a.svc.Validity.ListItems(r.Context(), actor, filter)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, wire.NewItems(items))
}
