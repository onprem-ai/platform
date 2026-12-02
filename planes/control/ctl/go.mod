module github.com/onprem-ai/platform/planes/control/ctl

go 1.27.4

require (
	github.com/google/uuid v1.6.0
	github.com/onprem-ai/platform/planes/inference/container-admission-control v0.0.0
	golang.org/x/term v0.46.0
)

require golang.org/x/sys v0.48.0 // indirect

replace github.com/onprem-ai/platform/planes/inference/container-admission-control => ../../inference/container-admission-control
