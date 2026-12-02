// Package readergroup names the system group whose members may read what the
// inference node mounts into its containers: cached file sets (model weights,
// benchmark files) and deployment plans with their container files. The node's
// service account owns those trees; the trees carry this group, group-readable
// and never readable by others, because model weights can be licensed or
// private. Nobody is a member of the group. The node adds it as a supplementary
// group to each container it starts, so a container's process reads the files
// whatever user id its image runs as.
//
// Three programs use the one name, so they can never disagree about it: the
// installer and the directory preparation create the group (at the install and
// at every start of the inference node, which follows every update), the
// inference node adds it to its containers, and the container admission
// control admits that one supplementary group and no other. Standard library
// only, as the root programs are.
package readergroup

import (
	"errors"
	"fmt"
	"os/user"
	"strconv"
)

// Name is the group's name on every Linux machine.
const Name = "onprem-ai-readers"

// ID answers the group's id on this machine and true, or false when the
// machine has no such group (a development machine, macOS). Any other failure
// to read the group database is an error.
func ID() (int, bool, error) {
	group, err := user.LookupGroup(Name)
	var unknown user.UnknownGroupError
	if errors.As(err, &unknown) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("could not look up the group %s: %w", Name, err)
	}
	id, err := strconv.Atoi(group.Gid)
	if err != nil || id < 0 {
		return 0, false, fmt.Errorf("the group %s has the id %q, which is not a number", Name, group.Gid)
	}
	return id, true, nil
}
