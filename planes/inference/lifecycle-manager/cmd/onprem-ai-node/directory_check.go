// The start-up check of the directories the inference node writes
// (docs/architecture/inference-node-file-layout.md, L7): the data
// directory, the subdirectories the node keeps in it, the cache directory
// with its update cache, and the install root a software update writes. A
// real write probe decides, and every failure is classified by its cause
// with its own next step (directoryaccess).
//
// A data directory the node cannot write at all stops the start with that
// reason: nothing works without the database. Every other finding lets the
// `onprem-ai-node run` and is reported to the control plane twice: as an expected-class
// error report naming the directory, and as the reason a software update
// cannot run (NodeCapabilities.software_update_unavailable_reason, which the
// software update panel shows and the update request is refused with). The
// node sends it at every start, so a fixed directory clears the reason with
// the next start.
package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/directoryaccess"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
)

// dataDirectorySubdirectories are the directories the node keeps inside its
// data directory, checked when they exist (the node creates them on first
// use, and the check does not create them ahead of that).
var dataDirectorySubdirectories = []string{
	nodeidentity.DirectoryName, "state-backups", "error-reports", "console-logs", "deployment-plans", modelweights.DirectoryName,
}

// directoryCheck is what the start-up check found.
type directoryCheck struct {
	findings []*directoryaccess.Finding
}

// checkDataDirectory probes the data directory itself; a finding there stops
// the start with its reason.
func checkDataDirectory(settings config.Settings) error {
	if finding := directoryaccess.Probe(settings.InferenceNodeDataDirectory, "data directory"); finding != nil {
		return finding
	}
	return nil
}

// checkNodeDirectories probes every other directory the node writes and
// looks for entries in its own trees that another account owns.
// installRoot is empty for a node that installs no software updates (a
// development checkout).
func checkNodeDirectories(settings config.Settings, installRoot string) directoryCheck {
	var check directoryCheck
	add := func(finding *directoryaccess.Finding) {
		if finding != nil {
			check.findings = append(check.findings, finding)
		}
	}
	add(directoryaccess.ForeignEntries(settings.InferenceNodeDataDirectory, "data directory"))
	for _, name := range dataDirectorySubdirectories {
		path := filepath.Join(settings.InferenceNodeDataDirectory, name)
		if info, err := os.Lstat(path); err != nil || !info.IsDir() {
			continue
		}
		add(directoryaccess.Probe(path, "data directory"))
	}
	add(directoryaccess.Probe(settings.InferenceNodeCacheDirectory, "cache directory"))
	add(directoryaccess.Probe(filepath.Join(settings.InferenceNodeCacheDirectory, "distribution-cache"), "update cache"))
	if installRoot != "" {
		add(directoryaccess.Probe(installRoot, "software directory"))
		add(directoryaccess.ForeignEntries(installRoot, "software directory"))
	}
	return check
}

// softwareUpdateUnavailableReason is every finding in one operator text;
// empty when the node can write every directory it needs.
func (c directoryCheck) softwareUpdateUnavailableReason() string {
	messages := make([]string, 0, len(c.findings))
	for _, finding := range c.findings {
		messages = append(messages, finding.Message)
	}
	return strings.Join(messages, " ")
}

// report logs every finding and writes its expected-class error report.
func (c directoryCheck) report(ctx context.Context, logger *slog.Logger) {
	for _, finding := range c.findings {
		logger.Error("this inference node cannot write a directory it needs",
			"error_code", directoryaccess.Code, "path", finding.Path, "cause", string(finding.Cause), "error", finding.Message)
		errorreports.RecordDirectoryNotWritable(ctx, errorreports.DirectoryNotWritable{
			Path: finding.Path, Message: finding.Message, Context: finding.Context,
		})
	}
}
