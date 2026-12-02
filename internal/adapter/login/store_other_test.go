//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package login

import (
	"context"
	"testing"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

func TestThereIsNoStoredLoginWhereThereIsNoFlock(t *testing.T) {
	t.Parallel()
	s, err := Open(t.TempDir())
	if s != nil || errs.KindOf(err) != errs.Invalid || ruleOf(err) != RuleUnsupportedPlatform {
		t.Fatalf("Open = %v, %v; want invalid with rule %s", s, err, RuleUnsupportedPlatform)
	}
	var zero Store // a Store that was not opened reads and writes nothing
	ctx := context.Background()
	if _, err := zero.Load(ctx, testKey()); ruleOf(err) != RuleUnsupportedPlatform {
		t.Errorf("Load: %v", err)
	}
	if err := zero.Save(ctx, testLogin()); ruleOf(err) != RuleUnsupportedPlatform {
		t.Errorf("Save: %v", err)
	}
	if _, err := zero.Update(ctx, testKey(), nil); ruleOf(err) != RuleUnsupportedPlatform {
		t.Errorf("Update: %v", err)
	}
	if _, err := zero.Delete(ctx); ruleOf(err) != RuleUnsupportedPlatform {
		t.Errorf("Delete: %v", err)
	}
}
