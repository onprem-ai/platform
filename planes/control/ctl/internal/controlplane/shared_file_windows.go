//go:build windows

package controlplane

func (m Machine) readSharedFile(string) ([]byte, error) { return nil, errNoControlPlaneOnWindows }
