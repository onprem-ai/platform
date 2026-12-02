package rootprograms

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/updater"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

// inferenceNodeComponent is the release manifest's name for this node's own
// software, which is the build the programs that run as root are read out of.
const inferenceNodeComponent = "inference-node"

// rootProgram is one program that runs as root, read out of a release this run
// verified: the name it is published under, which is the name it takes in root's
// program directory, and its bytes.
type rootProgram struct {
	name string
	body []byte
}

// releaseRootPrograms fetches one release's programs that run as root, in a
// stable order:
//
//   - the release manifest is fetched from the download service this machine's
//     root configured, in the file only root writes, and verified against the
//     digest published beside it. Nothing inside it is trusted before that;
//   - the build this machine's build target was published for is fetched into
//     root's own cache and verified against the manifest;
//   - the programs are read out of that verified build.
//
// The fetching, the manifest reading and the digest checks are the update
// package's own functions, so those rules have one definition rather than a
// second one here that could drift from the first. Only the cache differs: this
// runs as root, so it uses the cache directory of root's that the layout names
// and never the inference node's, which is a tree the service account owns and
// which the design tells this program to assume is under someone else's control
// (docs/architecture/inference-node-root-program-updates.md, steps 3 and 4, and
// docs/architecture/inference-node-file-layout.md, L1).
func releaseRootPrograms(ctx context.Context, deps Dependencies, asked version.ReleaseVersion) ([]rootProgram, installer.RootSet, error) {
	baseURL, proxy, err := rootConfiguration(deps)
	if err != nil {
		return nil, installer.RootSet{}, err
	}
	cacheDirectory, err := deps.rootProgramsCache()
	if err != nil {
		return nil, installer.RootSet{}, err
	}
	service := &updater.Executor{
		DistributionBaseURL: baseURL,
		CacheDirectory:      cacheDirectory,
		Target:              updater.RuntimeTarget(),
		Client:              deps.HTTP,
		// The machine's forward proxy, from root's own configuration file:
		// behind one, the release cannot be reached any other way.
		OutboundProxy: proxy,
		// Each stage of a download reaches the run's log, so an operator
		// reading why an update is taking its time can see which file it waited
		// on. The paths in these lines are root's own.
		Progress: func(stage, detail string) { deps.say("%s: %s", stage, detail) },
	}
	manifest, err := service.FetchPublishedManifest(ctx, asked)
	if err != nil {
		return nil, installer.RootSet{}, err
	}
	if _, err := service.FetchVerifiedBuild(ctx, manifest, inferenceNodeComponent); err != nil {
		return nil, installer.RootSet{}, err
	}
	set, err := releaseRootSet(deps, service, manifest, asked)
	if err != nil {
		return nil, installer.RootSet{}, err
	}
	programs := make([]rootProgram, 0, len(set.Programs))
	for _, name := range set.Programs {
		body, carried, err := service.VerifiedFileFromRelease(manifest, inferenceNodeComponent, name)
		if err != nil {
			return nil, installer.RootSet{}, fmt.Errorf("could not read %s out of release %s: %w", name, asked.Exact(), err)
		}
		// A release that carries fewer programs than its own set names is an
		// incomplete release, and the run says so rather than reporting the
		// programs that did arrive: an answer of installed would be a fact about
		// every program, and one of them never came.
		if !carried {
			return nil, installer.RootSet{}, fmt.Errorf("release %s carries no %s in its build for %s, which is the build target of this machine, "+
				"so the programs that run as root cannot be installed from it and nothing was changed. The release itself is "+
				"incomplete: a newer release, or the same one republished with %s in it, is what fixes this",
				asked.Exact(), name, updater.RuntimeTarget(), name)
		}
		programs = append(programs, rootProgram{name: name, body: body})
	}
	return programs, set, nil
}

// releaseRootSet is the set of programs and units the release says run as
// root, read from its verified build (installer.RootSetFileName) and checked:
// a name with a path in it, or a unit not of this platform, refuses the
// release. A release built before the set existed carries none, and its set
// is the names compiled into this program.
//
// A newer release writes the file and this installed version reads it, so the
// reader ignores a field it does not know (docs/architecture/updates.md, "What
// more than one release reads is read tolerantly"). An unknown field adds
// nothing this program acts on: every name it does read is checked by
// installer.ValidateRootSet, and the file comes from the verified build.
func releaseRootSet(deps Dependencies, service *updater.Executor, manifest *updater.ReleaseManifest, asked version.ReleaseVersion) (installer.RootSet, error) {
	body, carried, err := service.VerifiedFileFromRelease(manifest, inferenceNodeComponent, installer.RootSetFileName)
	if err != nil {
		return installer.RootSet{}, fmt.Errorf("could not read %s out of release %s: %w", installer.RootSetFileName, asked.Exact(), err)
	}
	if !carried {
		// A release built before the set existed: its programs and units are the
		// ones this version installs and renders.
		install, err := rootInstaller(deps)
		if err != nil {
			return installer.RootSet{}, err
		}
		return install.CurrentRootSet(slices.Sorted(maps.Keys(updater.RootPrograms))), nil
	}
	var set installer.RootSet
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&set); err != nil {
		return installer.RootSet{}, fmt.Errorf("release %s names its programs that run as root in a %s that cannot be read (%v); "+
			"nothing was installed, and the release is broken: a newer one fixes it", asked.Exact(), installer.RootSetFileName, err)
	}
	if err := installer.ValidateRootSet(set); err != nil {
		return installer.RootSet{}, fmt.Errorf("release %s: %w; nothing was installed", asked.Exact(), err)
	}
	return set, nil
}

// rootProgramsCache is the cache directory this program keeps for its own
// downloads, made on the first run that needs one. It is root's, mode 0750, a
// sibling of the inference node's cache and not a directory inside it: the
// service account's cache holds bytes an account this run assumes is compromised
// may have written, and systemd repairs the ownership of that tree at every
// service start, which would be a fight over root's files (L1).
//
// Its parents are made world-traversable as every system directory is, and
// anything already sitting at that name that is not a directory is refused
// rather than used: root does not download into whatever a link points at.
func (d Dependencies) rootProgramsCache() (string, error) {
	if d.Layout.RootProgramsCacheDirectory == "" {
		return "", fmt.Errorf("this inference node runs %s, whose layout has no cache directory for the programs that run as "+
			"root, so no release can be fetched for them", d.Layout.OS)
	}
	path := d.path(d.Layout.RootProgramsCacheDirectory)
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0o755); err != nil { //nolint:gosec // /var/cache is world-traversable; the cache inside it is root's
		return "", fmt.Errorf("could not create %s, the directory this inference node's cache of root's downloads belongs in: %w",
			parent, err)
	}
	info, err := os.Lstat(path)
	switch {
	case err == nil && !info.IsDir():
		return "", fmt.Errorf("%s is not a directory, so this inference node's release could not be downloaded into it and nothing "+
			"was installed. Remove whatever is there and let the update run again", d.Layout.RootProgramsCacheDirectory)
	case err == nil:
		return path, nil
	case !errors.Is(err, fs.ErrNotExist):
		return "", fmt.Errorf("could not reach the cache directory %s that this inference node's release is downloaded into: %w",
			d.Layout.RootProgramsCacheDirectory, err)
	}
	if err := os.Mkdir(path, 0o750); err != nil { //nolint:gosec // root's own cache: nothing else reads a verified release
		return "", fmt.Errorf("could not create this inference node's cache of root's downloads at %s: %w",
			d.Layout.RootProgramsCacheDirectory, err)
	}
	return path, nil
}
