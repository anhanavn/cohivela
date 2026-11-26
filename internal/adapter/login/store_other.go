//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package login

import (
	"context"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// supported is false where syscall.Flock does not exist: Windows has no stored
// login in 1.0, and COHIVELA_TOKEN or WSL serve there (09 §9.6, Systems).
const supported = false

func newStore(dir string) *Store { return &Store{dir: dir} }

func unsupported(op string) error {
	return ruleError(errs.Invalid, op, RuleUnsupportedPlatform, nil)
}

// Load always fails here: Open refuses first, and this keeps a zero Store
// from reading anything.
func (*Store) Load(_ context.Context, _ Key) (Login, error) {
	return Login{}, unsupported("login.Load")
}

// Save always fails here.
func (*Store) Save(_ context.Context, _ Login) error { return unsupported("login.Save") }

// Update always fails here.
func (*Store) Update(_ context.Context, _ Key, _ func(context.Context, Login) (*Tokens, error)) (Login, error) {
	return Login{}, unsupported("login.Update")
}

// Delete always fails here.
func (*Store) Delete(_ context.Context) (Deleted, error) {
	return Deleted{}, unsupported("login.Delete")
}
