package controlplane

import (
	"context"
	"sync"
)

// FakeKeeperUnit records what was asked of the keeper's unit, for the tests
// of the commands above it.
type FakeKeeperUnit struct {
	mutex sync.Mutex
	Calls []string
	state KeeperUnitState
}

func (f *FakeKeeperUnit) record(call string) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.Calls = append(f.Calls, call)
}

func (f *FakeKeeperUnit) Install(context.Context, Layout, ContainerEngine) error {
	f.record("install")
	f.state = KeeperUnitState{Available: true, Installed: true, Enabled: true, Active: f.state.Active}
	return nil
}
func (f *FakeKeeperUnit) Start(context.Context) error {
	f.record("start")
	f.state.Active = true
	return nil
}
func (f *FakeKeeperUnit) Stop(context.Context) error {
	f.record("stop")
	f.state.Active = false
	return nil
}
func (f *FakeKeeperUnit) Remove(context.Context) error {
	f.record("remove")
	f.state = KeeperUnitState{Available: true}
	return nil
}
func (f *FakeKeeperUnit) State(context.Context) (KeeperUnitState, error) { return f.state, nil }
