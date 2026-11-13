package validity_test

import (
	"fmt"
	"testing"

	"github.com/anhanavn/cohivela/internal/decision"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/tenancy"
	"github.com/anhanavn/cohivela/internal/tenancy/tenancytest"
	"github.com/anhanavn/cohivela/internal/validity"

	"github.com/jackc/pgx/v5"
)

func (f fixture) scan(t testing.TB, actor tenancy.Actor) validity.ScanResult {
	t.Helper()
	r, err := f.validity.Scan(postgrestest.Context(t), actor)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	return r
}

func counts(r validity.ScanResult) string {
	return fmt.Sprintf("records=%d created=%d resolved=%d obsolete=%d", r.Records, r.Created, r.Resolved, r.Obsolete)
}

// state reads the record's derived validity through the exported read
// function, in a snapshot, as the brief will.
func (f fixture) state(t testing.TB, subject string) validity.Assessment {
	t.Helper()
	var a validity.Assessment
	err := postgres.InReadTx(postgrestest.Context(t), f.env.Pool, func(tx pgx.Tx) error {
		rec, err := decision.RecordBySubject(postgrestest.Context(t), tx, f.human.WorkspaceID, subject)
		if err != nil {
			return err
		}
		a, err = validity.Assess(postgrestest.Context(t), tx, f.human.WorkspaceID, rec.ID, rec.AcceptedRevisionNo)
		return err
	})
	if err != nil {
		t.Fatalf("assess: %v", err)
	}
	return a
}

func (f fixture) items(t testing.TB, state validity.ItemState) []validity.Item {
	t.Helper()
	items, err := f.validity.ListItems(postgrestest.Context(t), f.agent, validity.ItemFilter{State: state})
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	return items
}

func (f fixture) validate(t testing.TB, in validity.ValidateInput) {
	t.Helper()
	if _, err := f.validity.Validate(postgrestest.Context(t), f.human, in); err != nil {
		t.Fatalf("validate: %v", err)
	}
}

func seqOf(p *int) string {
	if p == nil {
		return "-"
	}
	return fmt.Sprint(*p)
}

// TestIntegrationScanRoutesChangesThroughTheirLifecycle walks one dependency
// through a change, a revert, the change returning and a validation (§3.4).
func TestIntegrationScanRoutesChangesThroughTheirLifecycle(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	subject, r := f.accepted(t, f.human)
	dep := f.key("contract")
	f.declare(t, f.human, subject, dep)
	if got := f.state(t, subject).State; got != validity.StateUnknown {
		t.Fatalf("state before any validation = %s, want unknown", got)
	}
	v1 := f.record(t, f.human, dep, 1)
	f.validate(t, validateInput(subject, r, validity.CheckedVersion{DependencyKey: dep, Seq: 1}))
	if got := f.state(t, subject).State; got != validity.StateCurrent {
		t.Fatalf("state after validating v1 = %s, want current", got)
	}
	if got := counts(f.scan(t, f.service)); got != "records=1 created=0 resolved=0 obsolete=0" {
		t.Errorf("scan of a current record = %s, want nothing created", got)
	}

	// A change is recorded: needs revalidation, but only the scan opens an item.
	f.record(t, f.service, dep, 2)
	if a := f.state(t, subject); a.State != validity.StateNeedsRevalidation || len(a.Fingerprints) != 1 {
		t.Fatalf("state after v2 = %s %v, want needs_revalidation with one fingerprint", a.State, a.Fingerprints)
	}
	if n := len(f.items(t, "")); n != 0 {
		t.Fatalf("items after recording = %d, want 0: recording is not routing", n)
	}
	if got := counts(f.scan(t, f.human)); got != "records=1 created=1 resolved=0 obsolete=0" {
		t.Fatalf("first scan = %s, want one item", got)
	}
	open := f.items(t, validity.ItemOpen)
	it := open[0]
	if it.DecisionID != r.DecisionID || it.DependencyKey != dep || it.AcceptedRevisionNo != 1 || seqOf(it.ValidatedSeq) != "1" || seqOf(it.LatestSeq) != "2" ||
		it.OwnerID != f.human.PrincipalID || it.Fingerprint != validity.FingerprintOf(dep, v1.ContentHash, [32]byte{2}) {
		t.Fatalf("item = %+v, want v1→v2 of the dependency for the owner", it)
	}
	if got := counts(f.scan(t, f.human)); got != "records=1 created=0 resolved=0 obsolete=0" {
		t.Errorf("second scan = %s, want no duplicate", got)
	}

	// Reverted to v1's content under seq 3: current again, the item is obsolete.
	f.record(t, f.human, dep, 1)
	if got := counts(f.scan(t, f.human)); got != "records=1 created=0 resolved=0 obsolete=1" {
		t.Errorf("scan after the revert = %s, want the item obsolete", got)
	}
	// The change comes back under seq 4: a new item, the owner is told again.
	f.record(t, f.human, dep, 2)
	if got := counts(f.scan(t, f.human)); got != "records=1 created=1 resolved=0 obsolete=0" {
		t.Errorf("scan after the change returned = %s, want a new item", got)
	}
	// Validated at seq 4, even as unsupported: the item is resolved, validity invalidated.
	in := validateInput(subject, r, validity.CheckedVersion{DependencyKey: dep, Seq: 4})
	in.Result = validity.ResultUnsupported
	f.validate(t, in)
	if got := counts(f.scan(t, f.human)); got != "records=1 created=0 resolved=1 obsolete=0" {
		t.Errorf("scan after validation = %s, want the item resolved", got)
	}
	if got := f.state(t, subject).State; got != validity.StateInvalidated {
		t.Errorf("state = %s, want invalidated", got)
	}

	all := f.items(t, "")
	var log []string
	for _, it := range all {
		log = append(log, fmt.Sprintf("%s:%s %s→%s", it.State, it.CloseRule, seqOf(it.ValidatedSeq), seqOf(it.LatestSeq)))
		if it.State != validity.ItemOpen && it.ClosedAt == nil {
			t.Errorf("closed item %+v has no close time", it)
		}
	}
	if got := fmt.Sprint(log); got != "[obsolete:fingerprint_gone 1→2 resolved:validated 1→4]" {
		t.Errorf("items = %s, want the obsolete v1→v2 item and the resolved v1→v4 item", got)
	}
	var transitions int
	if err := f.env.Pool.QueryRow(postgrestest.Context(t), `SELECT count(*) FROM revalidation_item_transitions
		WHERE workspace_id = $1 AND actor_id = $2`, f.human.WorkspaceID, f.human.PrincipalID).Scan(&transitions); err != nil || transitions != 4 {
		t.Errorf("transitions logged by the human = (%d, %v), want 4 (two opened, two closed)", transitions, err)
	}
}

func TestIntegrationScanObsoletesItemsOfAnOlderAcceptedRevision(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	subject, r1 := f.accepted(t, f.human)
	dep := f.key("contract")
	f.declare(t, f.human, subject, dep)
	f.record(t, f.human, dep, 1)
	f.validate(t, validateInput(subject, r1, validity.CheckedVersion{DependencyKey: dep, Seq: 1}))
	f.record(t, f.human, dep, 2)
	f.scan(t, f.human)

	r2, err := f.decisions.Propose(postgrestest.Context(t), f.agent, f.proposal(subject, 1, f.human))
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	if _, err := f.decisions.Decide(postgrestest.Context(t), f.human, decision.DecideInput{SubjectKey: subject, RevisionNo: 2, ContentHash: r2.ContentHash,
		Outcome: decision.OutcomeAccept, IdempotencyKey: tenancytest.NewKey()}); err != nil {
		t.Fatalf("accept revision 2: %v", err)
	}
	if got := f.state(t, subject).State; got != validity.StateUnknown {
		t.Errorf("state after a new acceptance = %s, want unknown: validations bind to their revision", got)
	}
	if got := counts(f.scan(t, f.human)); got != "records=1 created=0 resolved=0 obsolete=1" {
		t.Errorf("scan = %s, want the old item obsolete and none created (no validation of revision 2)", got)
	}
	if items := f.items(t, validity.ItemObsolete); len(items) != 1 || items[0].CloseRule != validity.RuleNewAcceptedRevision {
		t.Errorf("obsolete items = %+v, want one closed by new_accepted_revision", items)
	}
}

func TestIntegrationScanRoutesADependencyDeclaredLater(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	subject, r := f.accepted(t, f.human)
	a, b := f.key("contract"), f.key("contract")
	f.declare(t, f.human, subject, a)
	f.record(t, f.human, a, 1)
	f.validate(t, validateInput(subject, r, validity.CheckedVersion{DependencyKey: a, Seq: 1}))
	f.declare(t, f.human, subject, b) // no version yet
	if got := counts(f.scan(t, f.human)); got != "records=1 created=1 resolved=0 obsolete=0" {
		t.Fatalf("scan = %s, want an item for the uncovered dependency", got)
	}
	if it := f.items(t, validity.ItemOpen)[0]; it.DependencyKey != b || it.ValidatedSeq != nil || it.LatestSeq != nil {
		t.Errorf("item = %+v, want b, not checked, no version", it)
	}
	f.record(t, f.human, b, 5)
	if got := counts(f.scan(t, f.human)); got != "records=1 created=1 resolved=0 obsolete=1" {
		t.Errorf("scan after b's first version = %s, want the old item obsolete and a new one", got)
	}
	f.validate(t, validateInput(subject, r, validity.CheckedVersion{DependencyKey: a, Seq: 1}, validity.CheckedVersion{DependencyKey: b, Seq: 1}))
	if got := counts(f.scan(t, f.human)); got != "records=1 created=0 resolved=1 obsolete=0" {
		t.Errorf("scan after validation = %s, want resolved", got)
	}
	if got := f.state(t, subject).State; got != validity.StateCurrent {
		t.Errorf("state = %s, want current", got)
	}
}

func TestIntegrationScanAndListAuthority(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	subject, r := f.accepted(t, f.human)
	dep := f.key("contract")
	f.declare(t, f.human, subject, dep)
	f.record(t, f.human, dep, 1)
	f.validate(t, validateInput(subject, r, validity.CheckedVersion{DependencyKey: dep, Seq: 1}))
	f.record(t, f.human, dep, 2)

	robot := f.agent
	robot.Kind = "robot"
	for _, actor := range []tenancy.Actor{f.agent, robot} {
		f.refused(t, func() error { _, err := f.validity.Scan(postgrestest.Context(t), actor); return err }, errs.Forbidden, "")
	}
	var items int
	if err := f.env.Pool.QueryRow(postgrestest.Context(t), `SELECT count(*) FROM revalidation_items WHERE workspace_id = $1`, f.human.WorkspaceID).Scan(&items); err != nil || items != 0 {
		t.Errorf("items after refused scans = (%d, %v), want 0", items, err)
	}
	f.scan(t, f.service)
	for _, actor := range []tenancy.Actor{f.human, f.agent, f.service} {
		if got, err := f.validity.ListItems(postgrestest.Context(t), actor, validity.ItemFilter{}); err != nil || len(got) != 1 {
			t.Errorf("%s lists = (%d, %v), want 1", actor.Kind, len(got), err)
		}
	}
	_, err := f.validity.ListItems(postgrestest.Context(t), f.human, validity.ItemFilter{State: "snoozed"})
	requireKind(t, err, errs.Invalid, "field=state")
	if got := f.items(t, validity.ItemResolved); len(got) != 0 {
		t.Errorf("resolved items = %d, want 0", len(got))
	}
}

func TestIntegrationScanIsScopedToTheWorkspace(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	subject, r := f.accepted(t, f.human)
	dep := f.key("contract")
	f.declare(t, f.human, subject, dep)
	f.record(t, f.human, dep, 1)
	f.validate(t, validateInput(subject, r, validity.CheckedVersion{DependencyKey: dep, Seq: 1}))
	f.record(t, f.human, dep, 2)
	mine := f.rows(t, f.human.WorkspaceID)
	if got := counts(f.scan(t, f.otherHuman)); got != "records=0 created=0 resolved=0 obsolete=0" {
		t.Errorf("scan of another workspace = %s, want nothing", got)
	}
	if got, err := f.validity.ListItems(postgrestest.Context(t), f.otherHuman, validity.ItemFilter{}); err != nil || len(got) != 0 {
		t.Errorf("other workspace lists = (%d, %v), want 0", len(got), err)
	}
	if after := f.rows(t, f.human.WorkspaceID); after != mine {
		t.Errorf("rows = %s, want %s", after, mine)
	}
}

// TestIntegrationConcurrentScansOpenOneItem races two scans over the same
// change (TEST-CONC-01): both succeed, one item exists, one was created.
func TestIntegrationConcurrentScansOpenOneItem(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	subject, r := f.accepted(t, f.human)
	dep := f.key("contract")
	f.declare(t, f.human, subject, dep)
	f.record(t, f.human, dep, 1)
	f.validate(t, validateInput(subject, r, validity.CheckedVersion{DependencyKey: dep, Seq: 1}))
	f.record(t, f.human, dep, 2)

	var a, b validity.ScanResult
	errA, errB := postgrestest.Race(
		func() error { var err error; a, err = f.validity.Scan(postgrestest.Context(t), f.human); return err },
		func() error { var err error; b, err = f.validity.Scan(postgrestest.Context(t), f.service); return err })
	if errA != nil || errB != nil {
		t.Fatalf("errors = (%v, %v), want both nil", errA, errB)
	}
	if a.Created+b.Created != 1 || len(f.items(t, validity.ItemOpen)) != 1 {
		t.Errorf("created = %d + %d, open items = %d, want exactly one", a.Created, b.Created, len(f.items(t, validity.ItemOpen)))
	}

	// Two scans closing the same item: one closes it, the other finds it closed.
	f.validate(t, validateInput(subject, r, validity.CheckedVersion{DependencyKey: dep, Seq: 2}))
	errA, errB = postgrestest.Race(
		func() error { var err error; a, err = f.validity.Scan(postgrestest.Context(t), f.human); return err },
		func() error { var err error; b, err = f.validity.Scan(postgrestest.Context(t), f.service); return err })
	if errA != nil || errB != nil {
		t.Fatalf("closing errors = (%v, %v), want both nil", errA, errB)
	}
	if a.Resolved+b.Resolved != 1 || len(f.items(t, validity.ItemResolved)) != 1 {
		t.Errorf("resolved = %d + %d, want exactly one", a.Resolved, b.Resolved)
	}
}
