package runner

import "context"

// ByRole dispatches each Request to the runner of its role: Roles[req.Role] when set, else
// Default. It lets each role run on its own runner kind (RN5).
type ByRole struct {
	Default Runner
	Roles   map[Role]Runner
}

// Name returns the default runner's name.
func (b *ByRole) Name() string { return b.Default.Name() }

// RunnerFor returns the runner that runs role.
func (b *ByRole) RunnerFor(role Role) Runner {
	if r, ok := b.Roles[role]; ok && r != nil {
		return r
	}
	return b.Default
}

// Run runs req on the runner of req.Role.
func (b *ByRole) Run(ctx context.Context, req Request) (Result, error) {
	return b.RunnerFor(req.Role).Run(ctx, req)
}
