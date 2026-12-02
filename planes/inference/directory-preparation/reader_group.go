package directorypreparation

import "io/fs"

// The inference node policy shares what the node's containers read with the
// reader group (readergroup.Name), never with every user: model weights can
// be licensed or private. A directory the node's containers read is the
// service account's, carries the reader group, and is ReaderGroupDirectoryMode;
// the setgid bit makes every file and directory created in it later carry the
// group too, so what the node writes afterwards needs no second pass. The node
// adds the group to each container it starts, so a container reads the files
// whatever user its image runs as.

// ReaderGroupDirectoryMode is the mode of a directory the node's containers
// read: the service account reads and writes, the reader group reads and
// traverses, others nothing, and setgid hands the group down.
const ReaderGroupDirectoryMode = 0o750 | fs.ModeSetgid

// EnvFilesDirectoryName is the directory inside the deployment plan directory
// that holds each replica's env files, which hold secrets. Sharing a
// directory's contents with the reader group never enters it: an env file a
// container reads is mounted on its own, with its own mode.
const EnvFilesDirectoryName = ".env-files"
