package main

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/trustedauthorities"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/machineroots"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/operatormessage"
)

// doctorTrustedAuthoritiesRow is the machine's trusted certificate
// authorities folder in the doctor's report
// (docs/proposals/trusted-certificate-authorities-per-machine.md): what every
// outbound TLS connection of this node trusts beside the system roots, what
// it refuses and why, and the certs.d files the container admission control
// wrote for the engine's image pulls.
type doctorTrustedAuthoritiesRow struct {
	Folder string `json:"folder"`
	// Present is false when the folder does not exist: only the system
	// roots are trusted.
	Present      bool                          `json:"present"`
	Certificates []doctorTrustedCertificateRow `json:"certificates"`
	// RefusedFiles are the files (or the folder itself) not trusted, each with
	// its reason and next step.
	RefusedFiles []operatormessage.Message `json:"refused"`
	// ContainerEngine is the engine whose certs.d the image pulls use, and
	// RegistryCertificatesDirectory that certs.d.
	ContainerEngine               string `json:"container_engine"`
	RegistryCertificatesDirectory string `json:"registry_certificates_directory"`
	// Registries are the registries whose certs.d folder holds the
	// platform's file, written at their last pull.
	Registries []string `json:"registries"`
	// RegistriesProblem is why certs.d could not be listed; null when it
	// could.
	RegistriesProblem *string `json:"registries_problem"`
	// DockerHub says, on Docker with a trusted certificate, that Docker Hub
	// pulls do not use the folder, with the steps that make them trust it;
	// null otherwise.
	DockerHub *operatormessage.Message `json:"docker_hub"`
}

type doctorTrustedCertificateRow struct {
	File     string `json:"file"`
	Subject  string `json:"subject"`
	NotAfter string `json:"not_after"`
}

// doctorTrustedAuthorities reports the folder as this run read it (the
// roots every connection of this run trusts) and the certs.d of the engine
// the configuration names.
func doctorTrustedAuthorities(settings config.Settings) doctorTrustedAuthoritiesRow {
	getenv := settings.Getenv
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	engine, err := config.ResolveContainerEngine(getenv)
	return doctorTrustedAuthoritiesOf(machineroots.Machine().Folder, engine, err, engine.RegistryCertificatesDirectory())
}

// doctorTrustedAuthoritiesOf is the row of a folder and of the engine's
// certs.d at certificatesDirectory (engineErr when the configuration names
// no engine this node knows).
func doctorTrustedAuthoritiesOf(
	folder trustedauthorities.Folder, engine config.ContainerEngine, engineErr error, certificatesDirectory string,
) doctorTrustedAuthoritiesRow {
	row := doctorTrustedAuthoritiesRow{
		Folder:       folder.Path,
		Present:      !folder.Absent,
		Certificates: []doctorTrustedCertificateRow{},
		RefusedFiles: []operatormessage.Message{},
		Registries:   []string{},
	}
	for _, certificate := range folder.Certificates() {
		row.Certificates = append(row.Certificates, doctorTrustedCertificateRow(certificate))
	}
	for _, refusal := range folder.Refusals() {
		row.RefusedFiles = append(row.RefusedFiles, operatormessage.Message{What: refusal.What, Cause: refusal.Cause, Fix: refusal.Fix})
	}
	if engineErr != nil {
		problem := engineErr.Error()
		row.RegistriesProblem = &problem
		return row
	}
	row.ContainerEngine = string(engine)
	row.RegistryCertificatesDirectory = certificatesDirectory
	registries, err := trustedauthorities.RegistriesWithFile(certificatesDirectory)
	if err != nil {
		problem := err.Error()
		row.RegistriesProblem = &problem
	} else if registries != nil {
		row.Registries = registries
	}
	if engine == config.EngineDocker && len(row.Certificates) > 0 {
		row.DockerHub = &operatormessage.Message{
			What:  "Images from Docker Hub do not trust " + folder.Path + ".",
			Cause: []string{machineroots.DockerHubOnDocker},
			Fix:   machineroots.DockerHubOnDockerFix(filepath.Join(folder.Path, row.Certificates[0].File)),
		}
	}
	return row
}

// doctorTrustedAuthoritiesLines render the folder for the operator.
func doctorTrustedAuthoritiesLines(row doctorTrustedAuthoritiesRow) []string {
	var lines []string
	switch {
	case !row.Present:
		lines = append(lines, fmt.Sprintf("Trusted certificate authorities: %s does not exist; only the system's are trusted.", row.Folder))
	case len(row.Certificates) == 0:
		lines = append(lines, fmt.Sprintf("Trusted certificate authorities: none in %s; only the system's are trusted.", row.Folder))
	default:
		lines = append(lines, fmt.Sprintf("Trusted certificate authorities: %s, beside the system's:", row.Folder))
	}
	for _, certificate := range row.Certificates {
		lines = append(lines, fmt.Sprintf("  %s: %s, valid until %s", certificate.File, certificate.Subject, certificate.NotAfter))
	}
	for _, refusal := range row.RefusedFiles {
		lines = append(lines, refusal.Lines("  Not trusted: ")...)
	}
	if row.RegistriesProblem != nil {
		lines = append(lines, "  Image pulls: "+*row.RegistriesProblem)
	} else {
		written := "none yet (each registry's file is written at its next pull)"
		if len(row.Registries) > 0 {
			written = strings.Join(row.Registries, ", ")
		}
		lines = append(lines, fmt.Sprintf("  Image pulls (%s): the folder's certificates are in %s for: %s",
			row.ContainerEngine, row.RegistryCertificatesDirectory, written))
	}
	if row.DockerHub != nil {
		lines = append(lines, row.DockerHub.Lines("  ")...)
	}
	return lines
}
