// Package systemtrees names the machine's own system and configuration trees:
// the paths that belong to the operating system, the container engine and the
// programs that run as root. Two root programs read this one list, so they can
// never disagree about it: the container admission control refuses a mount
// whose source is in one of them, and the directory preparation refuses to
// prepare a directory in one of them. Standard library only, as both are.
package systemtrees

import "strings"

// Linux are the trees on a Linux machine. A path equal to one of them, or
// inside one, is in it; "/" holds only itself, so every other absolute path is
// not in "/".
var Linux = []string{
	"/", "/bin", "/boot", "/dev", "/etc", "/lib", "/lib32", "/lib64", "/libx32", "/proc", "/root", "/run",
	"/sbin", "/sys", "/usr", "/var/run", "/var/lib/docker", "/var/lib/containerd", "/var/lib/containers",
	"/var/lib/kubelet", "/opt/onprem-ai/libexec",
}

// Find answers the tree of trees that holds path, and whether one does. path
// is a clean absolute path; the match is on whole path components, so /etcetera
// is not in /etc.
func Find(trees []string, path string) (string, bool) {
	for _, tree := range trees {
		if path == tree || (tree != "/" && strings.HasPrefix(path, tree+"/")) {
			return tree, true
		}
	}
	return "", false
}
