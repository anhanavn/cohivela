package httpapi

import (
	"strings"
	"testing"
)

// The route that tests mount through handlerFor to exercise authed's step-up
// check. It exists in no production table.
const (
	stepUpProbeSegment = "test-step-up"
	stepUpProbePattern = "POST /v1/workspaces/{ws}/" + stepUpProbeSegment
)

func TestTheProductionRouteTableHasNoStepUpRouteYet(t *testing.T) {
	t.Parallel()
	a, _, _ := newTestAPI(nil)
	table := a.routeTable()
	if len(table) == 0 {
		t.Fatal("the production route table is empty")
	}
	// This holds until the first step-up operation is routed; that change replaces
	// this check with the rows of 03 §3.7.
	for _, rt := range table {
		if rt.need != noStepUp {
			t.Errorf("route %q needs step-up; no product route does yet", rt.pattern)
		}
		if strings.Contains(rt.pattern, stepUpProbeSegment) {
			t.Errorf("route %q is the test-only step-up route, which no production table has", rt.pattern)
		}
		if rt.handler == nil {
			t.Errorf("route %q has no handler", rt.pattern)
		}
	}
}

func TestARouteThatDoesNotSayWhatItNeedsNeedsStepUp(t *testing.T) {
	t.Parallel()
	if got := (route{}).need; got != stepUp {
		t.Errorf("the zero need = %d, want stepUp (%d): a route that forgets it must not be the looser one", got, stepUp)
	}
}
