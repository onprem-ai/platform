// Package controlplanemachine holds the one answer to "which control-plane
// machine does this inference node talk to now": the address (host:port,
// the machine's inference port) its management stream last connected
// through. The control plane runs on one or many machines, each with its
// own edge proxy, and the node moves every connection together
// (docs/architecture/network-requirements.md, R6): the management stream
// decides the machine as it rotates through its address list, and the
// inference API tunnel and the metrics writes follow it.
package controlplanemachine

import "sync"

// Current is the control-plane machine every connection uses, with a
// broadcast of its changes. The zero value is not usable; use New.
type Current struct {
	mu                 sync.Mutex
	address            string
	controlPlaneNodeID string
	changed            chan struct{}
}

// New is a Current with no machine yet.
func New() *Current {
	return &Current{changed: make(chan struct{})}
}

// Address is the current machine's address, or "" while the node has not
// connected to any.
func (c *Current) Address() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.address
}

// ControlPlaneNodeID is the current machine's control_plane_node_id, as the
// control plane's topology names the endpoint the management stream
// connected through; "" while the node has not connected to any, and for an
// address the topology names no machine for (an install address before any
// topology arrived).
func (c *Current) ControlPlaneNodeID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.controlPlaneNodeID
}

// Set makes address, on the machine controlPlaneNodeID ("" for none known),
// the current machine. Only the management stream calls it: the one place
// that decides the machine. A change of either closes the channel Changed
// handed out, so every follower wakes; setting the same again changes
// nothing.
func (c *Current) Set(address, controlPlaneNodeID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if address == c.address && controlPlaneNodeID == c.controlPlaneNodeID {
		return
	}
	c.address = address
	c.controlPlaneNodeID = controlPlaneNodeID
	close(c.changed)
	c.changed = make(chan struct{})
}

// Changed is closed at the next change of the machine; a follower reads
// Address after it closes and asks for a new channel.
func (c *Current) Changed() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.changed
}
