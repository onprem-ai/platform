package controlplane

// MoveDataOutOfInstallDirectory: the control plane is not installed on Windows.
func (m Machine) MoveDataOutOfInstallDirectory(Layout) (DataMove, error) {
	return DataMove{}, errNoControlPlaneOnWindows
}

// MoveDataBack: the control plane is not installed on Windows.
func (m Machine) MoveDataBack(Layout, DataMove) error { return errNoControlPlaneOnWindows }
