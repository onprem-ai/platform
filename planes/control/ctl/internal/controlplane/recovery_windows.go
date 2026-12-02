//go:build windows

package controlplane

// The control plane is never installed on Windows; these answer so the
// package builds there.
type updateAlive struct{}

func (m Machine) holdUpdateAlive(Layout) (*updateAlive, error) { return &updateAlive{}, nil }
func (a *updateAlive) release()                                {}

// AnUpdateRuns has no answer on Windows, where no update runs.
func (m Machine) AnUpdateRuns(Layout) (bool, error) { return false, nil }
