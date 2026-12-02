// Package gpuhost holds the manually triggered integration tests that need
// a real Docker Engine and a real NVIDIA GPU on this machine: the full
// container verification, the busybox replica with a GPU device request
// serving a published port, and the model-image pull/digest-verify/remove
// slice of the end-to-end test.
//
// These tests never run in CI. Opt in with BOTH the gpuhost build tag and
// the environment switch:
//
//	ONPREMAI_RUN_GPU_HOST_TESTS=1 \
//		go test -tags gpuhost -timeout 15m ./tests/gpuhost
//
// Without the build tag this package compiles to nothing; without the
// environment switch the tests skip. A machine that opts in but cannot
// satisfy a prerequisite fails honestly with the complete reason — the
// point of these tests is what they prove about real hardware, so a skip
// beyond the opt-in switches would hide exactly what an operator needs to
// see.
//
// They pull from Docker Hub (hello-world and busybox, both pinned by
// sha256 digest) and need the NVIDIA Container Toolkit registered with
// Docker, or a CDI spec, so a container can actually see the GPU.
package gpuhost
