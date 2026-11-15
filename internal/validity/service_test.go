package validity_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/decision"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/tenancy"
	"github.com/anhanavn/cohivela/internal/tenancy/tenancytest"
	"github.com/anhanavn/cohivela/internal/validity"
)

// canary marks content, including subject and dependency keys; it must never
// appear in an error (TEST-NEG-08).
const canary = "canary-validity-content-4"

type fixture struct {
	env                   tenancytest.Env
	decisions             *decision.Service
	validity              *validity.Service
	human, agent, service tenancy.Actor
	otherHuman            tenancy.Actor
}

func newFixture(t testing.TB) fixture {
	t.Helper()
	env := tenancytest.NewEnv(t)
	_, human := env.Workspace(t)
	_, other := env.Workspace(t)
	return fixture{env: env, decisions: decision.NewService(env.Pool, env.Clock, env.IDs), validity: validity.NewService(env.Pool, env.Clock, env.IDs),
		human: human, agent: env.Principal(t, human, tenancy.KindAgent), service: env.Principal(t, human, tenancy.KindService), otherHuman: other}
}

// key returns a fresh subject or dependency key carrying the canary.
func (f fixture) key(prefix string) string {
	return prefix + ":" + canary + "-" + f.env.IDs.New().String()
}

func (f fixture) proposal(subject string, expected int, owner tenancy.Actor) decision.ProposeInput {
	in := decision.ProposeInput{SubjectKey: subject, ExpectedLatestRevision: expected, Title: "T " + canary, Context: "C " + canary,
		Chosen: decision.Option{Key: "redis", Summary: "S " + canary, Rationale: "R " + canary}, IdempotencyKey: tenancytest.NewKey()}
	if expected == 0 {
		id := owner.PrincipalID
		in.OwnerID = &id
	}
	return in
}

// accepted creates a record in the actor's workspace whose revision 1 a human accepted.
func (f fixture) accepted(t testing.TB, human tenancy.Actor) (string, decision.ProposeResult) {
	t.Helper()
	subject := f.key("storage")
	ctx := postgrestest.Context(t)
	r, err := f.decisions.Propose(ctx, human, f.proposal(subject, 0, human))
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	if _, err := f.decisions.Decide(ctx, human, decision.DecideInput{SubjectKey: subject, RevisionNo: r.RevisionNo, ContentHash: r.ContentHash,
		Outcome: decision.OutcomeAccept, IdempotencyKey: tenancytest.NewKey()}); err != nil {
		t.Fatalf("accept: %v", err)
	}
	return subject, r
}

func (f fixture) declare(t testing.TB, actor tenancy.Actor, subject, dep string) validity.Declaration {
	t.Helper()
	d, err := f.validity.Declare(postgrestest.Context(t), actor, validity.DeclareInput{SubjectKey: subject, DependencyKey: dep, IdempotencyKey: tenancytest.NewKey()})
	if err != nil {
		t.Fatalf("declare: %v", err)
	}
	return d
}

func recordInput(dep string, hash byte) validity.RecordInput {
	return validity.RecordInput{DependencyKey: dep, Label: "v " + canary, ContentHash: [32]byte{hash}, IdempotencyKey: tenancytest.NewKey()}
}

func (f fixture) record(t testing.TB, actor tenancy.Actor, dep string, hash byte) validity.Version {
	t.Helper()
	v, err := f.validity.RecordVersion(postgrestest.Context(t), actor, recordInput(dep, hash))
	if err != nil {
		t.Fatalf("record version: %v", err)
	}
	return v
}

func validateInput(subject string, r decision.ProposeResult, checked ...validity.CheckedVersion) validity.ValidateInput {
	return validity.ValidateInput{SubjectKey: subject, RevisionNo: r.RevisionNo, ContentHash: r.ContentHash, Result: validity.ResultSupported,
		Rationale: "Checked " + canary, Checked: checked, IdempotencyKey: tenancytest.NewKey()}
}

// rows sums up a workspace's validity state: catalog keys and their latest
// sequences, versions, declarations, validations, checks and idempotency
// claims. Assertion-only SELECT.
func (f fixture) rows(t testing.TB, ws uuid.UUID) string {
	t.Helper()
	var deps, seqs, versions, decls, obs, checks, claims int
	err := postgrestest.In(f.env.Pool, ws).QueryRow(postgrestest.Context(t), `SELECT
		(SELECT count(*) FROM dependencies WHERE workspace_id = $1),
		(SELECT coalesce(sum(latest_seq), 0) FROM dependencies WHERE workspace_id = $1),
		(SELECT count(*) FROM dependency_versions WHERE workspace_id = $1),
		(SELECT count(*) FROM decision_dependencies WHERE workspace_id = $1),
		(SELECT count(*) FROM validation_observations WHERE workspace_id = $1),
		(SELECT count(*) FROM validation_checks WHERE workspace_id = $1),
		(SELECT count(*) FROM idempotency_keys WHERE workspace_id = $1)`, ws).Scan(&deps, &seqs, &versions, &decls, &obs, &checks, &claims)
	if err != nil {
		t.Fatalf("count validity rows: %v", err)
	}
	return fmt.Sprintf("deps=%d seqs=%d versions=%d declarations=%d validations=%d checks=%d claims=%d", deps, seqs, versions, decls, obs, checks, claims)
}

func requireKind(t testing.TB, err error, kind errs.Kind, detail string) {
	t.Helper()
	if errs.KindOf(err) != kind {
		t.Fatalf("error = %v, want kind %q", err, kind)
	}
	if detail != "" && !strings.Contains(err.Error(), detail) {
		t.Errorf("error = %v, want %s", err, detail)
	}
	if strings.Contains(err.Error(), canary) {
		t.Errorf("error = %v leaks content", err)
	}
}

// refused runs call and requires the error kind and detail with nothing
// written in the fixture's workspace (TEST-NEG-04).
func (f fixture) refused(t testing.TB, call func() error, kind errs.Kind, detail string) {
	t.Helper()
	before := f.rows(t, f.human.WorkspaceID)
	requireKind(t, call(), kind, detail)
	if after := f.rows(t, f.human.WorkspaceID); after != before {
		t.Errorf("rows = %s, want %s: nothing written, key unclaimed", after, before)
	}
}

func TestIntegrationDeclareLinksARecordToADependency(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	subject, r := f.accepted(t, f.human)
	dep := f.key("contract")
	d := f.declare(t, f.human, subject, dep)
	if d.DecisionID != r.DecisionID || d.DependencyKey != dep || d.DeclaredBy != f.human.PrincipalID || d.DeclaredAt.IsZero() {
		t.Fatalf("declaration = %+v, want the record, the key and the human", d)
	}
	// Declaring needs no accepted revision and creates the catalog key without a version.
	open := f.key("storage")
	if _, err := f.decisions.Propose(postgrestest.Context(t), f.agent, f.proposal(open, 0, f.human)); err != nil {
		t.Fatalf("propose: %v", err)
	}
	f.declare(t, f.human, open, dep)
	var kind string
	var latest int
	if err := postgrestest.In(f.env.Pool, f.human.WorkspaceID).QueryRow(postgrestest.Context(t), `SELECT kind, latest_seq FROM dependencies WHERE workspace_id = $1 AND dependency_key = $2`,
		f.human.WorkspaceID, dep).Scan(&kind, &latest); err != nil || kind != "contract" || latest != 0 {
		t.Errorf("catalog row = (%q, %d, %v), want a contract with latest_seq 0", kind, latest, err)
	}
}

func TestIntegrationDeclareRefusesAndWritesNothing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	subject, _ := f.accepted(t, f.human)
	dep := f.key("contract")
	f.declare(t, f.human, subject, dep)
	forged := f.agent
	forged.Kind = tenancy.KindHuman
	in := func(subject, dep string) validity.DeclareInput {
		return validity.DeclareInput{SubjectKey: subject, DependencyKey: dep, IdempotencyKey: tenancytest.NewKey()}
	}
	tests := []struct {
		name   string
		actor  tenancy.Actor
		in     validity.DeclareInput
		kind   errs.Kind
		detail string
	}{
		{"already declared", f.human, in(subject, dep), errs.Conflict, "rule=already_declared"},
		{"subject without a record", f.human, in(f.key("storage"), dep), errs.NotFound, "rule=no_record_for_subject"},
		{"actor whose principal is not human", forged, in(subject, f.key("contract")), errs.Invalid, "rule=human_principal_in_workspace"},
		{"agent", f.agent, in(subject, f.key("contract")), errs.Forbidden, ""},
		{"service", f.service, in(subject, f.key("contract")), errs.Forbidden, ""},
		{"malformed dependency key", f.human, in(subject, "Contract"), errs.Invalid, "field=dependency_key"},
		{"missing idempotency key", f.human, validity.DeclareInput{SubjectKey: subject, DependencyKey: dep}, errs.Invalid, "field=idempotency_key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f.refused(t, func() error { _, err := f.validity.Declare(postgrestest.Context(t), tt.actor, tt.in); return err }, tt.kind, tt.detail)
		})
	}
}

func TestIntegrationRecordVersionAppendsGapFreeSequences(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	dep := f.key("contract")
	v1 := f.record(t, f.human, dep, 1)
	v2 := f.record(t, f.service, dep, 2)
	v3 := f.record(t, f.human, dep, 1) // a revert to v1's content is a new version
	if v1.Seq != 1 || v2.Seq != 2 || v3.Seq != 3 || v3.ContentHash != v1.ContentHash {
		t.Fatalf("sequences = %d, %d, %d, want 1, 2, 3 with the reverted hash", v1.Seq, v2.Seq, v3.Seq)
	}
	if v1.Source != validity.SourceManual || v1.RecordedBy != f.human.PrincipalID || v2.RecordedBy != f.service.PrincipalID ||
		!v1.ObservedAt.Equal(v1.RecordedAt) || v1.Label != "v "+canary {
		t.Errorf("version 1 = %+v, want manual, recorded by the human, observed when recorded", v1)
	}

	observed := time.Date(2025, 3, 1, 12, 0, 0, 123456789, time.FixedZone("ICT", 7*3600))
	in := recordInput(dep, 4)
	in.ObservedAt, in.Source = &observed, validity.SourceFixture
	v4, err := f.validity.RecordVersion(postgrestest.Context(t), f.human, in)
	if want := observed.UTC().Truncate(time.Microsecond); err != nil || v4.Seq != 4 || !v4.ObservedAt.Equal(want) || v4.Source != validity.SourceFixture {
		t.Errorf("version 4 = (%+v, %v), want seq 4 observed at %v from a fixture", v4, err, want)
	}

	// Another workspace has its own catalog: the same key starts at 1.
	other := f.record(t, f.otherHuman, dep, 9)
	if other.Seq != 1 {
		t.Errorf("same key in another workspace = seq %d, want 1", other.Seq)
	}
}

func TestIntegrationRecordVersionRefusesAndWritesNothing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	dep := f.key("contract")
	f.record(t, f.human, dep, 1)
	zero := time.Time{}
	tests := []struct {
		name   string
		actor  tenancy.Actor
		change func(*validity.RecordInput)
		kind   errs.Kind
		detail string
	}{
		{"agent", f.agent, func(*validity.RecordInput) {}, errs.Forbidden, ""},
		{"empty label", f.human, func(in *validity.RecordInput) { in.Label = "" }, errs.Invalid, "field=label"},
		{"label over 200 characters", f.human, func(in *validity.RecordInput) { in.Label = canary + strings.Repeat("é", 200) }, errs.Invalid, "rule=max_chars"},
		{"zero hash", f.human, func(in *validity.RecordInput) { in.ContentHash = [32]byte{} }, errs.Invalid, "field=content_hash"},
		{"zero observed time", f.human, func(in *validity.RecordInput) { in.ObservedAt = &zero }, errs.Invalid, "field=observed_at"},
		{"unknown source", f.human, func(in *validity.RecordInput) { in.Source = "detected" }, errs.Invalid, "field=source"},
		{"malformed key", f.human, func(in *validity.RecordInput) { in.DependencyKey = "a b" }, errs.Invalid, "field=dependency_key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := recordInput(dep, 2)
			tt.change(&in)
			f.refused(t, func() error { _, err := f.validity.RecordVersion(postgrestest.Context(t), tt.actor, in); return err }, tt.kind, tt.detail)
		})
	}
}

func TestIntegrationLabelLimitIsInclusive(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	in := recordInput(f.key("contract"), 1)
	in.Label = strings.Repeat("é", validity.MaxLabelChars)
	if _, err := f.validity.RecordVersion(postgrestest.Context(t), f.human, in); err != nil {
		t.Errorf("label of %d characters: %v, want nil", validity.MaxLabelChars, err)
	}
}

func TestIntegrationConcurrentRecordersGetDistinctSequences(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("key exists %t", existing), func(t *testing.T) {
			dep := f.key("contract")
			base := 0
			if existing {
				base = f.record(t, f.human, dep, 1).Seq
			}
			var mu sync.Mutex
			var seqs []int
			call := func(actor tenancy.Actor, hash byte) func() error {
				return func() error {
					v, err := f.validity.RecordVersion(postgrestest.Context(t), actor, recordInput(dep, hash))
					mu.Lock()
					seqs = append(seqs, v.Seq)
					mu.Unlock()
					return err
				}
			}
			if errA, errB := postgrestest.Race(call(f.human, 2), call(f.service, 3)); errA != nil || errB != nil {
				t.Fatalf("errors = (%v, %v), want both nil", errA, errB)
			}
			if seqs[0]+seqs[1] != 2*base+3 || seqs[0] == seqs[1] {
				t.Errorf("sequences = %v, want %d and %d", seqs, base+1, base+2)
			}
			var latest, versions int
			if err := postgrestest.In(f.env.Pool, f.human.WorkspaceID).QueryRow(postgrestest.Context(t), `SELECT d.latest_seq, (SELECT count(*) FROM dependency_versions v
				WHERE v.workspace_id = d.workspace_id AND v.dependency_key = d.dependency_key)
				FROM dependencies d WHERE d.workspace_id = $1 AND d.dependency_key = $2`, f.human.WorkspaceID, dep).Scan(&latest, &versions); err != nil ||
				latest != base+2 || versions != base+2 {
				t.Errorf("latest_seq, versions = %d, %d (%v), want %d, %d", latest, versions, err, base+2, base+2)
			}
		})
	}
}

func TestIntegrationRecordVersionIsIdempotent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	dep := f.key("contract")
	in := recordInput(dep, 1) // no observed time: the clock's default must not break a retry
	var mu sync.Mutex
	var got []validity.Version
	call := func() error {
		v, err := f.validity.RecordVersion(postgrestest.Context(t), f.service, in)
		mu.Lock()
		got = append(got, v)
		mu.Unlock()
		return err
	}
	if errA, errB := postgrestest.Race(call, call); errA != nil || errB != nil {
		t.Fatalf("errors = (%v, %v), want both nil", errA, errB)
	}
	if !sameVersion(got[0], got[1]) || got[0].Seq != 1 {
		t.Errorf("results = %+v and %+v, want the same version 1", got[0], got[1])
	}
	changed := in
	changed.Label = "Other " + canary
	f.refused(t, func() error {
		_, err := f.validity.RecordVersion(postgrestest.Context(t), f.service, changed)
		return err
	},
		errs.IdempotencyConflict, "operation=dependency.record")
	// A later retry, after another version, still returns version 1.
	f.record(t, f.human, dep, 2)
	if v, err := f.validity.RecordVersion(postgrestest.Context(t), f.service, in); err != nil || !sameVersion(v, got[0]) {
		t.Errorf("late retry = (%+v, %v), want %+v", v, err, got[0])
	}
}

func sameVersion(a, b validity.Version) bool {
	return a.DependencyKey == b.DependencyKey && a.Seq == b.Seq && a.Label == b.Label && a.ContentHash == b.ContentHash &&
		a.ObservedAt.Equal(b.ObservedAt) && a.Source == b.Source && a.RecordedBy == b.RecordedBy && a.RecordedAt.Equal(b.RecordedAt)
}

func TestIntegrationDeclareIsIdempotent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	subject, _ := f.accepted(t, f.human)
	in := validity.DeclareInput{SubjectKey: subject, DependencyKey: f.key("contract"), IdempotencyKey: tenancytest.NewKey()}
	var mu sync.Mutex
	var got []validity.Declaration
	call := func() error {
		d, err := f.validity.Declare(postgrestest.Context(t), f.human, in)
		mu.Lock()
		got = append(got, d)
		mu.Unlock()
		return err
	}
	if errA, errB := postgrestest.Race(call, call); errA != nil || errB != nil {
		t.Fatalf("errors = (%v, %v), want both nil", errA, errB)
	}
	if got[0].DecisionID != got[1].DecisionID || got[0].DependencyKey != got[1].DependencyKey || !got[0].DeclaredAt.Equal(got[1].DeclaredAt) {
		t.Errorf("results = %+v and %+v, want the same declaration", got[0], got[1])
	}
	changed := in
	changed.DependencyKey = f.key("contract")
	f.refused(t, func() error { _, err := f.validity.Declare(postgrestest.Context(t), f.human, changed); return err },
		errs.IdempotencyConflict, "operation=dependency.declare")
	// A different key for the same declaration is a new request: already declared.
	again := in
	again.IdempotencyKey = tenancytest.NewKey()
	f.refused(t, func() error { _, err := f.validity.Declare(postgrestest.Context(t), f.human, again); return err }, errs.Conflict, "rule=already_declared")
}

func TestIntegrationValidateChecksTheLatestDeclaredVersions(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	subject, r := f.accepted(t, f.human)
	a, b := "a:"+f.key("contract"), "b:"+f.key("contract")
	f.declare(t, f.human, subject, b)
	f.declare(t, f.human, subject, a)
	f.record(t, f.human, a, 1)
	va := f.record(t, f.human, a, 2)
	vb := f.record(t, f.service, b, 3)

	// Checked versions in any order; the result lists them by key.
	in := validateInput(subject, r, validity.CheckedVersion{DependencyKey: b, Seq: 1}, validity.CheckedVersion{DependencyKey: a, Seq: 2})
	in.Result = validity.ResultUncertain
	v, err := f.validity.Validate(postgrestest.Context(t), f.human, in)
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	want := []validity.Check{{DependencyKey: a, Seq: 2, ContentHash: va.ContentHash}, {DependencyKey: b, Seq: 1, ContentHash: vb.ContentHash}}
	if v.DecisionID != r.DecisionID || v.RevisionNo != 1 || v.ContentHash != r.ContentHash || v.Result != validity.ResultUncertain ||
		v.Rationale != "Checked "+canary || v.ValidatedBy != f.human.PrincipalID || v.ID == uuid.Nil || fmt.Sprint(v.Checks) != fmt.Sprint(want) {
		t.Fatalf("validation = %+v, want revision 1 of the record, uncertain, checks %v", v, want)
	}

	// A record without declared dependencies can be validated with no checks.
	bare, rb := f.accepted(t, f.human)
	if v, err := f.validity.Validate(postgrestest.Context(t), f.human, validateInput(bare, rb)); err != nil || len(v.Checks) != 0 {
		t.Errorf("validation without dependencies = (%+v, %v), want no checks", v, err)
	}
}

func TestIntegrationValidateRefusesAndWritesNothing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	subject, r1 := f.accepted(t, f.human)
	dep, unrecorded := f.key("contract"), f.key("contract")
	f.declare(t, f.human, subject, dep)
	f.record(t, f.human, dep, 1)
	f.record(t, f.human, dep, 2)
	at := func(seq int) validity.CheckedVersion { return validity.CheckedVersion{DependencyKey: dep, Seq: seq} }

	// A second record: revision 1 accepted, revision 2 proposed and then accepted.
	moved, m1 := f.accepted(t, f.human)
	m2, err := f.decisions.Propose(postgrestest.Context(t), f.agent, f.proposal(moved, 1, f.human))
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	// A third record with nothing accepted.
	proposed := f.key("storage")
	p1, err := f.decisions.Propose(postgrestest.Context(t), f.agent, f.proposal(proposed, 0, f.human))
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	// A fourth record with a declared dependency that has no version.
	empty, e1 := f.accepted(t, f.human)
	f.declare(t, f.human, empty, unrecorded)
	forged := f.agent
	forged.Kind = tenancy.KindHuman

	tests := []struct {
		name   string
		actor  tenancy.Actor
		in     validity.ValidateInput
		kind   errs.Kind
		detail string
	}{
		{"stale sequence", f.human, validateInput(subject, r1, at(1)), errs.RevisionConflict, "latest_seq=2"},
		{"sequence ahead", f.human, validateInput(subject, r1, at(3)), errs.RevisionConflict, "rule=not_latest_version"},
		{"declared dependency missing", f.human, validateInput(subject, r1), errs.Invalid, "rule=declared_dependency_missing"},
		{"undeclared dependency", f.human, validateInput(subject, r1, at(2), validity.CheckedVersion{DependencyKey: unrecorded, Seq: 1}), errs.Invalid, "rule=not_declared"},
		{"declared dependency without a version", f.human, validateInput(empty, e1, validity.CheckedVersion{DependencyKey: unrecorded, Seq: 1}), errs.Invalid, "rule=no_version_recorded"},
		{"content hash of another revision", f.human, func() validity.ValidateInput {
			in := validateInput(subject, r1, at(2))
			in.ContentHash = m1.ContentHash
			return in
		}(), errs.RevisionConflict, "rule=content_changed"},
		{"revision that is not accepted", f.human, validateInput(moved, m2), errs.RevisionConflict, "accepted_revision=1"},
		{"record with nothing accepted", f.human, validateInput(proposed, p1), errs.RevisionConflict, "accepted_revision=none"},
		{"subject without a record", f.human, validateInput(f.key("storage"), r1, at(2)), errs.NotFound, "rule=no_record_for_subject"},
		{"actor whose principal is not human", forged, validateInput(subject, r1, at(2)), errs.Invalid, "rule=human_principal_in_workspace"},
		{"agent", f.agent, validateInput(subject, r1, at(2)), errs.Forbidden, ""},
		{"service", f.service, validateInput(subject, r1, at(2)), errs.Forbidden, ""},
		{"duplicate check", f.human, validateInput(subject, r1, at(2), at(2)), errs.Invalid, "rule=duplicate_dependency"},
		{"empty rationale", f.human, func() validity.ValidateInput {
			in := validateInput(subject, r1, at(2))
			in.Rationale = ""
			return in
		}(), errs.Invalid, "field=rationale"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f.refused(t, func() error { _, err := f.validity.Validate(postgrestest.Context(t), tt.actor, tt.in); return err }, tt.kind, tt.detail)
		})
	}

	// After revision 2 of the second record is accepted, revision 1 is no longer validatable.
	if _, err := f.decisions.Decide(postgrestest.Context(t), f.human, decision.DecideInput{SubjectKey: moved, RevisionNo: 2, ContentHash: m2.ContentHash,
		Outcome: decision.OutcomeAccept, IdempotencyKey: tenancytest.NewKey()}); err != nil {
		t.Fatalf("accept revision 2: %v", err)
	}
	f.refused(t, func() error {
		_, err := f.validity.Validate(postgrestest.Context(t), f.human, validateInput(moved, m1))
		return err
	},
		errs.RevisionConflict, "accepted_revision=2")
}

func TestIntegrationValidityIsScopedToTheWorkspace(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	subject, r := f.accepted(t, f.human)
	dep := f.key("contract")
	f.declare(t, f.human, subject, dep)
	f.record(t, f.human, dep, 1)
	mine, theirs := f.rows(t, f.human.WorkspaceID), f.rows(t, f.otherHuman.WorkspaceID)

	_, err := f.validity.Declare(postgrestest.Context(t), f.otherHuman, validity.DeclareInput{SubjectKey: subject, DependencyKey: dep, IdempotencyKey: tenancytest.NewKey()})
	requireKind(t, err, errs.NotFound, "rule=no_record_for_subject")
	_, err = f.validity.Validate(postgrestest.Context(t), f.otherHuman, validateInput(subject, r, validity.CheckedVersion{DependencyKey: dep, Seq: 1}))
	requireKind(t, err, errs.NotFound, "rule=no_record_for_subject")
	if m, o := f.rows(t, f.human.WorkspaceID), f.rows(t, f.otherHuman.WorkspaceID); m != mine || o != theirs {
		t.Errorf("rows after cross-workspace calls = %s / %s, want %s / %s", m, o, mine, theirs)
	}
}

func TestIntegrationValidateIsIdempotent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	subject, r := f.accepted(t, f.human)
	a, b := f.key("contract"), f.key("contract")
	f.declare(t, f.human, subject, a)
	f.declare(t, f.human, subject, b)
	f.record(t, f.human, a, 1)
	f.record(t, f.human, b, 2)
	in := validateInput(subject, r, validity.CheckedVersion{DependencyKey: a, Seq: 1}, validity.CheckedVersion{DependencyKey: b, Seq: 1})
	var mu sync.Mutex
	var got []validity.Validation
	call := func() error {
		v, err := f.validity.Validate(postgrestest.Context(t), f.human, in)
		mu.Lock()
		got = append(got, v)
		mu.Unlock()
		return err
	}
	if errA, errB := postgrestest.Race(call, call); errA != nil || errB != nil {
		t.Fatalf("errors = (%v, %v), want both nil", errA, errB)
	}
	if !sameValidation(got[0], got[1]) {
		t.Errorf("results = %+v and %+v, want the same validation", got[0], got[1])
	}
	// The checked versions in another order are the same request.
	reordered := in
	reordered.Checked = []validity.CheckedVersion{in.Checked[1], in.Checked[0]}
	if v, err := f.validity.Validate(postgrestest.Context(t), f.human, reordered); err != nil || !sameValidation(v, got[0]) {
		t.Errorf("reordered retry = (%+v, %v), want %+v", v, err, got[0])
	}
	changed := in
	changed.Result = validity.ResultUnsupported
	f.refused(t, func() error { _, err := f.validity.Validate(postgrestest.Context(t), f.human, changed); return err },
		errs.IdempotencyConflict, "operation=validation.record")
}

func sameValidation(a, b validity.Validation) bool {
	return a.ID == b.ID && a.DecisionID == b.DecisionID && a.RevisionNo == b.RevisionNo && a.ContentHash == b.ContentHash && a.Result == b.Result &&
		a.Rationale == b.Rationale && a.ValidatedBy == b.ValidatedBy && a.ValidatedAt.Equal(b.ValidatedAt) && fmt.Sprint(a.Checks) == fmt.Sprint(b.Checks)
}

// TestIntegrationValidateRacesNewerFacts races a validation against a new
// version of its dependency and against the acceptance of a newer revision
// (TEST-CONC-01, TEST-CONC-02). Each serial order has its own outcome.
func TestIntegrationValidateRacesNewerFacts(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	t.Run("new version", func(t *testing.T) {
		subject, r := f.accepted(t, f.human)
		dep := f.key("contract")
		f.declare(t, f.human, subject, dep)
		f.record(t, f.human, dep, 1)
		var v validity.Validation
		var nv validity.Version
		errV, errR := postgrestest.Race(
			func() error {
				var err error
				v, err = f.validity.Validate(postgrestest.Context(t), f.human, validateInput(subject, r, validity.CheckedVersion{DependencyKey: dep, Seq: 1}))
				return err
			},
			func() error {
				var err error
				nv, err = f.validity.RecordVersion(postgrestest.Context(t), f.service, recordInput(dep, 2))
				return err
			})
		if errR != nil || nv.Seq != 2 {
			t.Fatalf("record = (%+v, %v), want version 2 in every order", nv, errR)
		}
		if errV != nil {
			requireKind(t, errV, errs.RevisionConflict, "latest_seq=2")
			return
		}
		if len(v.Checks) != 1 || v.Checks[0].Seq != 1 {
			t.Errorf("validation checks = %+v, want version 1", v.Checks)
		}
	})

	t.Run("newer accepted revision", func(t *testing.T) {
		subject, r1 := f.accepted(t, f.human)
		r2, err := f.decisions.Propose(postgrestest.Context(t), f.agent, f.proposal(subject, 1, f.human))
		if err != nil {
			t.Fatalf("propose: %v", err)
		}
		errV, errD := postgrestest.Race(
			func() error {
				_, err := f.validity.Validate(postgrestest.Context(t), f.human, validateInput(subject, r1))
				return err
			},
			func() error {
				_, err := f.decisions.Decide(postgrestest.Context(t), f.human, decision.DecideInput{SubjectKey: subject, RevisionNo: 2,
					ContentHash: r2.ContentHash, Outcome: decision.OutcomeAccept, IdempotencyKey: tenancytest.NewKey()})
				return err
			})
		if errD != nil {
			t.Fatalf("accept revision 2: %v, want success in every order", errD)
		}
		if errV != nil {
			requireKind(t, errV, errs.RevisionConflict, "accepted_revision=2")
		}
	})
}

// TestIntegrationIdempotencyKeysAreScoped reuses one key with a second
// allowed principal and for another operation: each is a separate claim with
// its own effect (TEST-CONC-03).
func TestIntegrationIdempotencyKeysAreScoped(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	second := f.env.Principal(t, f.human, tenancy.KindHuman)
	key := tenancytest.NewKey()
	subject, r := f.accepted(t, f.human)
	dep := f.key("contract")

	d1, err := f.validity.Declare(postgrestest.Context(t), f.human, validity.DeclareInput{SubjectKey: subject, DependencyKey: dep, IdempotencyKey: key})
	if err != nil || d1.DeclaredBy != f.human.PrincipalID {
		t.Fatalf("declare = (%+v, %v)", d1, err)
	}
	other, _ := f.accepted(t, f.human)
	if d2, err := f.validity.Declare(postgrestest.Context(t), second, validity.DeclareInput{SubjectKey: other, DependencyKey: dep, IdempotencyKey: key}); err != nil || d2.DeclaredBy != second.PrincipalID {
		t.Errorf("same key, second human, declare = (%+v, %v), want that human's declaration", d2, err)
	}

	rec := recordInput(dep, 1)
	rec.IdempotencyKey = key
	v1, err := f.validity.RecordVersion(postgrestest.Context(t), f.human, rec) // same human, another operation
	if err != nil || v1.Seq != 1 {
		t.Fatalf("same key, record = (%+v, %v), want version 1", v1, err)
	}
	if v2, err := f.validity.RecordVersion(postgrestest.Context(t), f.service, rec); err != nil || v2.Seq != 2 || v2.RecordedBy != f.service.PrincipalID {
		t.Errorf("same key, service, record = (%+v, %v), want version 2", v2, err)
	}

	in := validateInput(subject, r, validity.CheckedVersion{DependencyKey: dep, Seq: 2})
	in.IdempotencyKey = key
	val1, err := f.validity.Validate(postgrestest.Context(t), f.human, in) // same human, a third operation
	if err != nil {
		t.Fatalf("same key, validate: %v", err)
	}
	if val2, err := f.validity.Validate(postgrestest.Context(t), second, in); err != nil || val2.ID == val1.ID || val2.ValidatedBy != second.PrincipalID {
		t.Errorf("same key, second human, validate = (%+v, %v), want a separate validation", val2, err)
	}
}

// TestIntegrationValidateWaitsForWritersOnItsLocks forces the interleaving
// that the FOR SHARE locks exist for (TEST-CONC-04): a test-held transaction
// locks the record or a declared dependency as a writer would, Validate must
// block on it, and it proceeds once the writer ends.
func TestIntegrationValidateWaitsForWritersOnItsLocks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, tt := range []struct {
		name, lock string
		byDep      bool
	}{
		{"declared dependency", `SELECT 1 FROM dependencies WHERE workspace_id = $1 AND dependency_key = $2 FOR UPDATE`, true},
		{"decision record", `SELECT 1 FROM decision_records WHERE workspace_id = $1 AND subject_key = $2 FOR UPDATE`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			subject, r := f.accepted(t, f.human)
			dep := f.key("contract")
			f.declare(t, f.human, subject, dep)
			f.record(t, f.human, dep, 1)
			ctx := postgrestest.Context(t)

			writer, err := postgrestest.In(f.env.Pool, f.human.WorkspaceID).Begin(ctx)
			if err != nil {
				t.Fatalf("begin: %v", err)
			}
			defer func() { _ = writer.Rollback(ctx) }() // the writer only holds a lock
			var writerPID int
			if err := writer.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&writerPID); err != nil {
				t.Fatalf("pid: %v", err)
			}
			target := subject
			if tt.byDep {
				target = dep
			}
			if _, err := writer.Exec(ctx, tt.lock, f.human.WorkspaceID, target); err != nil {
				t.Fatalf("lock: %v", err)
			}

			done := make(chan error, 1)
			go func() {
				_, err := f.validity.Validate(ctx, f.human, validateInput(subject, r, validity.CheckedVersion{DependencyKey: dep, Seq: 1}))
				done <- err
			}()
			// Poll the server until a backend waits on the writer; no sleeping (TEST-GEN-07).
			for blocked := 0; blocked == 0; {
				select {
				case err := <-done:
					t.Fatalf("Validate finished (%v) while the writer held its lock, want it to wait", err)
				default:
				}
				if err := f.env.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY (pg_blocking_pids(pid))`, writerPID).Scan(&blocked); err != nil {
					t.Fatalf("poll blocked backends: %v", err)
				}
			}
			if err := writer.Rollback(ctx); err != nil {
				t.Fatalf("release: %v", err)
			}
			if err := <-done; err != nil {
				t.Errorf("Validate after the writer ended: %v, want success", err)
			}
		})
	}
}
