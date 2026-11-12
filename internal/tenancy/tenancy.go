// Package tenancy owns workspaces and principals and the kind-based authority
// checks every module relies on (architecture/03-domain-model.md §3.1).
package tenancy

// Kind is the kind of a principal. It is the first and coarsest authority
// check: only humans decide and validate.
type Kind string

// The principal kinds.
const (
	KindHuman   Kind = "human"
	KindAgent   Kind = "agent"
	KindService Kind = "service"
)

// Valid reports whether k is one of the defined kinds.
func (k Kind) Valid() bool {
	switch k {
	case KindHuman, KindAgent, KindService:
		return true
	}
	return false
}
