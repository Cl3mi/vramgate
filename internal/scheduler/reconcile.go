package scheduler

import (
	"context"
	"errors"
	"fmt"

	"github.com/Cl3mi/vramgate/internal/backend"
)

// discover removes every runtime of this instance left by a previous run.
// Task 9 replaces this file: it adopts healthy runtimes and adds crash
// detection.
func (m *Manager) discover(ctx context.Context) ([]backend.Instance, error) {
	insts, err := m.cfg.Backend.List(ctx, m.ourLabels())
	if err != nil {
		return nil, fmt.Errorf("list runtimes: %w", err)
	}
	var errs []error
	for _, inst := range insts {
		m.log.Info("removing leftover runtime", "container", inst.Name)
		if err := m.cfg.Backend.Remove(ctx, inst.ID, stopGrace); err != nil {
			errs = append(errs, fmt.Errorf("remove leftover runtime %s: %w", inst.Name, err))
		}
	}
	return nil, errors.Join(errs...)
}

// observe is a no-op until Task 9.
func (m *Manager) observe() []backend.Instance { return nil }

// reconcile is a no-op until Task 9.
func (m *Manager) reconcile([]backend.Instance, uint64) {}

// removeDead is a no-op until Task 9.
func (m *Manager) removeDead(string, backend.Instance) {}
