package containerstats

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func fakeRoots(t *testing.T) reader {
	t.Helper()
	root := t.TempDir()
	reader := reader{procRoot: filepath.Join(root, "proc"), cgroupRoot: filepath.Join(root, "cgroup")}
	write(t, filepath.Join(reader.procRoot, "42", "cgroup"), "0::/system.slice/docker-abc.scope\n")
	return reader
}

func TestReadsEveryCounterTheKernelOffers(t *testing.T) {
	reader := fakeRoots(t)
	group := filepath.Join(reader.cgroupRoot, "system.slice", "docker-abc.scope")
	write(t, filepath.Join(group, "cpu.stat"), "usage_usec 2500000\nuser_usec 2000000\nnr_throttled 3\nthrottled_usec 500000\n")
	write(t, filepath.Join(group, "memory.current"), "1048576\n")
	write(t, filepath.Join(group, "memory.max"), "4194304\n")
	write(t, filepath.Join(group, "memory.events"), "low 0\nhigh 0\nmax 7\noom 1\noom_kill 1\n")
	write(t, filepath.Join(group, "io.stat"), "259:0 rbytes=100 wbytes=10 rios=1\n252:1 rbytes=20 wbytes=5 rios=2\n")
	write(t, filepath.Join(group, "pids.current"), "12\n")
	write(t, filepath.Join(reader.procRoot, "42", "net", "dev"),
		"Inter-|   Receive\n face |bytes packets errs drop fifo frame compressed multicast|bytes packets errs drop fifo colls carrier compressed\n"+
			"    lo: 999 9 0 0 0 0 0 0 999 9 0 0 0 0 0 0\n"+
			"  eth0: 1000 10 1 2 0 0 0 0 2000 20 3 4 0 0 0 0\n")

	sample, err := reader.read(42)
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	checks := map[string]any{
		"cpu":        *sample.CPUUsageSeconds == 2.5,
		"throttled":  *sample.CPUThrottledSeconds == 0.5,
		"memory":     *sample.MemoryUsedBytes == 1048576,
		"limit":      *sample.MemoryLimitBytes == 4194304,
		"limit hits": *sample.MemoryLimitHits == 7,
		"oom":        *sample.OOMKills == 1,
		"disk read":  *sample.DiskReadBytes == 120,
		"disk write": *sample.DiskWrittenBytes == 15,
		"tasks":      *sample.Tasks == 12,
		// Loopback is not the container's traffic.
		"rx":               *sample.NetworkReceiveBytes == 1000,
		"tx":               *sample.NetworkTransmitBytes == 2000,
		"rx errors, drops": *sample.NetworkReceiveErrors == 1 && *sample.NetworkReceiveDrops == 2,
		"tx errors, drops": *sample.NetworkTransmitErrors == 3 && *sample.NetworkTransmitDrops == 4,
	}
	for name, ok := range checks {
		if ok != true {
			t.Errorf("%s: wrong value in %+v", name, sample)
		}
	}
}

func TestNoLimitAndAMissingControllerAreAbsentNotZero(t *testing.T) {
	reader := fakeRoots(t)
	group := filepath.Join(reader.cgroupRoot, "system.slice", "docker-abc.scope")
	write(t, filepath.Join(group, "memory.current"), "10\n")
	write(t, filepath.Join(group, "memory.max"), "max\n")

	sample, err := reader.read(42)
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	if sample.MemoryLimitBytes != nil || sample.CPUUsageSeconds != nil || sample.NetworkReceiveBytes != nil {
		t.Fatalf("want absent limit, CPU, and network; got %+v", sample)
	}
}

func TestAGoneProcessSaysWhereItLooked(t *testing.T) {
	reader := fakeRoots(t)
	_, err := reader.read(7)
	if err == nil || !strings.Contains(err.Error(), filepath.Join(reader.procRoot, "7", "cgroup")) {
		t.Fatalf("error = %v, want the path it read", err)
	}
	if _, err := reader.read(0); err == nil {
		t.Fatal("pid 0 must be an error")
	}
}

func TestMemoryNeededLeavesOutEveryPageTheKernelReclaimsBeforeAKill(t *testing.T) {
	// The numbers of a vLLM container: 15.3 GiB charged, 10.5 GiB of it cached model
	// files the kernel files as active, 0.1 GiB shared memory (kept: only swap could
	// move it), 0.1 GiB reclaimable slab. It needs 15.3 - (10.5 - 0.1) - 0.1 GiB.
	reader := fakeRoots(t)
	group := filepath.Join(reader.cgroupRoot, "system.slice", "docker-abc.scope")
	const mib = 1 << 20
	write(t, filepath.Join(group, "memory.current"), fmt.Sprintf("%d\n", 15667*mib))
	write(t, filepath.Join(group, "memory.stat"), fmt.Sprintf(
		"anon %d\nfile %d\nactive_file %d\ninactive_file %d\nshmem %d\nslab_reclaimable %d\n",
		4803*mib, 10752*mib, 10168*mib, 430*mib, 113*mib, 102*mib))

	sample, err := reader.read(42)
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	want := uint64((15667 - (10752 - 113) - 102) * mib)
	if got := *sample.MemoryUsedBytes; got != want {
		t.Fatalf("memory needed = %d MiB, want %d MiB: the cached files count nothing, active or not",
			got/mib, want/mib)
	}
}

func TestMemoryInUseIsTheTotalWhenTheCacheCannotBeRead(t *testing.T) {
	reader := fakeRoots(t)
	group := filepath.Join(reader.cgroupRoot, "system.slice", "docker-abc.scope")
	write(t, filepath.Join(group, "memory.current"), "1000\n")

	sample, err := reader.read(42)
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	if got := *sample.MemoryUsedBytes; got != 1000 {
		t.Fatalf("memory in use = %d, want the total 1000 when memory.stat is absent", got)
	}

	// The two files are read a moment apart: a cache larger than the total
	// falls back to the total, never below nothing.
	write(t, filepath.Join(group, "memory.stat"), "file 2000\n")
	sample, err = reader.read(42)
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	if got := *sample.MemoryUsedBytes; got != 1000 {
		t.Fatalf("memory in use = %d, want the total 1000 when inactive_file exceeds it", got)
	}
}
