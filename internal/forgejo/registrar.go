package forgejo

import (
	"context"
	"fmt"
)

// Runner is a single-use ephemeral runner identity. Token is a credential:
// never log it or put it on a command line.
type Runner struct {
	ID    int64 // Forgejo's id, used to delete the runner
	UUID  string
	Token string
}

// String omits the token so a stray %v or %s cannot leak it.
func (r Runner) String() string { return fmt.Sprintf("runner %d (%s)", r.ID, r.UUID) }

// GoString omits the token for %#v.
func (r Runner) GoString() string { return r.String() }

// Registrar mints and removes ephemeral runners using a Forgejo API token,
// which never leaves the host.
type Registrar interface {
	// Register creates a new ephemeral runner.
	Register(ctx context.Context) (Runner, error)

	// Delete removes r if Forgejo still has it. Forgejo deletes an ephemeral
	// runner after its job, so a runner that is already gone returns nil.
	Delete(ctx context.Context, r Runner) error
}
