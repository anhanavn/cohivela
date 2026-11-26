package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/brief"
	"github.com/anhanavn/cohivela/internal/decision"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// labeledBrief has text by an agent, a human reason and a service-created task.
func labeledBrief() (brief.Brief, brief.Written, brief.Written, brief.Written) {
	agent := brief.Written{By: uuid.MustParse("01890000-0000-7000-8000-00000000000a"), Kind: tenancy.KindAgent, ProposedVia: decision.ProposedViaAgent}
	human := brief.Written{By: uuid.MustParse("01890000-0000-7000-8000-00000000000b"), Kind: tenancy.KindHuman}
	svc := brief.Written{By: uuid.MustParse("01890000-0000-7000-8000-00000000000c"), Kind: tenancy.KindService}
	rej := brief.Rejection{OptionKey: "memcached", Summary: "Agent summary", SummaryBy: agent, Reason: "Human reason", ReasonBy: human,
		RevisionNo: 1, Source: decision.MatchedSourceRejectedRevision}
	return brief.Brief{Schema: brief.Schema, GeneratedAt: time.Unix(0, 0).UTC(),
		Task: brief.TaskSummary{Title: "Service title", Objective: "Service objective", CreatedBy: svc},
		Subjects: []brief.SubjectSection{{SubjectKey: "cache", LatestRevision: 2,
			RejectedOptions: []brief.RejectedOption{{Rejection: rej}},
			Pending: &brief.PendingView{RevisionNo: 2, Chosen: decision.Option{Key: "memcached", Summary: "Again"}, Proposal: agent,
				Reproposal: &decision.ReproposalMatch{OptionKey: "memcached", MatchedRevisionNo: 1, MatchedSource: decision.MatchedSourceRejectedRevision}, EarlierRejection: &rej}}},
	}, agent, human, svc
}

// TestBriefLabelsEveryFreeTextField checks §3.6 in both outputs: the agent's
// summary is never shown under the human reason's label.
func TestBriefLabelsEveryFreeTextField(t *testing.T) {
	t.Parallel()
	b, _, _, _ := labeledBrief()
	shown := wire.NewBrief(b)
	var out bytes.Buffer
	briefText(&out, shown)
	text := out.String()
	// The labels are read from the document, which is what the renderer is given.
	svc := shown.Task.CreatedBy
	agent, human := shown.Subjects[0].RejectedOptions[0].SummaryBy, shown.Subjects[0].RejectedOptions[0].ReasonBy
	// Each label stands before the text it describes: on the line of a short field,
	// and on the line of the name of a long one, above its block (09 §9.6).
	for _, want := range []string{
		"  title " + by(svc) + ": Service title\n",
		"  objective " + by(svc) + ":\n    | Service objective\n",
		"    summary " + by(agent) + ": Agent summary\n",
		"    reason " + by(human) + ":\n      | Human reason\n",
		"  pending: revision 2, memcached\n    summary " + by(agent) + ": Again\n",
		"    FLAG: re-proposes memcached, rejected in revision 1\n      earlier reason " + by(human) + ":\n        | Human reason\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("text brief lacks %q:\n%s", want, text)
		}
	}
	if by(agent) != "[by agent 01890000-0000-7000-8000-00000000000a via agent]" || by(human) != "[by human 01890000-0000-7000-8000-00000000000b]" {
		t.Errorf("labels = %q, %q", by(agent), by(human))
	}

	var doc struct {
		Task struct {
			CreatedBy wire.Written `json:"created_by"`
		} `json:"task"`
		Subjects []struct {
			RejectedOptions []struct {
				SummaryBy wire.Written `json:"summary_by"`
				ReasonBy  wire.Written `json:"reason_by"`
			} `json:"rejected_options"`
			Pending struct {
				Proposal wire.Written `json:"proposal"`
			} `json:"pending"`
		} `json:"subjects"`
	}
	raw, err := json.Marshal(wire.NewBrief(b))
	if err != nil || json.Unmarshal(raw, &doc) != nil {
		t.Fatalf("brief JSON: %v", err)
	}
	ro := doc.Subjects[0].RejectedOptions[0]
	if doc.Task.CreatedBy.Kind != "service" || ro.SummaryBy.Kind != "agent" || ro.SummaryBy.ProposedVia != "agent" || ro.ReasonBy.Kind != "human" ||
		ro.ReasonBy.ProposedVia != "" || doc.Subjects[0].Pending.Proposal.Kind != "agent" {
		t.Errorf("JSON labels = %+v / %+v / %+v / %+v", doc.Task.CreatedBy, ro.SummaryBy, ro.ReasonBy, doc.Subjects[0].Pending.Proposal)
	}
}
