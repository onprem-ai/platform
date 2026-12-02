package main

import (
	"fmt"
	"log/slog"
	"strconv"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/readergroup"
)

// lookupReaderGroup reads the reader group's id from the machine; the tests
// replace it.
var lookupReaderGroup = readergroup.ID

// containerReaderGroupID is the reader group's id as the containers' one
// supplementary group takes it, a decimal string. The install and
// directory-preparation, which runs before every start of the inference node,
// create the group, so it is read once, at the start. A machine without it (a
// development node, dev/run-dev.sh, macOS) answers "" and says so once: the
// containers then read only what their image's user may read, which on a
// development node is the developer's own files.
func containerReaderGroupID(logger *slog.Logger) (string, error) {
	id, exists, err := lookupReaderGroup()
	if err != nil {
		return "", fmt.Errorf("could not read the group %s, which the inference node's containers read the cached file sets and container files with: %w",
			readergroup.Name, err)
	}
	if !exists {
		logger.Info("this machine has no group "+readergroup.Name+", so the containers get no supplementary group "+
			"and read only the files their image's user may read", "group", readergroup.Name)
		return "", nil
	}
	return strconv.Itoa(id), nil
}
